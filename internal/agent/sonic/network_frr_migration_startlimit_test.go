// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const frrMigrationStartLimitArgs = "systemctl show bgp.service -p Result -p StartLimitBurst -p StartLimitIntervalUSec -p StateChangeTimestampMonotonic"

// frrMigrationStartLimitText is the report while the limit's interval runs.
var frrMigrationStartLimitText = regexp.MustCompile("BGPServiceStartLimitHit: systemd refused to start bgp.service because of its start limit \\(3 starts in 20min\\), so bgp.service is not running; the agent does not start it or reset the limit itself: after [0-9T:-]+Z, run `systemctl start bgp` on the switch, or at once `systemctl reset-failed bgp` and then `systemctl start bgp`")

// A restart of bgp.service that systemd refuses for its start limit (SONiC:
// 3 starts in 20 minutes) is reported as such, with the limit, the latest
// time another start is allowed and what to do, not as a failed or timed-out
// restart (kubermatic-labs/sonic-operator#188).
func TestFRRMigrationRestartReportsTheStartLimit(t *testing.T) {
	const wait, now, unknown = "; the agent does not start it or reset the limit itself: after ", "itself: systemd allows a start now, run `systemctl start bgp` on the switch", "itself: once the limit's interval has passed, run `systemctl start bgp` on the switch, or at once `systemctl reset-failed bgp` and then `systemctl start bgp`"
	mono, ok := frrMigrationMonotonicUSec()
	if !ok {
		t.Fatal("no monotonic clock")
	}
	recent := strconv.FormatInt(mono, 10)
	for _, tc := range []struct {
		name, result, interval, refused string
		want                            string
	}{
		{"start-limit", "start-limit-hit", "20min", recent, wait},
		{"passed", "start-limit-hit", "1s", "1", now},
		{"unknown-interval", "start-limit-hit", "infinity", recent, unknown},
		{"no-timestamp", "start-limit-hit", "20min", "", unknown},
		{"zero-timestamp", "start-limit-hit", "20min", "0", unknown},
		{"negative-timestamp", "start-limit-hit", "20min", "-5", unknown},
		{"garbled-timestamp", "start-limit-hit", "20min", "secret-sensitive-output", unknown},
		{"future-timestamp", "start-limit-hit", "20min", strconv.FormatInt(mono+int64(time.Hour/time.Microsecond), 10), unknown},
		{"other-failure", "exit-code", "20min", recent, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
				switch strings.Join(cmd.Args, " ") {
				case "systemctl restart bgp.service":
					return nil, errors.New("job result failed secret-sensitive-output")
				case frrMigrationStartLimitArgs:
					out := "Result=" + tc.result + "\nStartLimitBurst=3\nStartLimitIntervalUSec=" + tc.interval + "\n"
					if tc.refused != "" {
						out += "StateChangeTimestampMonotonic=" + tc.refused + "\n"
					}
					return []byte(out), nil
				}
				t.Errorf("unexpected command %q", cmd.Args)
				return nil, errors.New("unexpected")
			}))
			_, err := runFRRMigration(ctx, frrMigrationRestart)
			if strings.Contains(err.Error(), "secret-sensitive-output") {
				t.Fatal("raw diagnostic leaked")
			}
			if tc.want == "" {
				if got := frrMigrationReason(err); got != "RestartFailedOrTimedOut" {
					t.Fatalf("reason %q: %v", got, err)
				}
				return
			}
			var limit *frrMigrationStartLimitError
			if !errors.As(err, &limit) || frrMigrationReason(err) != "BGPServiceStartLimitHit" {
				t.Fatalf("not a start limit error: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "bgp.service is not running") {
				t.Errorf("message %q, want %q", err, tc.want)
			}
			if tc.want != wait {
				if !limit.allowedBy.IsZero() {
					t.Errorf("reported a time: %v", err)
				}
				return
			}
			// Never too early, and at most the rounding to the minute late.
			if left := time.Until(limit.allowedBy); left < 19*time.Minute || left > 21*time.Minute {
				t.Errorf("allowed by %v, in %v", limit.allowedBy, left)
			}
			if !frrMigrationStartLimitText.MatchString(err.Error()) || !strings.Contains(err.Error(), limit.allowedBy.UTC().Format(time.RFC3339)) {
				t.Errorf("message %q", err)
			}
		})
	}
}

// A completed migration reports a bgp.service stopped by its start limit too.
func TestFRRMigrationModeReadyReportsTheStartLimit(t *testing.T) {
	f := newFRRMigrationFixture()
	f.refused = "1"
	if _, err := frrMigrationModeReady(f.ctx(t)); frrMigrationReason(err) != "BGPServiceStartLimitHit" {
		t.Fatalf("%v", err)
	}
}

// A preflight that finds bgp.service stopped by its start limit says so
// instead of ServiceNotReady.
func TestFRRMigrationPreflightReportsTheStartLimit(t *testing.T) {
	f := newFRRMigrationFixture()
	f.refused = "1"
	_, err := inspectFRRMigration(f.ctx(t), frrMigrationTestDB())
	if got := frrMigrationReason(err); got != "BGPServiceStartLimitHit" {
		t.Fatalf("reason %q: %v", got, err)
	}
	f.refused = ""
	// Without the start limit the reason stays ServiceNotReady.
	ctx := context.WithValue(t.Context(), routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		switch args := strings.Join(cmd.Args, " "); {
		case args == frrMigrationStartLimitArgs:
			return []byte("Result=exit-code\nStartLimitBurst=3\nStartLimitIntervalUSec=20min\n"), nil
		case strings.HasPrefix(args, "systemctl show bgp.service"):
			return []byte("ActiveState=failed\nSubState=failed\nResult=exit-code\nInvocationID=\n"), nil
		}
		return f.run(cmd)
	}))
	if _, err := inspectFRRMigration(ctx, frrMigrationTestDB()); frrMigrationReason(err) != "ServiceNotReady" {
		t.Fatalf("reason %q", frrMigrationReason(err))
	}
}

func TestFRRMigrationTimespan(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"20min": 20 * time.Minute, "1h 30min": 90 * time.Minute, "1.500000s": 1500 * time.Millisecond, "10s": 10 * time.Second,
		"infinity": 0, "0": 0, "": 0, "20 min": 0, "5x": 0, "-1s": 0,
	} {
		got, ok := frrMigrationTimespan(in)
		if got != want || ok != (want > 0) {
			t.Errorf("%q: %v %v, want %v", in, got, ok, want)
		}
	}
}
