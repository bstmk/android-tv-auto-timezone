package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestHandleClockHealthyNoAction(t *testing.T) {
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	st := &jobState{}
	var cmds []string
	sh := func(cmd string) (string, int, error) {
		cmds = append(cmds, cmd)
		return "", 0, nil
	}
	res := handleClock(sh, st, clockOpts{
		now:              func() time.Time { return now },
		floorMs:          now.Add(-24 * time.Hour).UnixMilli(),
		elapsedMs:        120000,
		netTimeMs:        now.Add(15 * time.Second).UnixMilli(),
		netTimeElapsedMs: 120000,
		netTimeSource:    "ntp:time.android.com",
		validated:        "yes",
	})
	if !res.Checked || res.WasWrong || res.Fixed {
		t.Fatalf("expected healthy clock, got %+v", res)
	}
	if len(cmds) != 0 {
		t.Fatalf("expected no shell commands, ran %v", cmds)
	}
	if st.LastGoodTimeMs != now.UnixMilli() {
		t.Fatalf("expected LastGoodTimeMs updated, got %d", st.LastGoodTimeMs)
	}
}

func TestHandleClockWrongVsNetTimeFixesAndReconnects(t *testing.T) {
	origSleep := clockSleep
	clockSleep = func(time.Duration) {}
	defer func() { clockSleep = origSleep }()

	// Stick booted at June 15, real network time is Dec 18, Wi-Fi unvalidated ("no").
	wrongNow := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)
	realNow := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	st := &jobState{}
	var cmds []string
	sh := func(cmd string) (string, int, error) {
		cmds = append(cmds, cmd)
		switch {
		case cmd == "settings get global auto_time":
			return "1", 0, nil
		case cmd == "cmd time_detector get_time_state":
			return "TimeState{mUnixEpochTime=UnixEpochTime{mElapsedRealtimeMillis=45000, mUnixEpochTimeMillis=1781528400000}}", 0, nil
		case strings.HasPrefix(cmd, "cmd time_detector suggest_network_time"):
			return "Suggestion injected.", 0, nil
		case cmd == "cmd network_time_update_service force_refresh":
			return "true", 0, nil
		default:
			return "", 0, nil
		}
	}

	res := handleClock(sh, st, clockOpts{
		now:              func() time.Time { return wrongNow },
		floorMs:          realNow.Add(-2 * time.Hour).UnixMilli(),
		elapsedMs:        45000,
		netTimeMs:        realNow.UnixMilli(),
		netTimeElapsedMs: 44500,
		netTimeSource:    "http:connectivitycheck.gstatic.com",
		validated:        "no",
	})
	if !res.WasWrong || !res.Fixed || res.Method != "time_detector" {
		t.Fatalf("expected fixed via time_detector, got %+v", res)
	}
	if !res.Reconnected {
		t.Fatalf("expected Wi-Fi reconnect when validated=no")
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, fmt.Sprintf("--unix_epoch_time %d", realNow.UnixMilli())) {
		t.Fatalf("expected suggest_network_time with realNow, cmds:\n%s", joined)
	}
	if !strings.Contains(joined, "cmd wifi set-wifi-enabled disabled") || !strings.Contains(joined, "cmd wifi set-wifi-enabled enabled") {
		t.Fatalf("expected Wi-Fi cycle commands, cmds:\n%s", joined)
	}
	if st.LastGoodTimeMs != realNow.UnixMilli() {
		t.Fatalf("expected LastGoodTimeMs=%d, got %d", realNow.UnixMilli(), st.LastGoodTimeMs)
	}
}

func TestHandleClockOfflineFallbackToFloor(t *testing.T) {
	origSleep := clockSleep
	clockSleep = func(time.Duration) {}
	defer func() { clockSleep = origSleep }()

	wrongNow := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)
	savedFloor := time.Date(2026, 12, 17, 23, 0, 0, 0, time.UTC)
	st := &jobState{LastGoodTimeMs: savedFloor.UnixMilli()}
	var cmds []string
	sh := func(cmd string) (string, int, error) {
		cmds = append(cmds, cmd)
		if cmd == "settings get global auto_time" {
			return "1", 0, nil
		}
		if cmd == "cmd time_detector get_time_state" {
			return "TimeState{mUnixEpochTime=UnixEpochTime{mElapsedRealtimeMillis=12345, mUnixEpochTimeMillis=1781528400000}}", 0, nil
		}
		return "", 0, nil
	}

	res := handleClock(sh, st, clockOpts{
		now:       func() time.Time { return wrongNow },
		floorMs:   savedFloor.Add(-48 * time.Hour).UnixMilli(),
		elapsedMs: 12000,
		validated: "", // offline at boot
	})
	if !res.WasWrong || !res.Fixed || res.Method != "time_detector" {
		t.Fatalf("expected offline fallback fix via time_detector, got %+v", res)
	}
	if res.Reconnected {
		t.Fatalf("should not cycle Wi-Fi when offline")
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, fmt.Sprintf("--unix_epoch_time %d", savedFloor.UnixMilli())) {
		t.Fatalf("expected floor time injected, cmds:\n%s", joined)
	}
	if !strings.Contains(joined, "--elapsed_realtime 12345") {
		t.Fatalf("expected elapsed realtime from get_time_state, cmds:\n%s", joined)
	}
}

func TestHandleClockFallbackToAutoTimeToggle(t *testing.T) {
	origSleep := clockSleep
	clockSleep = func(time.Duration) {}
	defer func() { clockSleep = origSleep }()

	wrongNow := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)
	realNow := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	st := &jobState{}
	var cmds []string
	sh := func(cmd string) (string, int, error) {
		cmds = append(cmds, cmd)
		if strings.HasPrefix(cmd, "cmd time_detector") || strings.HasPrefix(cmd, "cmd network_time_update_service") {
			return "denied", 1, nil
		}
		return "", 0, nil
	}

	res := handleClock(sh, st, clockOpts{
		now:           func() time.Time { return wrongNow },
		floorMs:       realNow.Add(-time.Hour).UnixMilli(),
		elapsedMs:     5000,
		netTimeMs:     realNow.UnixMilli(),
		netTimeSource: "ntp:time.google.com",
		validated:     "yes",
	})
	if !res.Fixed || res.Method != "auto_time_toggle" {
		t.Fatalf("expected auto_time_toggle fallback, got %+v", res)
	}
	if res.Reconnected {
		t.Fatalf("should not reconnect when validated=yes")
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "settings put global auto_time 0") || !strings.Contains(joined, "settings put global auto_time 1") {
		t.Fatalf("expected auto_time 0->1 toggle, cmds:\n%s", joined)
	}
}
