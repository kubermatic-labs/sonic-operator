// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"
)

// txntest crashes a driver around its own steps. The test here crashes the
// engine: after every durable write of the journal directory and after every
// call of a driver, and once more at every such point of the recovery. Between
// two points nothing outside the process changes, so these are all the states
// a crash can leave, except one inside a driver's call.

// crashSwitch is a switch with two table groups whose engine crashes at a
// chosen point. Each group has state of its own, so that a group that was not
// persisted or not restored shows.
type crashSwitch struct {
	dir   string
	clock *fakeClock
	devs  []*device
	// left is how many points pass until the crash; 0 means no crash.
	left int
}

// crashed is the panic value of a simulated crash.
type crashed struct{}

func (c *crashSwitch) point() {
	if c.left > 0 {
		if c.left--; c.left == 0 {
			panic(crashed{})
		}
	}
}

// crashes runs f, crashes it at the n-th point and reports whether f got
// that far.
func (c *crashSwitch) crashes(n int, f func()) (did bool) {
	c.left = n
	defer func() {
		c.left = 0
		if v := recover(); v != nil {
			if _, ok := v.(crashed); !ok {
				panic(v)
			}
			did = true
		}
	}()
	f()
	return false
}

// crashGroup is a memGroup with a point after each of its calls.
type crashGroup struct {
	*memGroup
	c *crashSwitch
}

func (g crashGroup) Snapshot(ctx context.Context) ([]byte, error) {
	data, err := g.memGroup.Snapshot(ctx)
	g.c.point()
	return data, err
}

func (g crashGroup) Persist(ctx context.Context) error {
	err := g.memGroup.Persist(ctx)
	g.c.point()
	return err
}

func (g crashGroup) Restore(ctx context.Context, data []byte) error {
	err := g.memGroup.Restore(ctx, data)
	g.c.point()
	return err
}

func newCrashSwitch(t *testing.T) *crashSwitch {
	t.Helper()
	return &crashSwitch{dir: privateDir(t), clock: newClock(), devs: []*device{newDevice(), newDevice()}}
}

// open opens the journal as a new process, without Recover.
func (c *crashSwitch) open(t *testing.T) *Engine {
	t.Helper()
	groups := []Group{
		crashGroup{&memGroup{name: "first", dev: c.devs[0]}, c},
		crashGroup{&memGroup{name: "last", dev: c.devs[1]}, c},
	}
	e, err := Open(c.dir, groups, Options{Clock: c.clock, ConfirmSettle: -1, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	e.store.syncDir = func(*os.File) error { c.point(); return nil }
	return e
}

func (c *crashSwitch) switchlet(t *testing.T) *Engine {
	t.Helper()
	e := c.open(t)
	if err := e.Recover(t.Context()); err != nil {
		t.Fatalf("recover: %v", err)
	}
	return e
}

func (c *crashSwitch) plan() Plan {
	return Plan{
		Generation: gen(1, "a"),
		Groups:     []string{"first", "last"},
		Apply: func(context.Context) error {
			for _, d := range c.devs {
				d.set("VRF", "a")
				c.point()
			}
			return nil
		},
		Verify: func(context.Context) error {
			for _, d := range c.devs {
				if v, _ := d.get("VRF"); v != "a" {
					return errors.New("not applied")
				}
			}
			return nil
		},
	}
}

func (c *crashSwitch) apply(t *testing.T, e *Engine, conn string, want Outcome) {
	t.Helper()
	if r, err := e.Apply(t.Context(), c.plan(), conn); err != nil || r.Outcome != want {
		t.Fatalf("apply over %s: %+v, %v; want %s", conn, r, err, want)
	}
}

// has fails unless every group holds exactly want, running and saved.
func (c *crashSwitch) has(t *testing.T, want map[string]string) {
	t.Helper()
	for i, d := range c.devs {
		if !maps.Equal(d.running, want) || !maps.Equal(d.saved, want) {
			t.Fatalf("group %d: running %v, saved %v; want %v", i, d.running, d.saved, want)
		}
	}
}

func (c *crashSwitch) journal(t *testing.T) *state {
	t.Helper()
	st, err := (&store{dir: c.dir}).load()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// recoverBy ends the transaction after a crash, crashing at the m-th point.
func (c *crashSwitch) recoverBy(t *testing.T, by string, m int) (did bool) {
	t.Helper()
	if by == "reboot" {
		c.clock.reboot()
		for _, d := range c.devs {
			d.running = maps.Clone(d.saved)
		}
	}
	e := c.open(t)
	return c.crashes(m, func() {
		var err error
		if by == "watchdog" {
			_, err = e.Watch(t.Context())
		} else {
			err = e.Recover(t.Context())
		}
		if err != nil {
			t.Fatalf("recovery by %s: %v", by, err)
		}
	})
}

func TestCrashAtEveryPoint(t *testing.T) {
	seen := map[Phase]bool{}
	for _, tc := range []struct {
		name string
		// before runs without a crash, run with one.
		before, run func(t *testing.T, c *crashSwitch, e *Engine)
	}{
		{
			name:   "confirmed",
			before: func(*testing.T, *crashSwitch, *Engine) {},
			run: func(t *testing.T, c *crashSwitch, e *Engine) {
				c.apply(t, e, "c1", OutcomeAwaitingConfirmation)
				c.apply(t, e, "c2", OutcomeApplied)
			},
		},
		{
			name: "rolled back at the deadline",
			before: func(t *testing.T, c *crashSwitch, e *Engine) {
				c.apply(t, e, "c1", OutcomeAwaitingConfirmation)
				c.clock.advance(DefaultDeadline)
			},
			run: func(t *testing.T, _ *crashSwitch, e *Engine) {
				if done, err := e.Expire(t.Context()); !done || err != nil {
					t.Fatalf("expire: %v %v", done, err)
				}
			},
		},
	} {
		// crash returns a switch that crashed at the n-th point, or nil if
		// the scenario has fewer.
		crash := func(t *testing.T, n int) *crashSwitch {
			c := newCrashSwitch(t)
			e := c.switchlet(t)
			tc.before(t, c, e)
			if !c.crashes(n, func() { tc.run(t, c, e) }) {
				return nil
			}
			return c
		}
		for n := 1; crash(t, n) != nil; n++ {
			for _, by := range []string{"switchlet", "watchdog", "reboot"} {
				t.Run(fmt.Sprintf("%s/point %d/%s", tc.name, n, by), func(t *testing.T) {
					for m, again := 0, true; again; m++ {
						// m == 0: the recovery does not crash.
						again = recoversFrom(t, crash(t, n), by, m, seen) || m == 0
					}
				})
			}
		}
	}
	for _, p := range []Phase{PhaseApplying, PhaseVerified, PhaseConfirmed, PhaseRollingBack, ""} {
		if !seen[p] {
			t.Errorf("no crash hit phase %q; the test proves too little", p)
		}
	}
}

// recoversFrom checks what a crash left on c, and that the recovery ends in
// the old or the new configuration, also when it crashes at its m-th point.
// It reports whether the recovery crashed.
func recoversFrom(t *testing.T, c *crashSwitch, by string, m int, seen map[Phase]bool) bool {
	t.Helper()
	old, applied := map[string]string{"KEEP": "1"}, map[string]string{"KEEP": "1", "VRF": "a"}
	st := c.journal(t)
	var phase Phase
	latched := st.Failed != nil
	if ent := st.Entry; ent != nil {
		phase = ent.Phase
		latched = by == "watchdog" || ent.Latch
	}
	seen[phase] = true
	if st.Applied == nil && phase != PhaseConfirmed && slices.ContainsFunc(c.devs, func(d *device) bool { return !maps.Equal(d.saved, old) }) {
		t.Fatalf("phase %q: an unconfirmed generation was saved", phase)
	}

	if by == "watchdog" {
		c.clock.advance(DefaultDeadline + WatchdogGrace)
	}
	did := c.recoverBy(t, by, m)
	if did {
		c.recoverBy(t, by, 0)
	}
	e := c.switchlet(t)
	s, err := e.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.Entry != nil || e.Guard(t.Context()) != nil || len(snapshotFiles(t, c.dir)) != 0 {
		t.Fatalf("phase %q, recovery point %d: the transaction is not finished: %+v", phase, m, s)
	}
	if st.Applied != nil {
		// The journal says that the generation was saved.
		c.has(t, applied)
		return did
	}
	c.has(t, old)
	// One crash does not latch the generation, a passed deadline does.
	if (s.Failed != nil) != latched {
		t.Fatalf("phase %q, recovery point %d: latch %+v, want latched=%v", phase, m, s.Failed, latched)
	}
	if latched {
		c.apply(t, e, "c1", OutcomeRolledBack)
		c.has(t, old)
		return did
	}
	c.apply(t, e, "c1", OutcomeAwaitingConfirmation)
	c.apply(t, e, "c2", OutcomeApplied)
	c.has(t, applied)
	return did
}
