// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// releasePlan is a generation without system settings: it releases c.
func (s *systemTransaction) releasePlan(number int64, c Claim) txn.Plan {
	p := s.plan(number, Request{})
	p.Apply = func(ctx context.Context) error { return s.f.engine.ReleaseWithin(ctx, c) }
	p.Verify = func(context.Context) error { return nil }
	return p
}

func (s *systemTransaction) hostRecord(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.f.dir, "host.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// After a generation without the system settings, the next object is a first
// claim: what somebody changed on the switch meanwhile is refused, not
// replaced. An object with the settings as they are is accepted.
func TestReleasedSystemIsAFirstClaim(t *testing.T) {
	for _, changed := range []bool{true, false} {
		s := newSystemTransaction(t)
		q := s.f.request(SNMP{Location: "public"})
		s.adopt(t, 1, q)
		restarts := s.f.restarts
		for _, connection := range []string{"c1", "c2"} {
			if _, err := s.engine.Apply(t.Context(), s.releasePlan(2, Claim{"System", q.Owner}), connection); err != nil {
				t.Fatal(err)
			}
		}
		if got := s.hostRecord(t); got != "{}" {
			t.Fatalf("still claimed: %s", got)
		}
		if s.f.db["SNMP"]["LOCATION"]["Location"] != "public" || s.f.restarts != restarts {
			t.Fatal("the release changed the settings")
		}
		if changed {
			s.f.db["SNMP_COMMUNITY"] = map[string]map[string]string{"by-hand": {"TYPE": "RO"}}
			s.f.settle(SNMP{Location: "public"})
		}
		q.Revision = "3"
		r := s.applySystem(t, 3, q)
		if (r.Outcome == txn.OutcomeApplied) == changed || changed && !strings.Contains(r.Reason, "ForeignConflict") {
			t.Fatalf("changed by hand %v: %+v", changed, r)
		}
		if changed && s.f.db["SNMP_COMMUNITY"]["by-hand"] == nil {
			t.Fatal("the community added by hand is gone")
		}
	}
}

// The rollback of an unconfirmed release puts the claim back, also when the
// watchdog does it: it knows only the journaled snapshot. The object then
// still owns its settings and changes them without a refusal.
func TestRolledBackReleaseKeepsTheClaim(t *testing.T) {
	for _, byWatchdog := range []bool{false, true} {
		s := newSystemTransaction(t)
		q := s.f.request(SNMP{Location: "public"})
		s.adopt(t, 1, q)
		before, restarts := s.hostRecord(t), s.f.restarts
		if r, err := s.engine.Apply(t.Context(), s.releasePlan(2, Claim{"System", q.Owner}), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation || s.hostRecord(t) != "{}" {
			t.Fatalf("%+v %v", r, err)
		}
		s.clock.seconds += SystemDeadline.Seconds() + txn.WatchdogGrace.Seconds()
		roll := s.engine.Expire
		if byWatchdog {
			groups, err := s.f.engine.TransactionGroups()
			if err != nil {
				t.Fatal(err)
			}
			watchdog, err := txn.Open(s.dir, groups, txn.Options{Clock: s.clock, Logf: t.Logf})
			if err != nil {
				t.Fatal(err)
			}
			roll = watchdog.Watch
		}
		if done, err := roll(t.Context()); !done || err != nil {
			t.Fatal(done, err)
		}
		if got := s.hostRecord(t); got != before {
			t.Fatalf("watchdog %v: %s, want %s", byWatchdog, got, before)
		}
		if s.f.restarts != restarts {
			t.Fatal("the rollback of a release restarted the daemon")
		}
		q = s.f.request(SNMP{Location: "rack-7", Community: "new"})
		q.Revision = "3"
		s.adopt(t, 3, q)
	}
}

func TestReleaseWithinRefusals(t *testing.T) {
	s := newSystemTransaction(t)
	q := s.f.request(SNMP{Location: "public"})
	ownSystem(t, s.f.engine, q)
	before := s.hostRecord(t)
	if err := s.f.engine.ReleaseWithin(t.Context(), Claim{"System", q.Owner}); !errors.Is(err, ErrTransactionRequired) {
		t.Fatalf("outside a transaction: %v", err)
	}
	for _, c := range []Claim{{"System", "other"}, {"Management", q.Owner}} {
		if err := s.f.engine.ReleaseWithin(txn.Within(t.Context()), c); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.hostRecord(t); got != before {
		t.Fatalf("another claim was released: %s", got)
	}
}
