package main

import (
	"strings"
	"testing"
	"time"
)

type fakeSettings struct {
	fakeShell
	vals map[string]string
}

func newFakeSettings(mode string) *fakeSettings {
	f := &fakeSettings{vals: map[string]string{"private_dns_mode": mode, "private_dns_specifier": "null"}}
	f.resp = func(c string) (string, int) {
		fs := strings.Fields(c)
		if len(fs) >= 4 && fs[0] == "settings" && fs[1] == "get" {
			return f.vals[fs[3]], 0
		}
		if len(fs) >= 5 && fs[0] == "settings" && fs[1] == "put" {
			f.vals[fs[3]] = fs[4]
		}
		return "", 0
	}
	return f
}

func (f *fakeSettings) puts() int { return f.count("settings put") }

type world struct {
	ip, netDNS bool
	dot        map[string]bool
	t          time.Time
}

func (w *world) checks() netChecks {
	return netChecks{
		rawIP:        func() bool { return w.ip },
		networkDNSOK: func() bool { return w.netDNS },
		dotReachable: func(h string) bool { return w.dot[h] },
		now:          func() time.Time { return w.t },
	}
}

var online = probeResult{Kind: "online"}
var portal = probeResult{Kind: "portal", URL: "http://p/"}
var offline = probeResult{Kind: "offline"}

func TestDNSHealthyNetworkUntouched(t *testing.T) {
	f := newFakeSettings("null")
	w := &world{ip: true, netDNS: true, dot: map[string]bool{"one.one.one.one": true}, t: time.Now()}
	st := &jobState{}
	handleDNS(f.run, st, online, "yes", true, w.checks())
	if len(f.cmds) != 0 || st.PrivateDNSSet != "" {
		t.Fatalf("touched healthy network: %q", f.cmds)
	}
}

func TestDNSBrokenSwitchesToCloudflare(t *testing.T) {
	f := newFakeSettings("null")
	w := &world{ip: true, netDNS: false, dot: map[string]bool{"one.one.one.one": true, "dns.google": true}, t: time.Now()}
	st := &jobState{}
	handleDNS(f.run, st, offline, "no", true, w.checks())
	if f.vals["private_dns_mode"] != "hostname" || f.vals["private_dns_specifier"] != "one.one.one.one" || st.PrivateDNSSet != "one.one.one.one" {
		t.Fatalf("not switched: %v %q", f.vals, f.cmds)
	}
	if f.count("echo ") != 1 || !strings.Contains(f.cmds[len(f.cmds)-1], dnsLogPath) {
		t.Fatalf("change not logged: %q", f.cmds)
	}
	// stays put on later healthy runs
	n := f.puts()
	w.t = w.t.Add(time.Hour)
	handleDNS(f.run, st, online, "yes", true, w.checks())
	if f.puts() != n || st.PrivateDNSSet == "" {
		t.Fatal("changed a working setup")
	}
}

func TestDNSFallsBackToGoogle(t *testing.T) {
	f := newFakeSettings("opportunistic")
	w := &world{ip: true, dot: map[string]bool{"dns.google": true}, t: time.Now()}
	st := &jobState{}
	handleDNS(f.run, st, online, "no", true, w.checks())
	if f.vals["private_dns_specifier"] != "dns.google" {
		t.Fatalf("%v", f.vals)
	}
}

func TestDNSNoChangeCases(t *testing.T) {
	cases := []struct {
		name  string
		mode  string
		w     world
		res   probeResult
		netOK bool
	}{
		{"portal", "null", world{ip: true, dot: map[string]bool{"one.one.one.one": true}}, portal, true},
		{"no raw IP", "null", world{ip: false, dot: map[string]bool{"one.one.one.one": true}}, offline, true},
		{"user chose off", "off", world{ip: true, dot: map[string]bool{"one.one.one.one": true}}, offline, true},
		{"user own hostname", "hostname", world{ip: true, dot: map[string]bool{"one.one.one.one": true}}, offline, true},
		{"DoT blocked", "null", world{ip: true, dot: map[string]bool{}}, offline, true},
		{"no network DNS info", "null", world{ip: true, dot: map[string]bool{"one.one.one.one": true}}, offline, false},
	}
	for _, c := range cases {
		f := newFakeSettings(c.mode)
		c.w.t = time.Now()
		st := &jobState{}
		handleDNS(f.run, st, c.res, "no", c.netOK, c.w.checks())
		if f.puts() != 0 || st.PrivateDNSSet != "" {
			t.Errorf("%s: changed settings %q", c.name, f.cmds)
		}
	}
}

func TestDNSRevertOnPortal(t *testing.T) {
	f := newFakeSettings("null")
	w := &world{ip: true, dot: map[string]bool{"one.one.one.one": true}, t: time.Now()}
	st := &jobState{}
	handleDNS(f.run, st, offline, "no", true, w.checks())
	w.t = w.t.Add(time.Minute)
	handleDNS(f.run, st, portal, "no", true, w.checks())
	if f.vals["private_dns_mode"] != "opportunistic" || st.PrivateDNSSet != "" {
		t.Fatalf("not reverted on portal: %v", f.vals)
	}
	// and not re-forced while the portal is still up
	w.t = w.t.Add(2 * time.Hour)
	handleDNS(f.run, st, portal, "no", true, w.checks())
	if f.vals["private_dns_mode"] != "opportunistic" {
		t.Fatal("forced during portal")
	}
}

func TestDNSRevertWhenItDidNotHelpAndBackoff(t *testing.T) {
	f := newFakeSettings("null")
	w := &world{ip: true, dot: map[string]bool{"one.one.one.one": true}, t: time.Now()}
	st := &jobState{}
	handleDNS(f.run, st, offline, "no", true, w.checks())
	// within grace: keep
	w.t = w.t.Add(2 * time.Minute)
	handleDNS(f.run, st, online, "no", true, w.checks())
	if st.PrivateDNSSet == "" {
		t.Fatal("reverted inside grace period")
	}
	// after grace, still not validated: revert
	w.t = w.t.Add(10 * time.Minute)
	handleDNS(f.run, st, online, "no", true, w.checks())
	if f.vals["private_dns_mode"] != "opportunistic" || st.DNSFixFailedAt == 0 {
		t.Fatalf("not reverted: %v", f.vals)
	}
	// rate limit: no re-set for 6h
	n := f.puts()
	for i := 0; i < 12; i++ { // 6h of 30-minute runs
		w.t = w.t.Add(30 * time.Minute)
		handleDNS(f.run, st, offline, "no", true, w.checks())
	}
	if f.puts() != n+2 { // exactly one re-set (2 puts) after the 6h backoff
		t.Fatalf("puts=%d want %d: %q", f.puts(), n+2, f.cmds)
	}
}

func TestDNSRevertWhenDoTBlocked(t *testing.T) {
	f := newFakeSettings("null")
	w := &world{ip: true, dot: map[string]bool{"one.one.one.one": true}, t: time.Now()}
	st := &jobState{}
	handleDNS(f.run, st, offline, "no", true, w.checks())
	w.dot = map[string]bool{}
	w.t = w.t.Add(time.Minute)
	handleDNS(f.run, st, online, "no", true, w.checks())
	if f.vals["private_dns_mode"] != "opportunistic" {
		t.Fatal("not reverted when DoT blocked")
	}
}

func TestDNSHandsOffIfUserChangedIt(t *testing.T) {
	f := newFakeSettings("null")
	w := &world{ip: true, dot: map[string]bool{"one.one.one.one": true}, t: time.Now()}
	st := &jobState{}
	handleDNS(f.run, st, offline, "no", true, w.checks())
	f.vals["private_dns_specifier"] = "dns.quad9.net"
	n := f.puts()
	w.t = w.t.Add(time.Hour)
	handleDNS(f.run, st, portal, "no", true, w.checks())
	if f.puts() != n || st.PrivateDNSSet != "" {
		t.Fatal("overrode user's own setting")
	}
}
