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
	_ "time/tzdata" // Android has no Go-readable zoneinfo; needed for local log times
)

const logTag = "TzAuto"

var extraDNS []string

// how long to wait for the user to accept the "Allow USB debugging" prompt
var offerWait = 90 * time.Second

var tzRe = regexp.MustCompile(`^[A-Za-z_]+(/[A-Za-z0-9_+-]+)+$`)

func main() {
	keyPath := flag.String("key", "", "path to ADB private key (PEM)")
	adbAddr := flag.String("adb", "127.0.0.1:5555", "adbd TCP address")
	forceAdb := flag.Bool("force-adb", false, "do not try cmd directly")
	printOnly := flag.Bool("print", false, "print IP timezone and exit")
	once := flag.Bool("once", false, "do not retry on failure")
	offerKey := flag.Bool("offer-key", false, "offer the public key if auth fails (may show a prompt)")
	mode := flag.String("mode", "tz", "tz | job (hotel Wi-Fi + portal check + tz fix + DNS + daily tidy) | tidy | portal | hotel")
	dns := flag.String("dns", "", "comma-separated DNS servers of the active network (from Android)")
	statePath := flag.String("state", "state.json", "job state file")
	probe := flag.String("probe-url", "", "override captive-portal probe URL (testing)")
	validated := flag.String("validated", "", "Android says the active network is validated: yes | no")
	dryOpen := flag.Bool("dry-open", false, "log the portal URL instead of opening it")
	dryHotel := flag.Bool("dry-run", false, "hotel Wi-Fi: log what it would join instead of joining")
	hotelStatus := flag.String("hotel-status", "", "testing: file with fake `cmd wifi status` output")
	hotelScan := flag.String("hotel-scan", "", "testing: file with fake `cmd wifi list-scan-results` output")
	hotelSaved := flag.String("hotel-saved", "", "testing: file with fake `cmd wifi list-networks` output")
	floorTime := flag.Int64("floor-time", 0, "minimum plausible Unix time in ms (max of build time and last saved time)")
	elapsedMs := flag.Int64("elapsed", 0, "Android SystemClock.elapsedRealtime() in ms")
	netTimeMs := flag.Int64("net-time", 0, "network-bound NTP/HTTP Unix time in ms")
	netTimeElapsed := flag.Int64("net-time-elapsed", 0, "elapsedRealtime in ms when net-time was read")
	netTimeSource := flag.String("net-time-source", "", "source of net-time (ntp:... or http:...)")
	ow := flag.Duration("offer-wait", 90*time.Second, "how long to wait for the key prompt to be accepted")
	flag.Parse()
	offerWait = *ow
	for _, d := range strings.Split(*dns, ",") {
		if net.ParseIP(strings.Trim(strings.TrimSpace(d), "[]")) != nil {
			extraDNS = append(extraDNS, strings.TrimSpace(d))
		}
	}

	if *mode != "tz" {
		probes := defaultProbes
		if *probe != "" {
			probes = []string{*probe}
		}
		hopts := hotelOpts{dryRun: *dryHotel, statusFile: *hotelStatus, scanFile: *hotelScan, savedFile: *hotelSaved}
		sh := newAdbShell(*keyPath, *adbAddr)
		if *offerKey {
			sh = newAdbShellOffer(*keyPath, *adbAddr)
		}
		switch *mode {
		case "adbcheck":
			out, rc, err := sh("echo tzauto-adb-ok")
			fmt.Printf("adbcheck: rc=%d err=%v out=%s\n", rc, err, strings.TrimSpace(out))
			if err != nil || !strings.Contains(out, "tzauto-adb-ok") {
				os.Exit(2)
			}
			return
		case "job":
			copts := clockOpts{
				floorMs:          *floorTime,
				elapsedMs:        *elapsedMs,
				netTimeMs:        *netTimeMs,
				netTimeElapsedMs: *netTimeElapsed,
				netTimeSource:    *netTimeSource,
			}
			os.Exit(runJob(jobOpts{statePath: *statePath, probes: probes, sh: sh, clock: stickClock, noOpen: *dryOpen,
				validated: *validated, netDNS: extraDNS, hotel: hopts, clockOpts: copts,
				tzFix: func() error { return tzLoop(*keyPath, *adbAddr, *forceAdb, *offerKey, 3*time.Minute) }}))
		case "tidy":
			os.Exit(runJob(jobOpts{statePath: *statePath, probes: probes, sh: sh, clock: stickClock, noOpen: true, forceTidy: true, skipDNS: true, skipHotel: true, skipClock: true}))
		case "portal":
			os.Exit(runJob(jobOpts{statePath: *statePath, probes: probes, sh: sh, clock: stickClock, noOpen: *dryOpen, skipTidy: true, skipDNS: true, skipHotel: true, skipClock: true}))
		case "hotel":
			st := loadState(*statePath)
			hopts.validated = *validated
			wait := handleHotel(sh, st, hopts)
			saveState(*statePath, st)
			fmt.Printf("hotel: followup=%v\n", wait)
			return
		default:
			fatal("unknown mode %q", *mode)
		}
	}

	if *printOnly {
		tz, err := lookupTimezone(15 * time.Second)
		if err != nil {
			fatal("lookup failed: %v", err)
		}
		fmt.Println(tz)
		return
	}

	window := 8 * time.Minute
	if *once {
		window = 20 * time.Second
	}
	if err := tzLoop(*keyPath, *adbAddr, *forceAdb, *offerKey, window); err != nil {
		fatal("giving up: %v", err)
	}
}

func tzLoop(keyPath, adbAddr string, forceAdb, offerKey bool, window time.Duration) error {
	deadline := time.Now().Add(window)
	backoff := 5 * time.Second
	for {
		err := runOnce(keyPath, adbAddr, forceAdb, offerKey)
		if err == nil {
			return nil
		}
		logf("attempt failed: %v", err)
		if time.Now().Add(backoff).After(deadline) {
			return err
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
		{"ipinfo.io:80", "/json", "worldtime"},
		{"ipinfo.io:80", "/timezone", "line"},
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
	for _, d := range extraDNS {
		add(d)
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
	req := fmt.Sprintf("GET %s HTTP/1.0\r\nHost: %s\r\nUser-Agent: TravelStickTZ/1.0\r\nAccept: application/json,text/plain,*/*\r\nConnection: close\r\n\r\n", path, strings.Split(host, ":")[0])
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
