// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

const testCommunity = "secret-community"

// limitedUnit models systemd's start limit for one service: a restart stops
// an active service first and is then refused once no start is left; a start
// or stop of a failed service does not touch what runs without it.
type limitedUnit struct {
	service  string
	left     int
	failed   bool
	interval string
	refused  int64
	calls    []string
	stop     func()
}

func (u *limitedUnit) wrap(run func(context.Context, []string, []byte) ([]byte, error)) func(context.Context, []string, []byte) ([]byte, error) {
	return func(ctx context.Context, args []string, input []byte) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch joined {
		case strings.Join(nativeprog.StartLimitArgs(u.service), " "):
			result := "success"
			if u.failed {
				result = "start-limit-hit"
			}
			return fmt.Appendf(nil, "Result=%s\nStartLimitBurst=3\nStartLimitIntervalUSec=%s\nStateChangeTimestampMonotonic=%d\n", result, u.interval, u.refused), nil
		case "systemctl stop " + u.service:
			u.calls = append(u.calls, joined)
			if u.failed {
				return nil, nil
			}
		case "systemctl restart " + u.service, "systemctl start " + u.service:
			u.calls = append(u.calls, joined)
			if u.left == 0 {
				if !u.failed {
					u.stop()
				}
				u.failed = true
				u.refused, _ = nativeprog.MonotonicUSec()
				return nil, ErrNative
			}
			u.left--
			u.failed = false
		case "docker start " + strings.Repeat("a", 64):
			u.calls = append(u.calls, "docker start")
		}
		return run(ctx, args, input)
	}
}

func limitSNMP(s *systemTransaction, left int) *limitedUnit {
	u := &limitedUnit{service: snmpService, left: left, interval: "20min", stop: func() { s.f.running = false }}
	s.f.n.Run = u.wrap(s.f.n.Run)
	return u
}

func checkStartLimitText(t *testing.T, text, service string) {
	t.Helper()
	for _, want := range []string{"ServiceStartLimitHit", "systemd refused to start " + service + " because of its start limit (3 starts in 20min)", service + " is failed", "after 2", "run `systemctl start " + service + "`", "`systemctl reset-failed " + service + "`"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q does not contain %q", text, want)
		}
	}
	if strings.Contains(text, testCommunity) {
		t.Errorf("credential in %q", text)
	}
}

// A community change whose restart systemd refuses is rolled back with the
// cause and the manual step, and the rollback finishes. The next change is
// then refused before anything is written, until snmp.service is started.
func TestSNMPStartLimitIsReported(t *testing.T) {
	s := newSystemTransaction(t)
	ctx := t.Context()
	u := limitSNMP(s, 0)
	db, files := s.state()
	q := s.f.request(SNMP{Location: "public", Community: testCommunity})
	apply := func(number int64, connection string) (txn.Report, error) {
		return s.engine.Apply(WithSystemCandidate(ctx, q), s.plan(number, q), connection)
	}
	restored := func() {
		t.Helper()
		after, afterFiles := s.state()
		if !scopedEqual(db, after, HostTables...) || !bytes.Equal(files[snmpBootstrapPath], afterFiles[snmpBootstrapPath]) || !s.f.running || s.saves != 0 {
			t.Fatalf("not as before: running %v, %d saves", s.f.running, s.saves)
		}
		if _, err := os.Stat(filepath.Join(s.f.n.stateDir, snmpRestartOwed)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a restart is still owed: %v", err)
		}
	}

	r, err := apply(1, "c1")
	if err != nil || r.Outcome != txn.OutcomeRolledBack {
		t.Fatalf("%+v %v", r, err)
	}
	checkStartLimitText(t, r.Reason, snmpService)
	if !strings.Contains(r.Reason, "docker start") {
		t.Errorf("%q does not say what the rollback starts", r.Reason)
	}
	restored()
	if got := strings.Join(u.calls, ","); got != "systemctl restart snmp.service,docker start" || !u.failed {
		t.Fatalf("calls %s, failed %v", got, u.failed)
	}

	// Also once systemd would allow a start again.
	for _, refused := range []int64{u.refused, 1} {
		u.calls, u.refused = nil, refused
		if refused == 1 {
			u.interval, u.left = "1us", 3
		}
		beforeDB, beforeFiles := s.state()
		r, err = apply(2, "c2")
		if err == nil || r.Outcome != "" || !errors.Is(err, ErrStartLimit) || !strings.Contains(err.Error(), "nothing was written") || strings.Contains(err.Error(), testCommunity) {
			t.Fatalf("not refused before the transaction: %+v %v", r, err)
		}
		if refused == 1 {
			if !strings.Contains(err.Error(), "systemd allows a start now, run `systemctl start snmp.service`") {
				t.Errorf("message %q", err)
			}
		} else {
			checkStartLimitText(t, err.Error(), snmpService)
		}
		afterDB, afterFiles := s.state()
		if len(u.calls) != 0 || !scopedEqual(beforeDB, afterDB, HostTables...) || !maps.EqualFunc(beforeFiles, afterFiles, bytes.Equal) {
			t.Fatalf("the refused generation wrote; calls %v", u.calls)
		}
	}
	restored()

	// The operator starts the service: the same generation applies.
	u.failed = false
	for _, connection := range []string{"c3", "c4"} {
		if r, err = apply(2, connection); err != nil {
			t.Fatal(err)
		}
	}
	if r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	// A setting in place needs no start and is not refused.
	u.failed = true
	for _, connection := range []string{"c5", "c6"} {
		if r, err = apply(3, connection); err != nil {
			t.Fatal(err)
		}
	}
	if r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
}

// A rollback whose own restart is refused reports the limit, and its retry
// finishes: it starts the container that the refused restart left stopped.
func TestSNMPRollbackReportsTheStartLimitAndFinishes(t *testing.T) {
	s := newSystemTransaction(t)
	ctx := t.Context()
	u := limitSNMP(s, 1)
	db, _ := s.state()
	q := s.f.request(SNMP{Location: "public", Community: testCommunity})
	if r, err := s.engine.Apply(WithSystemCandidate(ctx, q), s.plan(1, q), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	s.clock.seconds += SystemDeadline.Seconds()
	done, err := s.engine.Expire(ctx)
	if done || !errors.Is(err, ErrStartLimit) {
		t.Fatalf("%v %v", done, err)
	}
	checkStartLimitText(t, err.Error(), snmpService)
	if done, err = s.engine.Expire(ctx); !done || err != nil {
		t.Fatalf("the rollback did not finish: %v %v", done, err)
	}
	if after, _ := s.state(); !scopedEqual(db, after, HostTables...) || !scopedEqual(db, s.f.loaded, HostTables...) || !s.f.running || !u.failed || s.saves != 0 {
		t.Fatalf("not restored: running %v, failed %v, %d saves", s.f.running, u.failed, s.saves)
	}
}

// With persisted SNMPv3 users the activation stops the service first; a
// failed service stops nothing, and the failure names the start limit.
func TestSNMPActivationWithUsersReportsTheStartLimit(t *testing.T) {
	s := newSystemTransaction(t)
	u := limitSNMP(s, 0)
	u.failed = true
	u.refused, _ = nativeprog.MonotonicUSec()
	user := fixtureUSMUser(SNMPAuthPriv)
	s.f.usm = map[string]SNMPUser{user.Name: user}
	s.f.persist()
	_, _, err := s.f.n.prepareSNMPActivation(t.Context(), snmpService)
	if !errors.Is(err, ErrStartLimit) || !errors.Is(err, ErrNative) {
		t.Fatal(err)
	}
	checkStartLimitText(t, err.Error(), snmpService)
}

// The NTP daemon's activation reports its start limit the same way; another
// failure stays what it was.
func TestNTPStartLimitIsReported(t *testing.T) {
	for _, limited := range []bool{true, false} {
		f := newChronyFixture(t)
		u := &limitedUnit{service: "chrony.service", interval: "20min", stop: func() {}}
		run := u.wrap(f.n.Run)
		f.n.Run = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
			if !limited && strings.Join(args, " ") == "systemctl restart chrony.service" {
				return nil, ErrNative
			}
			return run(ctx, args, input)
		}
		q := ntpRequest("1", &NTPMakeStep{ThresholdSeconds: 1, Limit: 3})
		_, err := f.engine.EnsureWithin(txn.Within(t.Context()), q)
		if !errors.Is(err, ErrNative) || errors.Is(err, ErrStartLimit) != limited {
			t.Fatalf("limited %v: %v", limited, err)
		}
		if limited {
			checkStartLimitText(t, err.Error(), "chrony.service")
			if strings.Contains(err.Error(), "docker") {
				t.Errorf("NTP message names the SNMP container: %v", err)
			}
		}
	}
}
