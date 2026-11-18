package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const logTag = "TzAuto"

var tzRe = regexp.MustCompile(`^[A-Za-z_]+(/[A-Za-z0-9_+-]+)+$`)

func main() {
	keyPath := flag.String("key", "", "path to ADB private key (PEM)")
	adbAddr := flag.String("adb", "127.0.0.1:5555", "adbd TCP address")
	forceAdb := flag.Bool("force-adb", false, "do not try cmd directly")
	printOnly := flag.Bool("print", false, "print IP timezone and exit")
	once := flag.Bool("once", false, "do not retry on failure")
	offerKey := flag.Bool("offer-key", false, "offer the public key if auth fails (may show a prompt)")
	flag.Parse()

	if *printOnly {
		tz, err := lookupTimezone(15 * time.Second)
		if err != nil {
			fatal("lookup failed: %v", err)
		}
		fmt.Println(tz)
		return
	}

	deadline := time.Now().Add(8 * time.Minute)
	if *once {
		deadline = time.Now().Add(20 * time.Second)
	}
	backoff := 5 * time.Second
	var last error
	for {
		err := runOnce(*keyPath, *adbAddr, *forceAdb, *offerKey)
		if err == nil {
			return
		}
		last = err
		logf("attempt failed: %v", err)
		if *once || time.Now().Add(backoff).After(deadline) {
			fatal("giving up: %v", last)
		}
		logf("retrying in %s", backoff)
		time.Sleep(backoff)
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}

func runOnce(keyPath, adbAddr string, forceAdb, offerKey bool) error {
	tz, err := lookupTimezone(12 * time.Second)
	if err != nil {
		return err
	}
	if !tzRe.MatchString(tz) {
		return fmt.Errorf("invalid timezone %q", tz)
	}
	current := currentTimezone()
	logf("ip timezone=%s current=%s", tz, current)
	if current == tz {
		logf("already correct")
		return nil
	}
	if err := setTimezone(tz, keyPath, adbAddr, forceAdb, offerKey); err != nil {
		return err
	}
	got := currentTimezone()
	if got != tz {
		return fmt.Errorf("set timezone to %s but device reports %s", tz, got)
	}
	logf("timezone set to %s; date=%s", got, dateString())
	return nil
}

func currentTimezone() string {
	out, err := exec.Command("/system/bin/getprop", "persist.sys.timezone").Output()
	if err != nil {
		out, err = exec.Command("getprop", "persist.sys.timezone").Output()
		if err != nil {
			return ""
		}
	}
	return strings.TrimSpace(string(out))
}

func dateString() string {
	out, err := exec.Command("/system/bin/date").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func setTimezone(tz, keyPath, adbAddr string, forceAdb, offerKey bool) error {
	if !forceAdb {
		if err := runCmdAlarm(tz); err == nil {
			logf("set via cmd")
			return nil
		} else {
			logf("direct cmd failed: %v", err)
		}
	}
	if keyPath == "" {
		return fmt.Errorf("no ADB key and direct cmd failed")
	}
	key, err := loadPrivateKey(keyPath)
	if err != nil {
		return err
	}
	cmd := "cmd alarm set-timezone " + tz
	out, err := adbShell(adbAddr, key, pubPathForKey(keyPath), cmd, offerKey, 15*time.Second)
	if err != nil {
		return fmt.Errorf("adb shell: %w (%s)", err, strings.TrimSpace(out))
	}
	if strings.TrimSpace(out) != "" {
		logf("adb output: %s", strings.TrimSpace(out))
	}
	logf("set via local adb")
	return nil
}

func runCmdAlarm(tz string) error {
	c := exec.Command("/system/bin/cmd", "alarm", "set-timezone", tz)
	out, err := c.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

type ipAPI struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Timezone string `json:"timezone"`
}

type worldTime struct {
	Timezone string `json:"timezone"`
}

func lookupTimezone(timeout time.Duration) (string, error) {
	type ep struct {
		host, path, kind string
	}
	endpoints := []ep{
		{"ip-api.com:80", "/json/?fields=status,message,timezone", "ipapi"},
		{"worldtimeapi.org:80", "/api/ip", "worldtime"},
		{"ip-api.com:80", "/line/?fields=timezone", "line"},
	}
	var errs []string
	for _, e := range endpoints {
		tz, err := httpGetTZ(e.host, e.path, e.kind, timeout)
		if err == nil {
			return tz, nil
		}
		errs = append(errs, e.host+": "+err.Error())
	}
	return "", fmt.Errorf("all lookups failed: %s", strings.Join(errs, "; "))
}

func dnsServers() []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		if !strings.Contains(s, ":") {
			s = s + ":53"
		} else if strings.Count(s, ":") > 1 && !strings.HasPrefix(s, "[") && !strings.Contains(s, "]:") {
			s = "[" + s + "]:53"
		} else if strings.HasPrefix(s, "[") && !strings.Contains(s, "]:") {
			s = s + ":53"
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, prop := range []string{"net.dns1", "net.dns2", "dhcp.wlan0.dns1", "dhcp.wlan0.dns2"} {
		b, err := exec.Command("/system/bin/getprop", prop).Output()
		if err != nil {
			b, err = exec.Command("getprop", prop).Output()
		}
		if err == nil {
			add(string(b))
		}
	}
	add("8.8.8.8:53")
	add("1.1.1.1:53")
	add("9.9.9.9:53")
	return out
}

func resolveHost(host string, timeout time.Duration) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return host, nil
	}
	var errs []string
	for _, srv := range dnsServers() {
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				d := net.Dialer{Timeout: timeout}
				return d.DialContext(ctx, "udp", srv)
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		ips, err := r.LookupHost(ctx, host)
		cancel()
		if err != nil {
			errs = append(errs, srv+": "+err.Error())
			continue
		}
		for _, ip := range ips {
			if net.ParseIP(ip) != nil && !strings.Contains(ip, ":") {
				return ip, nil
			}
		}
		for _, ip := range ips {
			if net.ParseIP(ip) != nil {
				return ip, nil
			}
		}
	}
	if len(errs) == 0 {
		return "", fmt.Errorf("no DNS servers")
	}
	return "", fmt.Errorf("resolve %s: %s", host, strings.Join(errs, "; "))
}

func httpGetTZ(host, path, kind string, timeout time.Duration) (string, error) {
	hostname, port, err := net.SplitHostPort(host)
	if err != nil {
		hostname, port = host, "80"
	}
	ip, err := resolveHost(hostname, timeout)
	if err != nil {
		return "", err
	}
	dialAddr := net.JoinHostPort(ip, port)
	d := net.Dialer{Timeout: timeout}
	conn, err := d.Dial("tcp", dialAddr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	req := fmt.Sprintf("GET %s HTTP/1.0\r\nHost: %s\r\nUser-Agent: TzAuto/1.0\r\nAccept: application/json,text/plain,*/*\r\nConnection: close\r\n\r\n", path, strings.Split(host, ":")[0])
	if _, err := io.WriteString(conn, req); err != nil {
		return "", err
	}
	body, err := io.ReadAll(conn)
	if err != nil {
		return "", err
	}
	s := string(body)
	idx := strings.Index(s, "\r\n\r\n")
	if idx < 0 {
		idx = strings.Index(s, "\n\n")
		if idx < 0 {
			return "", fmt.Errorf("no HTTP body")
		}
		s = s[idx+2:]
	} else {
		s = s[idx+4:]
	}
	s = strings.TrimSpace(s)
	switch kind {
	case "ipapi":
		var r ipAPI
		if err := json.Unmarshal([]byte(s), &r); err != nil {
			return "", fmt.Errorf("json: %w (%q)", err, truncate(s, 200))
		}
		if r.Status != "success" || r.Timezone == "" {
			return "", fmt.Errorf("ip-api status=%s msg=%s tz=%s", r.Status, r.Message, r.Timezone)
		}
		return r.Timezone, nil
	case "worldtime":
		var r worldTime
		if err := json.Unmarshal([]byte(s), &r); err != nil {
			return "", fmt.Errorf("json: %w (%q)", err, truncate(s, 200))
		}
		if r.Timezone == "" {
			return "", fmt.Errorf("empty timezone in %q", truncate(s, 200))
		}
		return r.Timezone, nil
	case "line":
		tz := strings.TrimSpace(strings.Split(s, "\n")[0])
		if !tzRe.MatchString(tz) {
			return "", fmt.Errorf("bad line timezone %q", tz)
		}
		return tz, nil
	default:
		return "", fmt.Errorf("unknown kind")
	}
}

func logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	fmt.Println(msg)
	// Also try Android logcat when running on the stick.
	_ = exec.Command("/system/bin/log", "-t", logTag, msg).Run()
}

func fatal(format string, args ...any) {
	logf(format, args...)
	os.Exit(1)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
