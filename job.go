package main

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Exit code the Java side uses to schedule a quick follow-up check while a
// captive portal is still blocking the network.
const exitPortal = 10

const (
	portalReopenEvery = 10 * time.Minute
	tidyHourStart     = 4 // local hour on the stick
	tidyHourEnd       = 7 // exclusive
	tidyCatchUp       = 48 * time.Hour
	tidyLogPath       = "/data/local/tmp/tzauto-tidy.log"
)

var defaultProbes = []string{
	"http://connectivitycheck.gstatic.com/generate_204",
	"http://www.google.com/gen_204",
	"http://captive.apple.com/hotspot-detect.html",
}

// Apps whose data must never be touched. Cache trimming via `pm trim-caches`
// is system-wide and cache-only; the per-package fallback skips these entirely.
var skipPackages = map[string]bool{
	"mk.bst.tzauto":                             true,
	"com.tailscale.ipn":                         true,
	"com.netflix.ninja":                         true,
	"com.netflix.mediaclient":                   true,
	"com.google.android.youtube.tv":             true,
	"com.google.android.youtube.tvkids":         true,
	"com.google.android.youtube.tvmusic":        true,
	"com.google.android.apps.youtube.unplugged": true,
	"com.amazon.amazonvideo.livingroom":         true,
	"com.disney.disneyplus":                     true,
	"com.hulu.livingroomplus":                   true,
	"com.wbd.stream":                            true,
	"com.hbo.hbonow":                            true,
	"com.peacocktv.peacockandroid":              true,
	"com.cbs.ott":                               true,
	"com.paramountplus.android":                 true,
	"com.apple.atve.androidtv.appletv":          true,
	"com.plexapp.android":                       true,
	"tv.pluto.android":                          true,
	"com.sling":                                 true,
	"com.spotify.tv.android":                    true,
	"com.espn.score_center":                     true,
	"com.fubo.firetv.screen":                    true,
	"com.philo.philo.google":                    true,
	"com.tubitv":                                true,
	"com.roku.web.trc":                          true,
	"org.xbmc.kodi":                             true,
}

// Known TV browsers, tried in order when no default handler resolves.
var knownBrowsers = []string{
	"com.seraphic.openinet.pre",
	"com.seraphic.openinet",
	"com.android.chrome",
	"org.mozilla.tv.firefox",
	"com.phlox.tvwebbrowser",
	"com.opera.browser",
	"com.cloudmosa.puffinTV",
	"com.android.browser",
	"org.chromium.webview_shell",
}

type jobState struct {
	LastStatus   string           `json:"last_status"`
	PortalOpened map[string]int64 `json:"portal_opened"`
	LastTidyDate string           `json:"last_tidy_date"`
	LastTidyUnix int64            `json:"last_tidy_unix"`

	PrivateDNSSet  string `json:"private_dns_set,omitempty"`
	LastDNSChange  int64  `json:"last_dns_change,omitempty"`
	DNSFixFailedAt int64  `json:"dns_fix_failed_at,omitempty"`
	ExemptDate     string `json:"exempt_date,omitempty"`

	DisconnectedSince int64            `json:"disconnected_since,omitempty"`
	HotelTried        map[string]int64 `json:"hotel_tried,omitempty"`
	HotelSuggested    []string         `json:"hotel_suggested,omitempty"`
	HotelWifiBounced  map[string]int64 `json:"hotel_wifi_bounced,omitempty"`

	LastGoodTimeMs     int64 `json:"last_good_time_ms,omitempty"`
	LastClockFix       int64 `json:"last_clock_fix,omitempty"`
	LastClockReconnect int64 `json:"last_clock_reconnect,omitempty"`
}

func loadState(path string) *jobState {
	st := &jobState{PortalOpened: map[string]int64{}}
	b, err := os.ReadFile(path)
	if err == nil {
		_ = json.Unmarshal(b, st)
	}
	if st.PortalOpened == nil {
		st.PortalOpened = map[string]int64{}
	}
	return st
}

func saveState(path string, st *jobState) {
	// drop stale portal entries
	cut := time.Now().Add(-24 * time.Hour).Unix()
	for k, v := range st.PortalOpened {
		if v < cut {
			delete(st.PortalOpened, k)
		}
	}
	for k, v := range st.HotelTried {
		if v < cut {
			delete(st.HotelTried, k)
		}
	}
	for k, v := range st.HotelWifiBounced {
		if v < cut {
			delete(st.HotelWifiBounced, k)
		}
	}
	b, _ := json.Marshal(st)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// shellFn runs a command in an adb shell on the stick and returns its output
// and exit status.
type shellFn func(cmd string) (out string, rc int, err error)

func newAdbShell(keyPath, adbAddr string) shellFn { return adbShellFn(keyPath, adbAddr, false) }

// newAdbShellOffer offers the app's public key if it is not yet authorized,
// which makes the device show its "Allow USB debugging?" prompt.
func newAdbShellOffer(keyPath, adbAddr string) shellFn { return adbShellFn(keyPath, adbAddr, true) }

func adbShellFn(keyPath, adbAddr string, offer bool) shellFn {
	var key *rsa.PrivateKey
	return func(cmd string) (string, int, error) {
		if key == nil {
			k, err := loadPrivateKey(keyPath)
			if err != nil {
				return "", -1, err
			}
			key = k
		}
		out, err := adbShell(adbAddr, key, pubPathForKey(keyPath), cmd+"; echo __RC=$?", offer, 120*time.Second)
		if err != nil {
			return out, -1, err
		}
		return splitRC(out)
	}
}

func splitRC(out string) (string, int, error) {
	i := strings.LastIndex(out, "__RC=")
	if i < 0 {
		return out, -1, fmt.Errorf("no exit status")
	}
	rc, err := strconv.Atoi(strings.TrimSpace(out[i+5:]))
	if err != nil {
		rc = -1
	}
	return strings.TrimRight(out[:i], "\r\n"), rc, nil
}

// ---------- captive portal ----------

type probeResult struct {
	Kind  string // online | portal | offline
	URL   string // sign-in URL when Kind == portal
	Key   string // per-network rate-limit key
	Probe string
	Note  string
}

func httpClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ip, err := resolveHost(host, timeout)
			if err != nil {
				return nil, err
			}
			d := net.Dialer{Timeout: timeout}
			return d.DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
		},
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func checkPortal(probes []string, timeout time.Duration) probeResult {
	c := httpClient(timeout)
	var errs []string
	for _, p := range probes {
		req, err := http.NewRequest("GET", p, nil)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android) TravelStickTZ/1.1")
		resp, err := c.Do(req)
		if err != nil {
			errs = append(errs, p+": "+err.Error())
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		if isOnlineResponse(p, resp.StatusCode, body) {
			return probeResult{Kind: "online", Probe: p}
		}
		target := p
		if loc := resp.Header.Get("Location"); loc != "" && resp.StatusCode >= 300 && resp.StatusCode < 400 {
			if u, err := url.Parse(p); err == nil {
				if l, err := u.Parse(loc); err == nil {
					target = l.String()
				}
			}
		} else if m := metaRefreshRe.FindSubmatch(body); m != nil {
			if u, err := url.Parse(p); err == nil {
				if l, err := u.Parse(string(m[1])); err == nil {
					target = l.String()
				}
			}
		}
		if !safeURL(target) {
			target = p
		}
		key := "probe:" + p
		if u, err := url.Parse(target); err == nil && target != p {
			key = "host:" + u.Hostname()
		}
		return probeResult{Kind: "portal", URL: target, Key: key, Probe: p,
			Note: fmt.Sprintf("status=%d", resp.StatusCode)}
	}
	return probeResult{Kind: "offline", Note: strings.Join(errs, "; ")}
}

var metaRefreshRe = regexp.MustCompile(`(?i)<meta[^>]+http-equiv=["']?refresh["']?[^>]+url=([^"'>\s]+)`)

func isOnlineResponse(probe string, status int, body []byte) bool {
	if strings.HasSuffix(probe, "_204") || strings.HasSuffix(probe, "generate_204") {
		return status == 204 && len(strings.TrimSpace(string(body))) == 0
	}
	// captive.apple.com style
	return status == 200 && strings.Contains(string(body), "Success")
}

func safeURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	return !strings.ContainsAny(s, "\x00\r\n\t ") && len(s) < 2000
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func openPortal(sh shellFn, target string) error {
	q := shQuote(target)
	// 1) whatever handles a plain web link
	out, _, err := sh("cmd package resolve-activity --brief -a android.intent.action.VIEW -c android.intent.category.BROWSABLE -d " + shQuote("http://example.com/"))
	if err != nil {
		return err
	}
	comp := ""
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		l = strings.TrimSpace(l)
		if strings.Contains(l, "/") && !strings.Contains(l, " ") {
			comp = l
		}
	}
	if comp != "" && !strings.Contains(comp, "ResolverActivity") && !strings.HasPrefix(comp, "android/") {
		o, rc, err := sh("am start -a android.intent.action.VIEW -c android.intent.category.BROWSABLE -f 0x10000000 -n " + comp + " -d " + q)
		if err == nil && rc == 0 && !strings.Contains(o, "Error") {
			logf("portal: opened %s in %s", target, comp)
			return nil
		}
		logf("portal: default handler %s failed: %s", comp, strings.TrimSpace(o))
	}
	// 2) known browsers
	pk, _, _ := sh("pm list packages")
	for _, b := range knownBrowsers {
		if !strings.Contains(pk, "package:"+b+"\n") && !strings.HasSuffix(strings.TrimSpace(pk), "package:"+b) {
			continue
		}
		o, rc, err := sh("am start -a android.intent.action.VIEW -f 0x10000000 -p " + b + " -d " + q)
		if err == nil && rc == 0 && !strings.Contains(o, "Error") {
			logf("portal: opened %s in %s", target, b)
			return nil
		}
	}
	// 3) no browser: Wi-Fi settings, where the network shows its sign-in entry
	o, rc, err := sh("am start -a android.settings.WIFI_SETTINGS -f 0x10000000")
	if err == nil && rc == 0 && !strings.Contains(o, "Error") {
		logf("portal: no browser found; opened Wi-Fi settings")
		return nil
	}
	return fmt.Errorf("could not open portal page: %v %s", err, strings.TrimSpace(o))
}

// ---------- daily tidy ----------

type clock func() (date string, hour int)

func stickClock() (string, int) {
	if out, err := exec.Command("/system/bin/date", "+%Y-%m-%d %H").Output(); err == nil {
		f := strings.Fields(strings.TrimSpace(string(out)))
		if len(f) == 2 {
			if h, err := strconv.Atoi(f[1]); err == nil {
				return f[0], h
			}
		}
	}
	n := time.Now()
	return n.Format("2006-01-02"), n.Hour()
}

func tidyDue(st *jobState, date string, hour int, now time.Time) bool {
	if st.LastTidyDate == date {
		return false
	}
	if hour >= tidyHourStart && hour < tidyHourEnd {
		return true
	}
	// stick was off/asleep during the window for two days: catch up
	return st.LastTidyUnix == 0 || now.Sub(time.Unix(st.LastTidyUnix, 0)) > tidyCatchUp
}

func dataFree(sh shellFn) string {
	out, _, err := sh("df -k /data | tail -n 1")
	if err != nil {
		return "?"
	}
	f := strings.Fields(out)
	if len(f) >= 4 {
		return f[3] + "K free"
	}
	return strings.TrimSpace(out)
}

var errNoAdb = fmt.Errorf("local adb not available")

func runTidy(sh shellFn, stamp string) (string, error) {
	if _, _, err := sh("true"); err != nil {
		logf("tidy: skipped, local adb not usable yet: %v", err)
		return "", errNoAdb
	}
	before := dataFree(sh)
	out, rc, err := sh("pm trim-caches 999G")
	method := "pm trim-caches 999G"
	ok := err == nil && rc == 0 && !strings.Contains(out, "Exception") && !strings.Contains(out, "Error")
	cleared := []string{}
	if !ok {
		logf("tidy: trim-caches failed rc=%d err=%v out=%s", rc, err, strings.TrimSpace(out))
		sdkOut, _, _ := sh("getprop ro.build.version.sdk")
		sdk, _ := strconv.Atoi(strings.TrimSpace(sdkOut))
		// `pm clear --cache-only` only exists on Android 14+; never fall back
		// to a plain `pm clear`, which would wipe data and logins.
		if sdk >= 34 {
			method = "pm clear --cache-only (per app)"
			pk, _, _ := sh("pm list packages -3")
			var pkgs []string
			for _, l := range strings.Split(pk, "\n") {
				p := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "package:"))
				if p != "" && !skipPackages[p] && pkgRe.MatchString(p) {
					pkgs = append(pkgs, p)
				}
			}
			sort.Strings(pkgs)
			for _, p := range pkgs {
				o, rc, err := sh("pm clear --cache-only " + p)
				if err == nil && rc == 0 && strings.Contains(o, "Success") {
					cleared = append(cleared, p)
				}
			}
			ok = true
		} else {
			method = "none (trim-caches failed, SDK " + strings.TrimSpace(sdkOut) + ")"
		}
	}
	after := dataFree(sh)
	line := fmt.Sprintf("%s tidy method=%q before=%s after=%s", stamp, method, before, after)
	if len(cleared) > 0 {
		line += " apps=" + strings.Join(cleared, ",")
	}
	if !ok {
		line += " FAILED"
	}
	_, _, _ = sh("echo " + shQuote(line) + " >> " + tidyLogPath + " && tail -n 200 " + tidyLogPath + " > " + tidyLogPath + ".tmp && mv " + tidyLogPath + ".tmp " + tidyLogPath)
	logf("%s", line)
	if !ok {
		return line, fmt.Errorf("tidy failed")
	}
	return line, nil
}

var pkgRe = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// ---------- job ----------

type jobOpts struct {
	statePath string
	probes    []string
	sh        shellFn
	clock     clock
	tzFix     func() error
	forceTidy bool
	skipTidy  bool
	noOpen    bool
	validated string // Android's view of the active network: yes | no | ""
	netDNS    []string
	checks    *netChecks
	skipDNS   bool
	skipHotel bool
	hotel     hotelOpts
	skipClock bool
	clockOpts clockOpts
}

// runJob does one pass: captive-portal check, time zone fix when online,
// and the daily tidy when due. Returns the process exit code.
func runJob(o jobOpts) int {
	st := loadState(o.statePath)
	defer saveState(o.statePath, st)
	code := 0

	var clockRes clockResult
	if !o.skipClock {
		co := o.clockOpts
		co.validated = o.validated
		clockRes = handleClock(o.sh, st, co)
	}

	hotelWait := false
	if !o.skipHotel {
		h := o.hotel
		h.validated = o.validated
		h.clockJustFixed = clockRes.Fixed
		hotelWait = handleHotel(o.sh, st, h)
	}

	res := checkPortal(o.probes, 8*time.Second)
	logf("network: %s %s %s", res.Kind, res.URL, res.Note)
	prev := st.LastStatus
	switch res.Kind {
	case "portal":
		code = exitPortal
		last := st.PortalOpened[res.Key]
		if last != 0 && time.Since(time.Unix(last, 0)) < portalReopenEvery {
			logf("portal: opened %s ago for %s; not reopening", time.Since(time.Unix(last, 0)).Round(time.Second), res.Key)
		} else if o.noOpen {
			logf("portal: would open %s (dry run)", res.URL)
			st.PortalOpened[res.Key] = time.Now().Unix()
		} else if err := openPortal(o.sh, res.URL); err != nil {
			logf("portal: %v", err)
		} else {
			st.PortalOpened[res.Key] = time.Now().Unix()
		}
		st.LastStatus = "portal"
	case "online":
		if prev != "online" {
			logf("internet is back (was %q); fixing time zone now", prev)
		}
		st.PortalOpened = map[string]int64{}
		st.LastStatus = "online"
		if o.tzFix != nil {
			if err := o.tzFix(); err != nil {
				logf("tz fix failed: %v", err)
				code = 1
			}
		}
	default:
		st.LastStatus = "offline"
	}

	// Keep the app out of App Standby (a never-opened headless app lands in the
	// "never" bucket and its jobs stop running). Checked once a day.
	if o.clock != nil && !o.skipDNS {
		if date, _ := o.clock(); st.ExemptDate != date {
			out, rc, err := o.sh("cmd deviceidle whitelist +mk.bst.tzauto")
			if err == nil && rc == 0 {
				st.ExemptDate = date
			} else {
				logf("standby exemption failed: rc=%d err=%v %s", rc, err, strings.TrimSpace(out))
			}
		}
	}

	if !o.skipDNS {
		c := realNetChecks(o.netDNS)
		if o.checks != nil {
			c = *o.checks
		}
		handleDNS(o.sh, st, res, o.validated, len(o.netDNS) > 0, c)
	}

	if !o.skipTidy {
		date, hour := o.clock()
		if o.forceTidy || tidyDue(st, date, hour, time.Now()) {
			// Record the attempt even on failure so a broken step is not
			// retried every 15 minutes; it tries again tomorrow.
			if _, err := runTidy(o.sh, date+" "+fmt.Sprintf("%02d", hour)+"h"); err != errNoAdb {
				st.LastTidyDate = date
				st.LastTidyUnix = time.Now().Unix()
			}
		}
	}
	if code == 0 && (hotelWait || clockRes.Reconnected) {
		code = exitHotelWait
	}
	return code
}
