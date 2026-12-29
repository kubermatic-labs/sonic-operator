// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// outageOptions confirm synchronously. up is whether the confirming endpoint
// answers now; every refused confirmation uses up the deadline.
func (f *fixture) outageOptions(up func() bool) Options {
	return Options{
		ReachableWait: 10 * time.Millisecond,
		Confirm: func(context.Context, Generation) error {
			if up() {
				return nil
			}
			f.clock.advance(DefaultDeadline)
			return errors.New("API unreachable")
		},
		Reachable: func(context.Context) error {
			if up() {
				return nil
			}
			return errors.New("API unreachable")
		},
	}
}

func (f *fixture) crashes(t *testing.T) int {
	t.Helper()
	st, err := f.e.store.load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Crashes == nil {
		return 0
	}
	return st.Crashes.Count
}

// An outage of the confirming endpoint rolls the generation back at the
// deadline without latching it; it applies once the endpoint is back.
func TestOutageIsInconclusive(t *testing.T) {
	f := newFixture(t)
	up := false
	f.e = f.open(t, f.outageOptions(func() bool { return up }))
	p := f.plan(1, "a")
	r, err := f.e.Apply(t.Context(), p, "c1")
	if !errors.Is(err, ErrInconclusive) || r.Outcome != "" || !strings.Contains(err.Error(), "attempt 1 of 3") {
		t.Fatalf("%+v %v", r, err)
	}
	if _, ok := f.dev.get("VRF"); ok || f.group.persists != 0 || f.dev.savedValue("VRF") != "" {
		t.Fatal("not rolled back, or an unconfirmed change was persisted")
	}
	if s := f.status(t); s.Entry != nil || s.Failed != nil || f.crashes(t) != 1 {
		t.Fatalf("%+v, count %d", s, f.crashes(t))
	}
	if err := f.e.Guard(t.Context()); err != nil {
		t.Fatalf("writes stay frozen: %v", err)
	}
	up = true
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if f.crashes(t) != 0 || f.dev.savedValue("VRF") != "a" {
		t.Fatal("not persisted, or the count was not cleared")
	}
}

// A generation that cuts the path itself is latched after one attempt: the
// endpoint is checked with the previous configuration restored, also when the
// network needs a moment to come back.
func TestGenerationThatCutsThePathIsLatched(t *testing.T) {
	for _, slow := range []bool{false, true} {
		t.Run(fmt.Sprintf("slow=%v", slow), func(t *testing.T) {
			f := newFixture(t)
			intact := func() bool { _, cut := f.dev.get("VRF"); return !cut }
			o := f.outageOptions(intact)
			o.ReachableWait = 0 // the default
			checks := 0
			o.Reachable = func(context.Context) error {
				checks++
				if !intact() {
					t.Error("checked before the previous configuration was restored")
				}
				if slow && checks == 1 {
					return errors.New("no route yet")
				}
				return nil
			}
			f.e = f.open(t, o)
			r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1")
			s := f.status(t)
			if err != nil || r.Outcome != OutcomeRolledBack || s.Failed == nil || s.Entry != nil {
				t.Fatalf("not latched: %+v %v %+v", r, err, s)
			}
			if !strings.Contains(s.Failed.Reason, "not confirmed before the deadline: API unreachable") || r.Reason != s.Failed.Reason {
				t.Fatalf("reason %q, journal %q", r.Reason, s.Failed.Reason)
			}
			if f.crashes(t) != 0 {
				t.Fatal("the count outlived the latch")
			}
		})
	}
}

// The bound holds across switchlet restarts.
func TestInconclusiveAttemptsAreBoundedAcrossRestarts(t *testing.T) {
	f := newFixture(t)
	o := f.outageOptions(func() bool { return false })
	p := f.plan(1, "a")
	for attempt := 1; attempt <= 3; attempt++ {
		f.e = f.open(t, o)
		r, err := f.e.Apply(t.Context(), p, "c1")
		if _, ok := f.dev.get("VRF"); ok {
			t.Fatalf("attempt %d: not rolled back", attempt)
		}
		s := f.status(t)
		if attempt < 3 {
			if !errors.Is(err, ErrInconclusive) || s.Failed != nil {
				t.Fatalf("attempt %d: %+v %v %+v", attempt, r, err, s)
			}
			continue
		}
		if err != nil || r.Outcome != OutcomeRolledBack || s.Failed == nil || !strings.Contains(s.Failed.Reason, "attempt 3 of 3") {
			t.Fatalf("not latched at the bound: %+v %v %+v", r, err, s)
		}
	}
	f.e = f.open(t, o)
	applied := false
	p.Apply = func(context.Context) error { applied = true; return nil }
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeRolledBack || applied {
		t.Fatalf("latched generation retried: %+v %v", r, err)
	}
}

// A crash after the rollback and before its result is recorded: the switchlet or
// the watchdog finishes the rollback, and the attempt is counted once.
func TestCrashDuringTheCheckCountsTheAttemptOnce(t *testing.T) {
	for _, by := range []string{"switchlet", "watchdog"} {
		t.Run(by, func(t *testing.T) {
			f := newFixture(t)
			o := f.outageOptions(func() bool { return false })
			var crashed string
			check := o.Reachable
			o.Reachable = func(ctx context.Context) error {
				if crashed == "" {
					crashed = copyDir(t, f.dir)
				}
				return check(ctx)
			}
			f.e = f.open(t, o)
			p := f.plan(1, "a")
			_, _ = f.e.Apply(t.Context(), p, "c1")
			f.dir = crashed
			if by == "watchdog" {
				w, err := Open(f.dir, []Group{f.group}, Options{Clock: f.clock, Logf: t.Logf})
				if err != nil {
					t.Fatal(err)
				}
				if done, err := w.Watch(t.Context()); !done || err != nil {
					t.Fatalf("watch: %v %v", done, err)
				}
			}
			f.e = f.open(t, f.outageOptions(func() bool { return false }))
			if s := f.status(t); s.Entry != nil || s.Failed != nil || f.crashes(t) != 1 {
				t.Fatalf("%+v, count %d", s, f.crashes(t))
			}
			if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil || !strings.Contains(err.Error(), "attempt 2 of 3") {
				t.Fatalf("%v", err)
			}
		})
	}
}

// A rollback that fails at first is judged once it completes.
func TestRetriedRollbackIsStillJudged(t *testing.T) {
	f := newFixture(t)
	intact := func() bool { _, cut := f.dev.get("VRF"); return !cut }
	f.e = f.open(t, f.outageOptions(intact))
	f.group.restoreErr = errors.New("redis busy")
	r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1")
	if err == nil || errors.Is(err, ErrInconclusive) || r.Outcome != "" || !strings.Contains(err.Error(), "redis busy") {
		t.Fatalf("%+v %v", r, err)
	}
	if !errors.Is(f.e.Guard(t.Context()), ErrPending) {
		t.Fatal("writes must stay frozen until the rollback completes")
	}
	f.group.restoreErr = nil
	if done, err := f.e.Expire(t.Context()); !done || err != nil {
		t.Fatalf("%v %v", done, err)
	}
	if s := f.status(t); s.Failed == nil || s.Entry != nil {
		t.Fatalf("a generation that cut the path was not latched: %+v", s)
	}
}

// A rollback by the watchdog latches as before: it cannot check the endpoint.
func TestWatchdogRollbackLatchesDespiteAnOutage(t *testing.T) {
	f := newFixture(t)
	o := f.outageOptions(func() bool { return false })
	ctx, cancel := context.WithCancel(t.Context())
	o.Confirm = func(context.Context, Generation) error { cancel(); return errors.New("API unreachable") }
	f.e = f.open(t, o)
	if r, _ := f.e.Apply(ctx, f.plan(1, "a"), "c1"); r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("%+v", r)
	}
	f.clock.advance(DefaultDeadline + WatchdogGrace)
	w, err := Open(f.dir, []Group{f.group}, Options{Clock: f.clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := w.Watch(t.Context()); !done || err != nil {
		t.Fatalf("watch: %v %v", done, err)
	}
	if s := f.status(t); s.Failed == nil || !strings.Contains(s.Failed.Reason, "rollback watchdog") {
		t.Fatalf("%+v", s)
	}
}
