// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ztpSteps answers with one step after the other, and then the last one.
type ztpSteps struct {
	steps []func() (bool, bool, error)
	calls int
}

func (s *ztpSteps) ZTPState(context.Context) (bool, bool, error) {
	i := min(s.calls, len(s.steps)-1)
	s.calls++
	return s.steps[i]()
}

func ztpStep(active, loaded bool, err error) func() (bool, bool, error) {
	return func() (bool, bool, error) { return active, loaded, err }
}

func testZTPGate(t *testing.T, settle time.Duration, steps ...func() (bool, bool, error)) (ztpGate, *ztpSteps, *strings.Builder) {
	t.Helper()
	backend, logs := &ztpSteps{steps: steps}, &strings.Builder{}
	g := newZTPGate(backend, func(f string, a ...any) { fmt.Fprintf(logs, f+"\n", a...) })
	g.policyFile, g.poll, g.settle = filepath.Join(t.TempDir(), "ztp_dhcp.json"), time.Millisecond, settle
	return g, backend, logs
}

// A switch that ZTP does not run starts its switchlet at once, silently.
func TestZTPGateOpenWithoutZTP(t *testing.T) {
	g, backend, logs := testZTPGate(t, time.Minute, ztpStep(false, true, nil))
	if err := g.wait(t.Context()); err != nil || backend.calls != 1 || logs.Len() != 0 {
		t.Errorf("error %v, %d reads, log %q", err, backend.calls, logs)
	}
}

// The switchlet waits for the whole end of ZTP: its table is removed, a
// reload fills CONFIG_DB again, and the DHCP policy goes last.
func TestZTPGateWaitsForTheEndOfZTP(t *testing.T) {
	var g ztpGate
	g, backend, logs := testZTPGate(t, time.Minute,
		ztpStep(true, true, nil), ztpStep(true, true, nil), ztpStep(false, false, nil), ztpStep(false, false, errors.New("reset")),
		ztpStep(false, true, nil),
		func() (bool, bool, error) { return false, true, os.Remove(g.policyFile) })
	if err := os.WriteFile(g.policyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := g.wait(t.Context()); err != nil || backend.calls != 6 {
		t.Errorf("error %v after %d reads, want 6: %s", err, backend.calls, logs)
	}
	if !strings.Contains(logs.String(), "ZTP is active") || !strings.Contains(logs.String(), "has finished") || strings.Contains(logs.String(), "starting anyway") {
		t.Errorf("log %q", logs)
	}
}

// Active ZTP holds without limit; anything else only for the settle time.
func TestZTPGateLimits(t *testing.T) {
	g, _, _ := testZTPGate(t, time.Millisecond, ztpStep(true, true, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := g.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("active ZTP: %v, want the context's end", err)
	}
	for name, step := range map[string]func() (bool, bool, error){
		"not loaded": ztpStep(false, false, nil), "unreadable": ztpStep(false, false, errors.New("refused")), "policy left behind": ztpStep(false, true, nil),
	} {
		g, _, logs := testZTPGate(t, 20*time.Millisecond, step)
		if err := os.WriteFile(g.policyFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := g.wait(t.Context()); err != nil || !strings.Contains(logs.String(), "starting anyway") {
			t.Errorf("%s: %v, log %q", name, err, logs)
		}
	}
}
