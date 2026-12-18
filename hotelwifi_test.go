package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const scanSample = `    BSSID              Frequency      RSSI           Age(sec)     SSID                                 Flags
  e6:55:b8:82:7b:5b       5240        -76            >1000.0    Hilton Honors                     [ESS]
  e6:55:b8:82:7b:9e       5200        -57            >1000.0    Hilton Honors                     [ESS]
  f2:55:a8:81:e5:94       2437        -76            >1000.0                                      [WPA2-PSK-CCMP][RSN-PSK-CCMP][ESS]
  ea:55:b8:82:7b:5b       5240        -76            >1000.0    HSR_MSPMP                         [WPA2-EAP/SHA256-CCMP][RSN-EAP/SHA256-CCMP][ESS][MFPR][MFPC]
  aa:55:b8:82:7b:01       5240        -40              3.2      Marriott Secure                   [WPA2-PSK-CCMP][ESS]
  aa:55:b8:82:7b:02       2412        -66              3.2      Courtyard_GUEST                   [ESS]
  aa:55:b8:82:7b:03       2412        -30              3.2      Starbucks WiFi                    [ESS]
`

const statusDisconnected = "Wifi is enabled\nWifi scanning is always available\n==== Primary ClientModeManager instance ====\nWifi is not connected\nWifiInfo: SSID: <unknown ssid>, Supplicant state: DISCONNECTED\n"
const statusConnected = "Wifi is enabled\nWifi is connected to \"Bstmk\"\nWifiInfo: SSID: \"Bstmk\", Supplicant state: COMPLETED\n"

func TestParseScanAndPick(t *testing.T) {
	aps := parseScanResults(scanSample)
	if len(aps) != 7 {
		t.Fatalf("got %d aps: %+v", len(aps), aps)
	}
	if aps[0].SSID != "Hilton Honors" || aps[0].RSSI != -76 || aps[2].SSID != "" || aps[3].SSID != "HSR_MSPMP" {
		t.Fatalf("parse: %+v", aps[:4])
	}
	ap, ok := pickHotel(aps, func(string) bool { return false })
	if !ok || ap.SSID != "Hilton Honors" || ap.RSSI != -57 {
		t.Fatalf("pick strongest open hotel: %+v", ap)
	}
	// secured Marriott (-40) is never picked; next best open hotel is Courtyard
	ap, ok = pickHotel(aps, func(s string) bool { return s == "Hilton Honors" })
	if !ok || ap.SSID != "Courtyard_GUEST" {
		t.Fatalf("skip: %+v", ap)
	}
	if _, ok = pickHotel(aps, func(s string) bool { return s != "Starbucks WiFi" }); ok {
		t.Fatal("non-hotel network picked")
	}
	for _, s := range []string{"MARRIOTT_guest", "@Hyatt_WiFi", "IHGWiFi.com", "Hampton Inn Guest", "Home2 Suites", "Tru by Hilton Lobby", "Sonesta_Guest", "SONESTA ES Suites"} {
		if !hotelMatch(s) {
			t.Errorf("should match %q", s)
		}
	}
	if isOpenNetwork("[RSN-OWE-CCMP][ESS]") || !isOpenNetwork("[ESS]") || !isOpenNetwork("") {
		t.Error("isOpenNetwork")
	}
}

func TestParseStatusAndSaved(t *testing.T) {
	if s := parseWifiStatus(statusDisconnected); !s.Enabled || s.Connected || s.Busy {
		t.Fatalf("%+v", s)
	}
	if s := parseWifiStatus(statusConnected); !s.Connected || s.SSID != "Bstmk" {
		t.Fatalf("%+v", s)
	}
	if s := parseWifiStatus("Wifi is enabled\nWifi is not connected\nSupplicant state: FOUR_WAY_HANDSHAKE"); !s.Busy {
		t.Fatalf("busy %+v", s)
	}
	if s := parseWifiStatus("Wifi is disabled\n"); s.Enabled {
		t.Fatal("disabled")
	}
	m := parseSavedSSIDs("Network Id      SSID                         Security type\n5            Hilton Honors                    open\n3            Daniel and Geno’s                wpa2-psk\n")
	if !m["Hilton Honors"] || !m["Daniel and Geno’s"] || len(m) != 2 {
		t.Fatalf("%v", m)
	}
}

type wifiSim struct {
	status   string
	scan     string
	saved    string
	added    []string
	removed  []string
	connects bool
}

func (w *wifiSim) shell() *fakeShell {
	return &fakeShell{resp: func(c string) (string, int) {
		switch {
		case c == "cmd wifi status":
			return w.status, 0
		case c == "cmd wifi list-scan-results":
			return w.scan, 0
		case c == "cmd wifi list-networks":
			return w.saved, 0
		case strings.HasPrefix(c, "cmd wifi add-suggestion "):
			w.added = append(w.added, c)
			if w.connects {
				w.status = "Wifi is enabled\nWifi is connected to \"Hilton Honors\"\n"
			}
			return "", 0
		case strings.HasPrefix(c, "cmd wifi remove-suggestion "):
			w.removed = append(w.removed, c)
			return "", 0
		}
		return "", 0
	}}
}

func TestHandleHotel(t *testing.T) {
	hotelSleep = func(time.Duration) {}
	defer func() { hotelSleep = time.Sleep }()
	clk := time.Date(2026, 11, 18, 23, 0, 0, 0, time.UTC)
	now := func() time.Time { return clk }

	// connected to his own network: nothing happens
	w := &wifiSim{status: statusConnected, scan: scanSample}
	st := &jobState{}
	if handleHotel(w.shell().run, st, hotelOpts{now: now}) || len(w.added) != 0 {
		t.Fatal("must not act while connected")
	}

	// Ethernet or another real network is up: nothing
	w = &wifiSim{status: statusDisconnected, scan: scanSample}
	if handleHotel(w.shell().run, &jobState{}, hotelOpts{now: now, validated: "yes"}) || len(w.added) != 0 {
		t.Fatal("must not act with another network up")
	}

	// disconnected, hotel in range: join the strongest open one
	w = &wifiSim{status: statusDisconnected, scan: scanSample, connects: true}
	st = &jobState{}
	if !handleHotel(w.shell().run, st, hotelOpts{now: now}) {
		t.Fatal("want follow-up after join")
	}
	if len(w.added) != 1 || w.added[0] != "cmd wifi add-suggestion 'Hilton Honors' open" {
		t.Fatalf("added %v", w.added)
	}
	if len(st.HotelSuggested) != 1 || st.DisconnectedSince != 0 {
		t.Fatalf("state %+v", st)
	}

	// later on his home network: our suggestion is removed (lingering, no disconnect)
	w.status = statusConnected
	handleHotel(w.shell().run, st, hotelOpts{now: now})
	if len(w.removed) != 1 || w.removed[0] != "cmd wifi remove-suggestion 'Hilton Honors' -l" || len(st.HotelSuggested) != 0 {
		t.Fatalf("cleanup %v %+v", w.removed, st)
	}

	// retry limit: same SSID not tried again within 10 min, the next one is
	w = &wifiSim{status: statusDisconnected, scan: scanSample}
	st = &jobState{HotelTried: map[string]int64{"Hilton Honors": clk.Add(-5 * time.Minute).Unix()}}
	handleHotel(w.shell().run, st, hotelOpts{now: now})
	if len(w.added) != 1 || !strings.Contains(w.added[0], "Courtyard_GUEST") {
		t.Fatalf("retry limit: %v", w.added)
	}
	st.HotelTried["Hilton Honors"] = clk.Add(-11 * time.Minute).Unix()
	w.status = statusDisconnected
	handleHotel(w.shell().run, st, hotelOpts{now: now})
	if len(w.added) != 2 || !strings.Contains(w.added[1], "Hilton Honors") {
		t.Fatalf("retry after 10 min: %v", w.added)
	}

	// a saved network is in range: let Android join it for the first 3 min
	w = &wifiSim{status: statusDisconnected, scan: scanSample, saved: "0  Hilton Honors  open\n"}
	st = &jobState{}
	handleHotel(w.shell().run, st, hotelOpts{now: now})
	if len(w.added) != 0 {
		t.Fatalf("saved in range: %v", w.added)
	}
	clk = clk.Add(4 * time.Minute)
	handleHotel(w.shell().run, st, hotelOpts{now: now})
	if len(w.added) != 1 {
		t.Fatalf("after saved wait: %v", w.added)
	}

	// dry run never joins
	w = &wifiSim{status: statusDisconnected, scan: scanSample}
	handleHotel(w.shell().run, &jobState{}, hotelOpts{now: now, dryRun: true})
	if len(w.added) != 0 {
		t.Fatal("dry run joined")
	}

	// Wi-Fi off: nothing
	w = &wifiSim{status: "Wifi is disabled\n", scan: scanSample}
	if handleHotel(w.shell().run, &jobState{}, hotelOpts{now: now}) || len(w.added) != 0 {
		t.Fatal("wifi off")
	}
}

func TestJobReturnsHotelWait(t *testing.T) {
	hotelSleep = func(time.Duration) {}
	defer func() { hotelSleep = time.Sleep }()
	w := &wifiSim{status: statusDisconnected, scan: "", saved: ""}
	state := filepath.Join(t.TempDir(), "s.json")
	code := runJob(jobOpts{statePath: state, probes: []string{"http://127.0.0.1:1/generate_204"}, sh: w.shell().run,
		clock: func() (string, int) { return "2026-11-18", 12 }, skipTidy: true, skipDNS: true})
	if code != exitHotelWait {
		t.Fatalf("code %d", code)
	}
}

func TestHandleHotelRetriesSavedDisabledNetworkAfterClockFix(t *testing.T) {
	origSleep := hotelSleep
	hotelSleep = func(time.Duration) {}
	defer func() { hotelSleep = origSleep }()

	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	st := &jobState{
		HotelTried:     map[string]int64{"Westin_Guest": now.Add(-2 * time.Minute).Unix()},
		HotelSuggested: []string{"Westin_Guest"},
	}
	var cmds []string
	reconnected := false
	sh := func(cmd string) (string, int, error) {
		cmds = append(cmds, cmd)
		switch cmd {
		case "cmd wifi status":
			if reconnected {
				return "Wifi is enabled\nWifi is connected to \"Westin_Guest\"\n", 0, nil
			}
			return "Wifi is enabled\nSupplicant state: DISCONNECTED\n", 0, nil
		case "cmd wifi list-scan-results":
			return "BSSID Frequency RSSI Age(sec) SSID Flags\n18:4b:0d:8a:ac:6d 5300 -49 1 Westin_Guest [ESS]\n", 0, nil
		case "cmd wifi list-networks":
			return "Network Id SSID Security type\n21 Westin_Guest open\n", 0, nil
		case "cmd wifi set-wifi-enabled enabled":
			reconnected = true
			return "", 0, nil
		default:
			return "", 0, nil
		}
	}

	wait := handleHotel(sh, st, hotelOpts{
		now:            func() time.Time { return now },
		clockJustFixed: true,
	})
	if !wait {
		t.Fatalf("expected followup=true after reconnecting to Westin_Guest")
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "cmd wifi set-wifi-enabled disabled") || !strings.Contains(joined, "cmd wifi set-wifi-enabled enabled") {
		t.Fatalf("expected Wi-Fi cycle to retry disabled saved hotel network, cmds:\n%s", joined)
	}
	if strings.Contains(joined, "forget-network") {
		t.Fatalf("must NEVER call forget-network on saved networks, cmds:\n%s", joined)
	}
}
