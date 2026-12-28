// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// StartLimit is what systemd says of the start limit that refused the last
// start of a unit. Every value is a validated number, time or systemd time
// span, never command output as such.
//
// systemd does not say how many starts a unit has left: the limit shows only
// once it has refused a start (Result=start-limit-hit), and until the unit is
// started or its failure is reset.
type StartLimit struct {
	Burst    int
	Interval string
	// AllowedBy is the latest time another start is allowed: the refusal
	// plus the interval, which began before the refusal. Zero when unknown
	// or passed.
	AllowedBy time.Time
	// AllowedNow: that time has passed.
	AllowedNow bool
}

// StartLimitArgs is the read-only command whose output ParseStartLimit reads.
func StartLimitArgs(unit string) []string {
	return []string{"systemctl", "show", unit, "-p", "Result", "-p", "StartLimitBurst", "-p", "StartLimitIntervalUSec", "-p", "StateChangeTimestampMonotonic"}
}

// ParseStartLimit returns the start limit that refused the unit's last
// start, or nil when it was not refused or data is not the output of
// StartLimitArgs.
func ParseStartLimit(data []byte) *StartLimit {
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil
		}
		fields[key] = value
	}
	if fields["Result"] != "start-limit-hit" {
		return nil
	}
	l := &StartLimit{}
	if burst, err := strconv.Atoi(fields["StartLimitBurst"]); err == nil && burst > 0 && burst < 1000 {
		l.Burst = burst
	}
	if d, ok := parseTimespan(fields["StartLimitIntervalUSec"]); ok {
		l.Interval = fields["StartLimitIntervalUSec"]
		l.setAllowed(d, fields["StateChangeTimestampMonotonic"])
	}
	return l
}

// String names the limit: "its start limit (3 starts in 20min)".
func (l *StartLimit) String() string {
	if l.Burst > 0 && l.Interval != "" {
		return fmt.Sprintf("its start limit (%d starts in %s)", l.Burst, l.Interval)
	}
	return "its start limit"
}

// ManualStep says when and how to start unit by hand.
func (l *StartLimit) ManualStep(unit string) string {
	start := fmt.Sprintf("run `systemctl start %s` on the switch", unit)
	reset := fmt.Sprintf(", or at once `systemctl reset-failed %s` and then `systemctl start %s`", unit, unit)
	switch {
	case l.AllowedNow:
		return "systemd allows a start now, " + start
	case !l.AllowedBy.IsZero():
		return "after " + l.AllowedBy.UTC().Format(time.RFC3339) + ", " + start + reset
	}
	return "once the limit's interval has passed, " + start + reset
}

var timespanPart = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(us|ms|s|min|h|d|w|month|y)$`)

// parseTimespan parses a systemd time span as systemctl show prints it
// ("20min", "1h 30min", "1.500000s"). "infinity" and anything else is not a
// span.
func parseTimespan(s string) (time.Duration, bool) {
	units := map[string]time.Duration{"us": time.Microsecond, "ms": time.Millisecond, "s": time.Second, "min": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour, "month": 2629800 * time.Second, "y": 31557600 * time.Second}
	parts := strings.Fields(s)
	if len(parts) == 0 || len(parts) > 9 {
		return 0, false
	}
	var total time.Duration
	for _, p := range parts {
		m := timespanPart.FindStringSubmatch(p)
		if m == nil || len(m[1]) > 9 || len(m[2]) > 9 {
			return 0, false
		}
		whole, _ := strconv.ParseInt(m[1], 10, 64)
		total += time.Duration(whole) * units[m[3]]
		if m[2] != "" {
			frac, _ := strconv.ParseFloat("0."+m[2], 64)
			total += time.Duration(frac * float64(units[m[3]]))
		}
	}
	return total, total > 0
}

// setAllowed derives when a start is allowed from the refusal: a refused
// start is the last state change of a unit whose Result is start-limit-hit.
// systemd reports it, and measures the limit's interval, in microseconds of
// CLOCK_MONOTONIC, which the switchlet shares; neither the time zone nor a
// changed wall clock matters. An implausible value sets nothing.
func (l *StartLimit) setAllowed(interval time.Duration, refusedUSec string) {
	refused, err := strconv.ParseInt(refusedUSec, 10, 64)
	now, ok := MonotonicUSec()
	if err != nil || !ok || refused <= 0 || refused > now {
		return
	}
	left := interval - time.Duration(now-refused)*time.Microsecond
	if left <= 0 {
		l.AllowedNow = true
		return
	}
	// Rounded up to the minute, so that every retry reports the same time.
	l.AllowedBy = time.Now().Add(left).Truncate(time.Minute).Add(time.Minute)
}

// MonotonicUSec is CLOCK_MONOTONIC in microseconds, as systemd reports it.
func MonotonicUSec() (int64, bool) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return 0, false
	}
	return now.Nano() / 1000, true
}
