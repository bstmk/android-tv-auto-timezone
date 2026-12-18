package main

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- hotel Wi-Fi auto-connect ----------
//
// When Wi-Fi is on but not connected to anything, look for an open (no
// password) network whose name contains one of these words and let Android
// join it. Matching is case-insensitive and by substring.
//
// EDIT THIS LIST to add or remove hotel networks.
var hotelSSIDWords = []string{
	"Hilton Honors", "Hilton", "DoubleTree", "Hampton", "Embassy Suites",
	"Homewood", "Home2", "Tru by Hilton",
	"Marriott", "Bonvoy", "Courtyard", "Fairfield", "SpringHill",
	"Residence Inn", "TownePlace", "Westin", "Sheraton",
	"Hyatt", "IHG", "Holiday Inn", "Sonesta",
}

const (
	hotelLogPath     = "/data/local/tmp/tzauto-hotelwifi.log"
	hotelRetryEvery  = 10 * time.Minute // never re-try the same SSID sooner
	hotelGrace       = 20 * time.Second // give Android a chance to rejoin a saved network first
	hotelSavedWait   = 3 * time.Minute  // a saved network in range gets this long before we step in
	hotelFollowupFor = 10 * time.Minute // quick re-checks for this long after a disconnect
	hotelJoinWait    = 45 * time.Second
	hotelBounceEvery = 15 * time.Minute // rate-limit Wi-Fi bounce for disabled saved hotel networks
)

// Exit code the Java side uses to schedule a ~1 min follow-up while the stick
// sits disconnected (or just joined a hotel network).
const exitHotelWait = 11

// sleep is swapped out in tests.
var hotelSleep = time.Sleep

type scanAP struct {
	BSSID string
	RSSI  int
	SSID  string
	Flags string
}

var bssidRe = regexp.MustCompile(`^[0-9a-fA-F]{2}(:[0-9a-fA-F]{2}){5}$`)
var flagsRe = regexp.MustCompile(`(\[[^\]]*\])+\s*$`)

// parseScanResults reads `cmd wifi list-scan-results`:
//
//	BSSID  Frequency  RSSI  Age(sec)  SSID  Flags
func parseScanResults(out string) []scanAP {
	var aps []scanAP
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimRight(l, "\r")
		f := strings.Fields(l)
		if len(f) < 5 || !bssidRe.MatchString(f[0]) {
			continue
		}
		rssi, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		flags := ""
		rest := l
		if m := flagsRe.FindStringIndex(rest); m != nil {
			flags = strings.TrimSpace(rest[m[0]:])
			rest = rest[:m[0]]
		}
		// drop the first four columns, what is left is the SSID
		for i := 0; i < 4; i++ {
			rest = strings.TrimLeft(rest, " \t")
			j := strings.IndexAny(rest, " \t")
			if j < 0 {
				rest = ""
				break
			}
			rest = rest[j:]
		}
		aps = append(aps, scanAP{BSSID: f[0], RSSI: rssi, SSID: strings.TrimSpace(rest), Flags: flags})
	}
	return aps
}

// isOpenNetwork: no WPA/WPA2/WPA3/WEP/802.1x/OWE, i.e. joinable without a password.
func isOpenNetwork(flags string) bool {
	u := strings.ToUpper(flags)
	for _, s := range []string{"WPA", "RSN", "WEP", "PSK", "EAP", "SAE", "OWE", "SUITE"} {
		if strings.Contains(u, s) {
			return false
		}
	}
	return true
}

func hotelMatch(ssid string) bool {
	s := strings.ToLower(ssid)
	for _, w := range hotelSSIDWords {
		if w != "" && strings.Contains(s, strings.ToLower(w)) {
			return true
		}
	}
	return false
}

// pickHotel returns the strongest open hotel network, skipping the given SSIDs.
func pickHotel(aps []scanAP, skip func(ssid string) bool) (scanAP, bool) {
	var c []scanAP
	for _, ap := range aps {
		if ap.SSID == "" || !isOpenNetwork(ap.Flags) || !hotelMatch(ap.SSID) || skip(ap.SSID) {
			continue
		}
		c = append(c, ap)
	}
	if len(c) == 0 {
		return scanAP{}, false
	}
	sort.SliceStable(c, func(i, j int) bool { return c[i].RSSI > c[j].RSSI })
	return c[0], true
}

type wifiStatus struct {
	Enabled   bool
	Connected bool
	SSID      string
	Busy      bool // supplicant is in the middle of joining something
}

var connectedRe = regexp.MustCompile(`Wifi is connected to "(.*)"`)
var suppRe = regexp.MustCompile(`Supplicant state: ([A-Z_]+)`)

func parseWifiStatus(out string) wifiStatus {
	var s wifiStatus
	s.Enabled = strings.Contains(out, "Wifi is enabled")
	if m := connectedRe.FindStringSubmatch(out); m != nil {
		s.Connected, s.SSID = true, m[1]
	}
	if m := suppRe.FindStringSubmatch(out); m != nil && !s.Connected {
		switch m[1] {
		case "DISCONNECTED", "SCANNING", "INACTIVE", "INTERFACE_DISABLED", "DORMANT", "UNINITIALIZED", "INVALID":
		default:
			s.Busy = true
		}
	}
	return s
}

// parseSavedSSIDs reads `cmd wifi list-networks`: "<id>  <ssid>  <security>".
func parseSavedSSIDs(out string) map[string]bool {
	m := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimRight(l, "\r"))
		if len(f) < 3 {
			continue
		}
		if _, err := strconv.Atoi(f[0]); err != nil {
			continue
		}
		t := strings.TrimSpace(l)
		t = strings.TrimSpace(t[len(f[0]):])
		t = strings.TrimSpace(t[:strings.LastIndex(t, f[len(f)-1])])
		if t != "" {
			m[t] = true
		}
	}
	return m
}

var ssidOKRe = regexp.MustCompile(`^[^\x00-\x1f\x7f]{1,32}$`)

type hotelOpts struct {
	dryRun     bool
	validated  string // "" = Android sees no real network at all
	statusFile string // testing: read wifi status from a file
	scanFile   string // testing: read scan results from a file
	savedFile  string // testing: read saved networks from a file
	now            func() time.Time
	clockJustFixed bool
}

// handleHotel runs before the portal check. It returns true when the Java side
// should come back in about a minute (still disconnected, or just joined).
func handleHotel(sh shellFn, st *jobState, o hotelOpts) bool {
	now := time.Now
	if o.now != nil {
		now = o.now
	}
	if st.HotelTried == nil {
		st.HotelTried = map[string]int64{}
	}
	if st.HotelWifiBounced == nil {
		st.HotelWifiBounced = map[string]int64{}
	}
	stamp := func() string { return stickTime(now()).Format("2006-01-02 15:04:05") }
	read := func(file, cmd string) (string, error) {
		if file != "" {
			b, err := os.ReadFile(file)
			return string(b), err
		}
		out, rc, err := sh(cmd)
		if err == nil && rc != 0 {
			err = fmt.Errorf("rc=%d", rc)
		}
		return out, err
	}
	status := func() (wifiStatus, error) {
		out, err := read(o.statusFile, "cmd wifi status")
		return parseWifiStatus(out), err
	}

	ws, err := status()
	if err != nil {
		logf("hotel: wifi status unavailable: %v", err)
		return false
	}
	if !ws.Enabled {
		st.DisconnectedSince = 0
		return false
	}
	if ws.Connected {
		st.DisconnectedSince = 0
		hotelCleanup(sh, st, ws.SSID, o.dryRun, stamp())
		return false
	}
	if o.validated != "" {
		// some other real network (e.g. Ethernet) is up; Wi-Fi isn't needed
		st.DisconnectedSince = 0
		return false
	}

	if o.clockJustFixed {
		st.HotelTried = map[string]int64{}
		st.HotelSuggested = nil
	}

	first := st.DisconnectedSince == 0
	if first {
		st.DisconnectedSince = now().Unix()
	}
	since := now().Sub(time.Unix(st.DisconnectedSince, 0))
	followup := since < hotelFollowupFor

	if first && o.statusFile == "" {
		// let Android rejoin a saved network on its own first
		hotelSleep(hotelGrace)
		if ws, err = status(); err != nil || !ws.Enabled || ws.Connected {
			if ws.Connected {
				st.DisconnectedSince = 0
			}
			return false
		}
	}
	if ws.Busy {
		logf("hotel: Wi-Fi is joining a network right now; hands off")
		return true
	}

	if o.scanFile == "" {
		_, _, _ = sh("cmd wifi start-scan")
		hotelSleep(6 * time.Second)
	}
	scanOut, err := read(o.scanFile, "cmd wifi list-scan-results")
	if err != nil {
		logf("hotel: scan results unavailable: %v", err)
		return followup
	}
	aps := parseScanResults(scanOut)

	savedOut, _ := read(o.savedFile, "cmd wifi list-networks")
	saved := parseSavedSSIDs(savedOut)
	for _, ap := range aps {
		if saved[ap.SSID] && !o.clockJustFixed && since < hotelSavedWait {
			logf("hotel: saved network %q is in range; letting Android join it (disconnected %s)", ap.SSID, since.Round(time.Second))
			return true
		}
	}

	// If a saved open hotel network is in range and Android gave up on it (e.g.
	// disabled after a no-internet failure before the clock synced), cycle Wi-Fi
	// once (rate-limited) without forgetting any saved network so Android clears
	// temporary selection blocklists and re-tries auto-join.
	if savedHotel, ok := pickHotel(aps, func(ssid string) bool {
		if !saved[ssid] {
			return true
		}
		t := st.HotelWifiBounced[ssid]
		return t != 0 && now().Sub(time.Unix(t, 0)) < hotelBounceEvery
	}); ok && (o.clockJustFixed || since >= hotelSavedWait) {
		if o.dryRun {
			stickLog(sh, hotelLogPath, fmt.Sprintf("%s DRY RUN would cycle Wi-Fi to retry saved hotel network %q (%d dBm)", stamp(), savedHotel.SSID, savedHotel.RSSI))
			st.HotelWifiBounced[savedHotel.SSID] = now().Unix()
		} else {
			st.HotelWifiBounced[savedHotel.SSID] = now().Unix()
			_, rcOff, errOff := sh("cmd wifi set-wifi-enabled disabled")
			hotelSleep(2 * time.Second)
			_, rcOn, errOn := sh("cmd wifi set-wifi-enabled enabled")
			if errOff == nil && rcOff == 0 && errOn == nil && rcOn == 0 {
				stickLog(sh, hotelLogPath, fmt.Sprintf("%s cycled Wi-Fi to retry saved hotel network %q (%d dBm)", stamp(), savedHotel.SSID, savedHotel.RSSI))
				for i := 0; i < int(hotelJoinWait/(3*time.Second)); i++ {
					hotelSleep(3 * time.Second)
					ws, err = status()
					if err == nil && ws.Connected {
						stickLog(sh, hotelLogPath, fmt.Sprintf("%s reconnected to saved hotel network %q", stamp(), ws.SSID))
						st.DisconnectedSince = 0
						hotelSleep(3 * time.Second) // DHCP
						return true
					}
				}
			} else {
				logf("hotel: Wi-Fi cycle for %q failed: off=(%d,%v) on=(%d,%v)", savedHotel.SSID, rcOff, errOff, rcOn, errOn)
			}
		}
	}

	suggested := map[string]bool{}
	for _, s := range st.HotelSuggested {
		suggested[s] = true
	}
	ap, ok := pickHotel(aps, func(ssid string) bool {
		t := st.HotelTried[ssid]
		if t != 0 && now().Sub(time.Unix(t, 0)) < hotelRetryEvery {
			return true
		}
		// Allow re-suggesting a previously suggested hotel network once the retry
		// cooldown has passed (e.g. if Android dropped or disabled it earlier).
		return suggested[ssid] && t == 0
	})
	if !ok {
		var seen []string
		for _, a := range aps {
			if hotelMatch(a.SSID) {
				seen = append(seen, fmt.Sprintf("%s(%s)", a.SSID, map[bool]string{true: "open", false: "secured"}[isOpenNetwork(a.Flags)]))
			}
		}
		logf("hotel: no new open hotel network to join (%d networks in range; hotel ones: %s)", len(aps), strings.Join(seen, ", "))
		return followup
	}
	if !ssidOKRe.MatchString(ap.SSID) {
		logf("hotel: skipping odd SSID %q", ap.SSID)
		return followup
	}

	cmd := "cmd wifi add-suggestion " + shQuote(ap.SSID) + " open"
	if o.dryRun {
		stickLog(sh, hotelLogPath, fmt.Sprintf("%s DRY RUN would join %q (%d dBm, %s) via: %s", stamp(), ap.SSID, ap.RSSI, ap.BSSID, cmd))
		st.HotelTried[ap.SSID] = now().Unix()
		return followup
	}
	st.HotelTried[ap.SSID] = now().Unix()
	if suggested[ap.SSID] {
		_, _, _ = sh("cmd wifi remove-suggestion " + shQuote(ap.SSID) + " -l")
	}
	out, rc, err := sh(cmd)
	if err != nil || rc != 0 {
		stickLog(sh, hotelLogPath, fmt.Sprintf("%s join %q FAILED: rc=%d err=%v %s", stamp(), ap.SSID, rc, err, strings.TrimSpace(out)))
		return followup
	}
	if !suggested[ap.SSID] {
		st.HotelSuggested = append(st.HotelSuggested, ap.SSID)
	}
	stickLog(sh, hotelLogPath, fmt.Sprintf("%s joining open hotel network %q (%d dBm)", stamp(), ap.SSID, ap.RSSI))

	for i := 0; i < int(hotelJoinWait/(3*time.Second)); i++ {
		hotelSleep(3 * time.Second)
		ws, err = status()
		if err == nil && ws.Connected {
			stickLog(sh, hotelLogPath, fmt.Sprintf("%s connected to %q; checking for a sign-in page", stamp(), ws.SSID))
			st.DisconnectedSince = 0
			hotelSleep(3 * time.Second) // DHCP
			return true
		}
	}
	stickLog(sh, hotelLogPath, fmt.Sprintf("%s %q not joined yet after %s; Android keeps trying", stamp(), ap.SSID, hotelJoinWait))
	return true
}

// hotelCleanup drops our hotel suggestions once the stick is on some other
// network, so they never compete with a network he picked. "-l" keeps any
// live connection up.
func hotelCleanup(sh shellFn, st *jobState, current string, dryRun bool, stamp string) {
	if len(st.HotelSuggested) == 0 {
		return
	}
	var keep []string
	for _, s := range st.HotelSuggested {
		if s == current {
			keep = append(keep, s)
			continue
		}
		if dryRun {
			logf("hotel: DRY RUN would remove suggestion %q", s)
			keep = append(keep, s)
			continue
		}
		_, rc, err := sh("cmd wifi remove-suggestion " + shQuote(s) + " -l")
		stickLog(sh, hotelLogPath, fmt.Sprintf("%s on %q now; removed hotel suggestion %q rc=%d err=%v", stamp, current, s, rc, err))
	}
	st.HotelSuggested = keep
}

// stickTime shows t in the stick's own time zone (Go sees UTC on Android).
func stickTime(t time.Time) time.Time {
	if tz := currentTimezone(); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return t.In(loc)
		}
	}
	return t
}
