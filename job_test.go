package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeShell struct {
	cmds []string
	resp func(cmd string) (string, int)
}

func (f *fakeShell) run(cmd string) (string, int, error) {
	f.cmds = append(f.cmds, cmd)
	if f.resp != nil {
		o, rc := f.resp(cmd)
		return o, rc, nil
	}
	return "", 0, nil
}

func (f *fakeShell) count(sub string) int {
	n := 0
	for _, c := range f.cmds {
		if strings.HasPrefix(c, sub) || (!strings.HasPrefix(c, "echo ") && strings.Contains(c, sub)) {
			n++
		}
	}
	return n
}

func servers(t *testing.T) (online, redirect, html *httptest.Server) {
	online = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	redirect = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://portal.hotel.example/login?ap=1&x='y", http.StatusFound)
	}))
	html = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><meta http-equiv="refresh" content="0; url=http://wifi.inn.example/splash"></html>`))
	}))
	t.Cleanup(func() { online.Close(); redirect.Close(); html.Close() })
	return
}

func TestCheckPortal(t *testing.T) {
	on, red, html := servers(t)
	if r := checkPortal([]string{on.URL + "/generate_204"}, 3*time.Second); r.Kind != "online" {
		t.Fatalf("want online got %+v", r)
	}
	r := checkPortal([]string{red.URL + "/generate_204"}, 3*time.Second)
	if r.Kind != "portal" || !strings.HasPrefix(r.URL, "http://portal.hotel.example/login") || r.Key != "host:portal.hotel.example" {
		t.Fatalf("redirect: %+v", r)
	}
	r = checkPortal([]string{html.URL + "/generate_204"}, 3*time.Second)
	if r.Kind != "portal" || r.URL != "http://wifi.inn.example/splash" {
		t.Fatalf("meta refresh: %+v", r)
	}
	// fallback: first probe dead, second online
	r = checkPortal([]string{"http://127.0.0.1:1/generate_204", on.URL + "/gen_204"}, 2*time.Second)
	if r.Kind != "online" {
		t.Fatalf("fallback: %+v", r)
	}
	r = checkPortal([]string{"http://127.0.0.1:1/generate_204"}, 2*time.Second)
	if r.Kind != "offline" {
		t.Fatalf("offline: %+v", r)
	}
}

func TestJobPortalRateLimitAndTzAfterOnline(t *testing.T) {
	on, red, _ := servers(t)
	state := filepath.Join(t.TempDir(), "s.json")
	sh := &fakeShell{resp: func(c string) (string, int) {
		if strings.HasPrefix(c, "cmd package resolve-activity") {
			return "priority=0 preferredOrder=0\norg.mozilla.tv.firefox/org.mozilla.tv.firefox.MainActivity", 0
		}
		return "Starting: Intent", 0
	}}
	tzRuns := 0
	o := jobOpts{statePath: state, probes: []string{red.URL + "/generate_204"}, sh: sh.run,
		clock: func() (string, int) { return "2026-11-19", 15 }, skipTidy: true,
		tzFix: func() error { tzRuns++; return nil }}
	if c := runJob(o); c != exitPortal {
		t.Fatalf("exit %d", c)
	}
	if sh.count("am start") != 1 || !strings.Contains(strings.Join(sh.cmds, "\n"), `-d 'http://portal.hotel.example/login?ap=1&x='\''y'`) {
		t.Fatalf("open cmds: %q", sh.cmds)
	}
	runJob(o)
	runJob(o)
	if sh.count("am start") != 1 {
		t.Fatalf("reopened within 10 min: %q", sh.cmds)
	}
	// age the entry past 10 minutes -> reopens
	st := loadState(state)
	for k := range st.PortalOpened {
		st.PortalOpened[k] = time.Now().Add(-11 * time.Minute).Unix()
	}
	saveState(state, st)
	runJob(o)
	if sh.count("am start") != 2 {
		t.Fatalf("did not reopen after 10 min")
	}
	if sh.count("cmd deviceidle whitelist +mk.bst.tzauto") != 1 {
		t.Fatalf("standby exemption should run once per day: %q", sh.cmds)
	}
	if tzRuns != 0 {
		t.Fatalf("tz ran while behind portal")
	}
	o.probes = []string{on.URL + "/generate_204"}
	if c := runJob(o); c != 0 || tzRuns != 1 {
		t.Fatalf("online: code=%d tz=%d", c, tzRuns)
	}
	if st := loadState(state); st.LastStatus != "online" || len(st.PortalOpened) != 0 {
		t.Fatalf("state %+v", st)
	}
}

func TestOpenPortalFallbacks(t *testing.T) {
	sh := &fakeShell{resp: func(c string) (string, int) {
		switch {
		case strings.HasPrefix(c, "cmd package resolve-activity"):
			return "android/com.android.internal.app.ResolverActivity", 0
		case c == "pm list packages":
			return "package:com.netflix.ninja\npackage:com.phlox.tvwebbrowser\n", 0
		}
		return "Starting", 0
	}}
	if err := openPortal(sh.run, "http://p.example/"); err != nil || sh.count("-p com.phlox.tvwebbrowser") != 1 {
		t.Fatalf("%v %q", err, sh.cmds)
	}
	sh2 := &fakeShell{resp: func(c string) (string, int) {
		if strings.HasPrefix(c, "cmd package resolve-activity") {
			return "No activity found", 0
		}
		return "", 0
	}}
	if err := openPortal(sh2.run, "http://p.example/"); err != nil || sh2.count("WIFI_SETTINGS") != 1 {
		t.Fatalf("%v %q", err, sh2.cmds)
	}
}

func TestTidy(t *testing.T) {
	st := &jobState{}
	now := time.Now()
	if !tidyDue(st, "2026-11-19", 4, now) {
		t.Fatal("4am should be due")
	}
	st.LastTidyDate, st.LastTidyUnix = "2026-11-18", now.Add(-20*time.Hour).Unix()
	if tidyDue(st, "2026-11-19", 15, now) {
		t.Fatal("3pm, ran yesterday: not due")
	}
	st.LastTidyUnix = now.Add(-50 * time.Hour).Unix()
	if !tidyDue(st, "2026-11-19", 15, now) {
		t.Fatal("catch-up after 48h")
	}
	st.LastTidyDate = "2026-11-19"
	if tidyDue(st, "2026-11-19", 5, now) {
		t.Fatal("already done today")
	}

	// trim-caches works: one run, nothing else, log line written
	sh := &fakeShell{resp: func(c string) (string, int) {
		if strings.HasPrefix(c, "df") {
			return "/dev/block/dm-5 5000000 4000000 1000000 80% /data", 0
		}
		return "", 0
	}}
	state := filepath.Join(t.TempDir(), "s.json")
	o := jobOpts{statePath: state, probes: []string{"http://127.0.0.1:1/generate_204"}, sh: sh.run,
		clock: func() (string, int) { return "2026-11-19", 4 }}
	runJob(o)
	runJob(o)
	if sh.count("pm trim-caches 999G") != 1 || sh.count("echo ") != 1 || sh.count("pm clear") != 0 {
		t.Fatalf("cmds %q", sh.cmds)
	}

	// trim fails on SDK 34: per-app cache-only, skipping streaming apps; never plain pm clear
	sh2 := &fakeShell{resp: func(c string) (string, int) {
		switch {
		case strings.HasPrefix(c, "pm trim-caches"):
			return "Exception occurred", 255
		case strings.HasPrefix(c, "getprop"):
			return "34", 0
		case c == "pm list packages -3":
			return "package:com.netflix.ninja\npackage:com.example.game\npackage:com.tailscale.ipn\npackage:mk.bst.tzauto\n", 0
		case strings.HasPrefix(c, "pm clear --cache-only"):
			return "Success", 0
		}
		return "", 0
	}}
	line, err := runTidy(sh2.run, "x")
	if err != nil || !strings.Contains(line, "apps=com.example.game") || sh2.count("pm clear --cache-only") != 1 {
		t.Fatalf("%v %s %q", err, line, sh2.cmds)
	}
	for _, c := range sh2.cmds {
		if strings.HasPrefix(c, "pm clear") && !strings.Contains(c, "--cache-only") {
			t.Fatalf("plain pm clear: %s", c)
		}
	}
	// old SDK: no fallback at all
	sh3 := &fakeShell{resp: func(c string) (string, int) {
		if strings.HasPrefix(c, "pm trim-caches") {
			return "Error", 1
		}
		if strings.HasPrefix(c, "getprop") {
			return "30", 0
		}
		return "", 0
	}}
	if _, err := runTidy(sh3.run, "x"); err == nil || sh3.count("pm clear") != 0 {
		t.Fatalf("old sdk: %v %q", err, sh3.cmds)
	}
}

func TestTidyWaitsForAdb(t *testing.T) {
	down := true
	sh := &fakeShell{}
	run := func(c string) (string, int, error) {
		if down {
			return "", -1, errNoAdb
		}
		return sh.run(c)
	}
	state := filepath.Join(t.TempDir(), "s.json")
	o := jobOpts{statePath: state, probes: []string{"http://127.0.0.1:1/x_204"}, sh: run, skipDNS: true,
		clock: func() (string, int) { return "2026-11-19", 4 }}
	runJob(o)
	if loadState(state).LastTidyDate != "" {
		t.Fatal("marked tidy done without adb")
	}
	down = false
	runJob(o)
	if loadState(state).LastTidyDate != "2026-11-19" || sh.count("pm trim-caches") != 1 {
		t.Fatalf("tidy did not run once adb came up: %q", sh.cmds)
	}
}

func TestSplitRC(t *testing.T) {
	o, rc, err := splitRC("Success\n__RC=0\n")
	if o != "Success" || rc != 0 || err != nil {
		t.Fatal(o, rc, err)
	}
}
