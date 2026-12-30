// SPDX-License-Identifier: Apache-2.0

package rehearsal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

var names = []string{"network", "breakout", "host-management"}

func prepared(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "rehearsal")
	if err := Prepare(t.Context(), dir, names); err != nil {
		t.Fatal(err)
	}
	return dir
}

// realGroups stand for the groups of the switch: a rehearsal must never call them.
func realGroups(names ...string) []txn.Group {
	out := make([]txn.Group, 0, len(names))
	for _, n := range names {
		out = append(out, untouchable{name: n})
	}
	return out
}

type untouchable struct {
	txn.Group // nil: every call but Name panics
	name      string
}

func (u untouchable) Name() string { return u.name }

func TestWatchdogThatRollsBackPasses(t *testing.T) {
	dir := prepared(t)
	if err := Check(dir, names); err == nil || !strings.Contains(err.Error(), "still in the journal") {
		t.Fatalf("passed without a pass: %v", err)
	}
	// It may restore more groups than the switch needs.
	if err := Run(t.Context(), dir, realGroups(append([]string{"another"}, names...)...)); err != nil {
		t.Fatal(err)
	}
	if err := Check(dir, names); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), dir, realGroups(names...)); err == nil {
		t.Fatal("a second pass had nothing to roll back and passed")
	}
}

func TestWatchdogWithoutAGroupFails(t *testing.T) {
	dir := prepared(t)
	if err := Run(t.Context(), dir, realGroups("network", "breakout")); err == nil || !strings.Contains(err.Error(), "host-management") {
		t.Fatalf("%v", err)
	}
	if Check(dir, names) == nil {
		t.Fatal("passed")
	}
}

// Check trusts the files, not the watchdog.
func TestCheckFindsWhatWasNotRestored(t *testing.T) {
	for name, damage := range map[string]func(dir string) error{
		"value":     func(dir string) error { return os.WriteFile(group{dir, "breakout"}.file(), []byte("changed"), 0o600) },
		"heartbeat": func(dir string) error { return os.Remove(filepath.Join(dir, journalDir, "watchdog.json")) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := prepared(t)
			if err := Run(t.Context(), dir, realGroups(names...)); err != nil {
				t.Fatal(err)
			}
			if err := damage(dir); err != nil {
				t.Fatal(err)
			}
			if Check(dir, names) == nil {
				t.Fatal("passed")
			}
		})
	}
}

func TestRunRefusesAnotherProtocol(t *testing.T) {
	dir := prepared(t)
	if err := os.WriteFile(filepath.Join(dir, protocolFile), []byte("V0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), dir, realGroups(names...)); err == nil || !strings.Contains(err.Error(), Protocol) {
		t.Fatalf("%v", err)
	}
}
