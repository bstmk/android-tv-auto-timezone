package main

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

// Private DNS fallback: when the network's own DNS is broken but raw IP
// works (classic phone-hotspot "connected, no internet"), switch Android's
// Private DNS to a public DNS-over-TLS resolver. Revert to automatic only if
// that breaks things, and never force it while a captive portal is up.

const (
	dnsLogPath       = "/data/local/tmp/tzauto-dns.log"
	dnsChangeMinGap  = 30 * time.Minute
	dnsFailedBackoff = 6 * time.Hour
	dnsBrokenGrace   = 5 * time.Minute
)

type dnsProvider struct {
	Host string
	IPs  []string
}

var dnsProviders = []dnsProvider{
	{"one.one.one.one", []string{"1.1.1.1", "1.0.0.1"}},
	{"dns.google", []string{"8.8.8.8", "8.8.4.4"}},
}

// netChecks are swappable for tests.
type netChecks struct {
	rawIP        func() bool
	networkDNSOK func() bool
	dotReachable func(host string) bool
	now          func() time.Time
}

func realNetChecks(networkDNS []string) netChecks {
	return netChecks{
		rawIP: func() bool {
			for _, a := range []string{"1.1.1.1:443", "8.8.8.8:443", "9.9.9.9:443"} {
				if tcpOK(a, 4*time.Second) {
					return true
				}
			}
			return false
		},
		networkDNSOK: func() bool { return dnsWorksVia(networkDNS, 4*time.Second) },
		dotReachable: func(host string) bool {
			for _, p := range dnsProviders {
				if p.Host != host {
					continue
				}
				for _, ip := range p.IPs {
					if tcpOK(net.JoinHostPort(ip, "853"), 4*time.Second) {
						return true
					}
				}
			}
			return false
		},
		now: time.Now,
	}
}

func tcpOK(addr string, timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// dnsWorksVia resolves well-known names using only the network's DNS servers.
func dnsWorksVia(servers []string, timeout time.Duration) bool {
	for _, s := range servers {
		srv := s
		if !strings.Contains(srv, "]:") && strings.Count(srv, ":") != 1 {
			if strings.Contains(srv, ":") {
				srv = "[" + strings.Trim(srv, "[]") + "]:53"
			} else {
				srv += ":53"
			}
		}
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			return d.DialContext(ctx, "udp", srv)
		}}
		for _, name := range []string{"connectivitycheck.gstatic.com", "google.com"} {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			ips, err := r.LookupHost(ctx, name)
			cancel()
			if err == nil && len(ips) > 0 {
				return true
			}
		}
	}
	return false
}

func stickLog(sh shellFn, path, line string) {
	logf("%s", line)
	_, _, _ = sh("echo " + shQuote(line) + " >> " + path + " && tail -n 200 " + path + " > " + path + ".tmp && mv " + path + ".tmp " + path)
}

func settingGet(sh shellFn, key string) string {
	out, _, err := sh("settings get global " + key)
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(out)
}

// handleDNS runs once per job after the captive-portal check.
func handleDNS(sh shellFn, st *jobState, res probeResult, validated string, haveNetDNS bool, c netChecks) {
	now := c.now()
	stamp := stickTime(now).Format("2006-01-02 15:04:05")
	revert := func(why string) {
		_, rc, err := sh("settings put global private_dns_mode opportunistic")
		stickLog(sh, dnsLogPath, fmt.Sprintf("%s private DNS -> automatic (was %s): %s rc=%d err=%v", stamp, st.PrivateDNSSet, why, rc, err))
		st.PrivateDNSSet = ""
		st.LastDNSChange = now.Unix()
	}

	if st.PrivateDNSSet != "" {
		mode, spec := settingGet(sh, "private_dns_mode"), settingGet(sh, "private_dns_specifier")
		if mode == "?" {
			return // adb unavailable; try next run
		}
		if mode != "hostname" || spec != st.PrivateDNSSet {
			logf("dns: private DNS changed by someone else (%s/%s); hands off", mode, spec)
			st.PrivateDNSSet = ""
			return
		}
		since := now.Sub(time.Unix(st.LastDNSChange, 0))
		switch {
		case res.Kind == "portal":
			revert("captive portal detected")
		case !c.dotReachable(st.PrivateDNSSet) && c.rawIP():
			revert("DNS-over-TLS to " + st.PrivateDNSSet + " is blocked on this network")
			st.DNSFixFailedAt = now.Unix()
		case since > dnsBrokenGrace && (validated == "no" || res.Kind == "offline"):
			revert(fmt.Sprintf("still no internet %s after switching", since.Round(time.Minute)))
			st.DNSFixFailedAt = now.Unix()
		}
		return
	}

	// Never force private DNS while a sign-in page is up.
	if res.Kind == "portal" || !haveNetDNS {
		return
	}
	if c.networkDNSOK() {
		return
	}
	if !c.rawIP() {
		logf("dns: network DNS failing but no raw IP connectivity either; nothing to fix")
		return
	}
	mode := settingGet(sh, "private_dns_mode")
	if mode != "" && mode != "null" && mode != "opportunistic" {
		logf("dns: network DNS broken but private DNS mode is %q (user choice); leaving it", mode)
		return
	}
	if st.LastDNSChange != 0 && now.Sub(time.Unix(st.LastDNSChange, 0)) < dnsChangeMinGap {
		logf("dns: network DNS broken; last change too recent, waiting")
		return
	}
	if st.DNSFixFailedAt != 0 && now.Sub(time.Unix(st.DNSFixFailedAt, 0)) < dnsFailedBackoff {
		logf("dns: network DNS broken; private DNS failed recently, backing off")
		return
	}
	for _, p := range dnsProviders {
		if !c.dotReachable(p.Host) {
			continue
		}
		_, _, e1 := sh("settings put global private_dns_specifier " + p.Host)
		_, _, e2 := sh("settings put global private_dns_mode hostname")
		if e1 != nil || e2 != nil {
			logf("dns: could not set private DNS: %v %v", e1, e2)
			return
		}
		if settingGet(sh, "private_dns_mode") != "hostname" {
			logf("dns: private DNS setting did not stick")
			return
		}
		st.PrivateDNSSet = p.Host
		st.LastDNSChange = now.Unix()
		stickLog(sh, dnsLogPath, fmt.Sprintf("%s private DNS -> %s: network DNS failing while IP works (was %s, validated=%s)", stamp, p.Host, mode, validated))
		return
	}
	logf("dns: network DNS broken and no DNS-over-TLS provider reachable")
}
