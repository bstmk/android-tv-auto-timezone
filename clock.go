package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	clockLogPath           = "/data/local/tmp/tzauto-clock.log"
	clockSkewThreshold     = 2 * time.Minute
	clockReconnectCooldown = 5 * time.Minute
	clockMaxSaneUnixMs     = int64(4102444800000) // 2100-01-01T00:00:00Z
)

var clockSleep = time.Sleep

var elapsedRe = regexp.MustCompile("mElapsedRealtimeMillis=([0-9]+)")

type clockOpts struct {
	now              func() time.Time
	floorMs          int64  // max(buildTime, lastGoodTimeMs) from Java
	elapsedMs        int64  // SystemClock.elapsedRealtime() from Java
	netTimeMs        int64  // NTP or plain HTTP Date header fetched over Wi-Fi (even unvalidated)
	netTimeElapsedMs int64  // elapsedRealtime when netTimeMs was read
	netTimeSource    string // e.g. "ntp:time.android.com" or "http:connectivitycheck.gstatic.com"
	validated        string // "yes" | "no" | ""
	skipClock        bool
}

type clockResult struct {
	Checked     bool
	WasWrong    bool
	Fixed       bool
	Reconnected bool
	Method      string
	Note        string
}

func parseElapsedMillis(out string) (int64, bool) {
	m := elapsedRe.FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// handleClock checks whether the stick's clock is badly wrong (off from a
// network-bound NTP/HTTP time reading, or behind the build/saved floor time
// when offline). If so, it forces a clock sync via Android's time_detector,
// network_time_update_service, and/or auto_time toggle, and triggers a Wi-Fi
// reconnect when the network is stuck unvalidated.
func handleClock(sh shellFn, st *jobState, o clockOpts) clockResult {
	if o.skipClock {
		return clockResult{}
	}
	nowFn := time.Now
	if o.now != nil {
		nowFn = o.now
	}
	now := nowFn()
	nowMs := now.UnixMilli()

	floor := o.floorMs
	if st.LastGoodTimeMs > floor {
		floor = st.LastGoodTimeMs
	}

	var targetMs int64
	var targetElapsed int64
	var uncertaintyMs int64 = 2000
	var reason string

	// 1) Prefer real network-bound time (NTP or HTTP Date header) if sane.
	if o.netTimeMs > 0 && o.netTimeMs < clockMaxSaneUnixMs && (floor == 0 || o.netTimeMs >= floor-24*time.Hour.Milliseconds()) {
		diffMs := nowMs - o.netTimeMs
		if absInt64(diffMs) <= clockSkewThreshold.Milliseconds() {
			if nowMs > st.LastGoodTimeMs {
				st.LastGoodTimeMs = nowMs
			}
			logf("clock: ok (drift %s vs %s)", (time.Duration(diffMs) * time.Millisecond).Round(time.Second), o.netTimeSource)
			return clockResult{Checked: true, WasWrong: false, Note: "ok"}
		}
		targetMs = o.netTimeMs
		targetElapsed = o.netTimeElapsedMs
		if targetElapsed <= 0 {
			targetElapsed = o.elapsedMs
		}
		uncertaintyMs = 2000
		reason = fmt.Sprintf("off by %s vs %s (sys=%s net=%s)",
			(time.Duration(absInt64(diffMs)) * time.Millisecond).Round(time.Second),
			o.netTimeSource,
			time.UnixMilli(nowMs).UTC().Format(time.RFC3339),
			time.UnixMilli(targetMs).UTC().Format(time.RFC3339))
	} else if floor > 0 && nowMs < floor {
		// 2) Offline fallback: clock is behind the last saved good time or build time.
		targetMs = floor
		targetElapsed = o.elapsedMs
		uncertaintyMs = 60000
		reason = fmt.Sprintf("behind floor by %s (sys=%s floor=%s, offline fallback)",
			(time.Duration(floor-nowMs) * time.Millisecond).Round(time.Second),
			time.UnixMilli(nowMs).UTC().Format(time.RFC3339),
			time.UnixMilli(targetMs).UTC().Format(time.RFC3339))
	} else {
		if floor > 0 && nowMs >= floor && nowMs > st.LastGoodTimeMs {
			st.LastGoodTimeMs = nowMs
		}
		logf("clock: ok (above floor)")
		return clockResult{Checked: true, WasWrong: false, Note: "ok"}
	}

	res := clockResult{Checked: true, WasWrong: true, Note: reason}
	logf("clock: WRONG - %s", reason)

	if sh == nil {
		logf("clock: no shell available to set time")
		return res
	}

	// Ensure automatic time detection is enabled so network suggestions apply.
	if out, rc, err := sh("settings get global auto_time"); err == nil && rc == 0 {
		if strings.TrimSpace(out) != "1" {
			_, _, _ = sh("settings put global auto_time 1")
		}
	}

	// Query Android's exact elapsed realtime for the time_detector suggestion.
	if out, rc, err := sh("cmd time_detector get_time_state"); err == nil && rc == 0 {
		if er, ok := parseElapsedMillis(out); ok {
			if targetElapsed <= 0 || o.netTimeMs == 0 {
				targetElapsed = er
			}
		}
	}

	// Step 1: Inject time directly into Android's TimeDetectorService.
	if targetElapsed > 0 {
		cmd := fmt.Sprintf("cmd time_detector suggest_network_time --elapsed_realtime %d --unix_epoch_time %d --uncertainty_millis %d",
			targetElapsed, targetMs, uncertaintyMs)
		out, rc, err := sh(cmd)
		if err == nil && rc == 0 {
			res.Fixed = true
			res.Method = "time_detector"
			stickLog(sh, clockLogPath, fmt.Sprintf("%s clock fixed via time_detector: %s",
				time.UnixMilli(targetMs).UTC().Format("2006-01-02 15:04:05Z"), reason))
		} else {
			logf("clock: time_detector suggest_network_time failed: rc=%d err=%v %s", rc, err, strings.TrimSpace(out))
		}
	}

	// Step 2: Ask Android's NetworkTimeUpdateService to force an NTP refresh if we have a network.
	if o.validated != "" || o.netTimeMs > 0 {
		out, rc, err := sh("cmd network_time_update_service force_refresh")
		if err == nil && rc == 0 && strings.Contains(strings.ToLower(out), "true") {
			if !res.Fixed {
				res.Fixed = true
				res.Method = "network_time_refresh"
				stickLog(sh, clockLogPath, fmt.Sprintf("%s clock fixed via network_time_update_service: %s",
					time.UnixMilli(targetMs).UTC().Format("2006-01-02 15:04:05Z"), reason))
			}
		}
	}

	// Step 3: Fallback toggle of auto_time off and back on.
	if !res.Fixed {
		_, rc0, err0 := sh("settings put global auto_time 0")
		clockSleep(1 * time.Second)
		_, rc1, err1 := sh("settings put global auto_time 1")
		if err0 == nil && rc0 == 0 && err1 == nil && rc1 == 0 {
			res.Fixed = true
			res.Method = "auto_time_toggle"
			stickLog(sh, clockLogPath, fmt.Sprintf("%s toggled auto_time 0->1: %s",
				time.UnixMilli(targetMs).UTC().Format("2006-01-02 15:04:05Z"), reason))
		} else {
			logf("clock: auto_time toggle failed: rc0=%d err0=%v rc1=%d err1=%v", rc0, err0, rc1, err1)
		}
	}

	if res.Fixed {
		if targetMs > st.LastGoodTimeMs {
			st.LastGoodTimeMs = targetMs
		}
		targetSec := targetMs / 1000
		st.LastClockFix = targetSec

		// If Wi-Fi is currently stuck unvalidated ("No Internet"), bounce Wi-Fi
		// (rate-limited) so Android re-runs its TLS/internet validation cleanly.
		if o.validated == "no" {
			if st.LastClockReconnect == 0 || targetSec-st.LastClockReconnect >= int64(clockReconnectCooldown.Seconds()) {
				_, rcOff, errOff := sh("cmd wifi set-wifi-enabled disabled")
				clockSleep(2 * time.Second)
				_, rcOn, errOn := sh("cmd wifi set-wifi-enabled enabled")
				if errOff == nil && rcOff == 0 && errOn == nil && rcOn == 0 {
					st.LastClockReconnect = targetSec
					res.Reconnected = true
					stickLog(sh, clockLogPath, fmt.Sprintf("%s cycled Wi-Fi after clock fix so Android re-validates internet",
						time.UnixMilli(targetMs).UTC().Format("2006-01-02 15:04:05Z")))
				} else {
					logf("clock: Wi-Fi cycle failed: off=(%d,%v) on=(%d,%v)", rcOff, errOff, rcOn, errOn)
				}
			} else {
				logf("clock: skipping Wi-Fi cycle (cooldown active)")
			}
		}
	}

	return res
}
