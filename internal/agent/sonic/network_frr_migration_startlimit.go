// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// frrMigrationStartLimitHit is the reason when systemd refuses to start
// bgp.service because of its start limit (SONiC: 3 starts in 20 minutes). An
// FRR migration restarts bgp.service once in each direction. A start refused
// this way leaves bgp.service stopped until somebody starts it: systemd does
// not retry, and the agent neither repeats a dispatched restart nor resets
// the host's limit.
const frrMigrationStartLimitHit frrMigrationDiagnostic = "BGPServiceStartLimitHit"

// frrMigrationStartLimitError reports the start limit with what systemd
// says of it. Every value is a validated number, time or systemd time span,
// never command output as such.
type frrMigrationStartLimitError struct {
	burst    int
	interval string
	// allowedBy is the latest time another start is allowed: the refusal
	// plus the interval, which began before the refusal. Zero when unknown
	// or passed.
	allowedBy time.Time
	// allowedNow: that time has passed.
	allowedNow bool
}

func (e *frrMigrationStartLimitError) Error() string {
	limit := "its start limit"
	if e.burst > 0 && e.interval != "" {
		limit = fmt.Sprintf("its start limit (%d starts in %s)", e.burst, e.interval)
	}
	const reset = ", or at once `systemctl reset-failed bgp` and then `systemctl start bgp`"
	todo := "once the limit's interval has passed, run `systemctl start bgp` on the switch" + reset
	switch {
	case e.allowedNow:
		todo = "systemd allows a start now, run `systemctl start bgp` on the switch"
	case !e.allowedBy.IsZero():
		todo = "after " + e.allowedBy.UTC().Format(time.RFC3339) + ", run `systemctl start bgp` on the switch" + reset
	}
	return fmt.Sprintf("%s: systemd refused to start bgp.service because of %s, so bgp.service is not running; the agent does not start it or reset the limit itself: %s", frrMigrationStartLimitHit, limit, todo)
}

func (e *frrMigrationStartLimitError) Unwrap() error { return frrMigrationStartLimitHit }

var frrMigrationTimespanPart = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(us|ms|s|min|h|d|w|month|y)$`)

// frrMigrationTimespan parses a systemd time span as systemctl show prints
// it ("20min", "1h 30min", "1.500000s"). "infinity" and anything else is not
// a span.
func frrMigrationTimespan(s string) (time.Duration, bool) {
	units := map[string]time.Duration{"us": time.Microsecond, "ms": time.Millisecond, "s": time.Second, "min": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour, "month": 2629800 * time.Second, "y": 31557600 * time.Second}
	parts := strings.Fields(s)
	if len(parts) == 0 || len(parts) > 9 {
		return 0, false
	}
	var total time.Duration
	for _, p := range parts {
		m := frrMigrationTimespanPart.FindStringSubmatch(p)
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

// frrMigrationStartLimit returns a *frrMigrationStartLimitError when
// bgp.service's last start was refused by its start limit, else nil. A
// failed read is nil: the caller's own error stands.
func frrMigrationStartLimit(ctx context.Context) error {
	data, err := runFRRMigration(ctx, frrMigrationStartLimitProbe)
	if err != nil {
		return nil
	}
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
	e := &frrMigrationStartLimitError{}
	if burst, err := strconv.Atoi(fields["StartLimitBurst"]); err == nil && burst > 0 && burst < 1000 {
		e.burst = burst
	}
	if d, ok := frrMigrationTimespan(fields["StartLimitIntervalUSec"]); ok {
		e.interval = fields["StartLimitIntervalUSec"]
		e.setAllowed(d, fields["StateChangeTimestampMonotonic"])
	}
	return e
}

// setAllowed derives when a start is allowed from the refusal: a refused
// start is the last state change of a unit whose Result is start-limit-hit.
// systemd reports it, and measures the limit's interval, in microseconds of
// CLOCK_MONOTONIC, which the agent shares; neither the time zone nor a
// changed wall clock matters. An implausible value sets nothing.
func (e *frrMigrationStartLimitError) setAllowed(interval time.Duration, refusedUSec string) {
	refused, err := strconv.ParseInt(refusedUSec, 10, 64)
	now, ok := frrMigrationMonotonicUSec()
	if err != nil || !ok || refused <= 0 || refused > now {
		return
	}
	left := interval - time.Duration(now-refused)*time.Microsecond
	if left <= 0 {
		e.allowedNow = true
		return
	}
	// Rounded up to the minute, so that every retry reports the same time.
	e.allowedBy = time.Now().Add(left).Truncate(time.Minute).Add(time.Minute)
}

func frrMigrationMonotonicUSec() (int64, bool) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return 0, false
	}
	return now.Nano() / 1000, true
}

// frrMigrationServiceStart is the identity of bgp.service's current start.
// A service stopped by its start limit is reported as such, for as long as
// systemd says so, not as a service that is not running.
func frrMigrationServiceStart(ctx context.Context) (string, error) {
	service, err := runFRRMigration(ctx, frrMigrationService)
	if err != nil {
		return "", err
	}
	start, err := frrMigrationStart(service)
	if err != nil {
		if limit := frrMigrationStartLimit(ctx); limit != nil {
			return "", limit
		}
	}
	return start, err
}
