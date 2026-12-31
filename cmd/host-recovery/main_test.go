// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/server"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/rehearsal"
)

// configDB stands for the backend, which needs a switch. Both binaries take
// the CONFIG_DB groups from the same method of it.
type configDB struct{}

type namedGroup struct {
	txn.Group
	name string
}

func (g namedGroup) Name() string { return g.name }

func (configDB) TransactionGroups(string) ([]txn.Group, error) {
	return []txn.Group{namedGroup{name: sonic.NetworkTableGroup}, namedGroup{name: sonic.BreakoutTableGroup}}, nil
}

// The watchdog can restore exactly what the switchlet can write. A table group
// that is registered in only one of the two binaries fails here.
func TestWatchdogHasTheGroupsOfTheSwitchlet(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := host.NewEngine(dir, &host.Native{WithTransactionLocks: func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }})
	if err != nil {
		t.Fatal(err)
	}
	watchdog, err := transactionGroups(dir, configDB{}, h)
	if err != nil {
		t.Fatal(err)
	}
	switchlet, err := server.TransactionGroups(configDB{}, dir, func(context.Context) (*host.Engine, error) { return h, nil })
	if err != nil {
		t.Fatal(err)
	}
	names := func(groups []txn.Group) []string {
		var out []string
		for _, g := range groups {
			out = append(out, g.Name())
		}
		slices.Sort(out)
		return out
	}
	want := []string{sonic.BreakoutTableGroup, host.ManagementTableGroup, sonic.NetworkTableGroup, host.SystemTableGroup, host.ServicesTableGroup}
	if got := names(watchdog); !slices.Equal(got, want) {
		t.Errorf("groups of the watchdog: %v, want %v", got, want)
	}
	if got := names(switchlet); !slices.Equal(got, want) {
		t.Errorf("groups of the switchlet: %v, want %v", got, want)
	}
}

// The rehearsal reads the journals of the switch with the real table groups and
// rolls back the scratch journal only.
func TestRehearsalLeavesTheSwitchAlone(t *testing.T) {
	cfg := host.RecoveryConfig{JournalDir: t.TempDir(), TransactionJournalDir: t.TempDir()}
	for _, dir := range []string{cfg.JournalDir, cfg.TransactionJournalDir} {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h, err := host.NewEngine(cfg.JournalDir, &host.Native{WithTransactionLocks: func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }})
	if err != nil {
		t.Fatal(err)
	}
	groups := []string{sonic.BreakoutTableGroup, host.ManagementTableGroup, sonic.NetworkTableGroup, host.SystemTableGroup}
	prepare := func() string {
		dir := filepath.Join(t.TempDir(), "rehearsal")
		if err := rehearsal.Prepare(t.Context(), dir, groups); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	dir := prepare()
	if err := rehearsePass(t.Context(), dir, cfg, configDB{}, h); err != nil {
		t.Fatal(err)
	}
	if err := rehearsal.Check(dir, groups); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(cfg.TransactionJournalDir); err != nil || len(left) != 0 {
		t.Fatalf("the rehearsal wrote to the journal of the switch: %v %v", left, err)
	}
	if err := os.WriteFile(filepath.Join(cfg.TransactionJournalDir, txn.JournalFile), []byte(`{"version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rehearsePass(t.Context(), prepare(), cfg, configDB{}, h); err == nil || !strings.Contains(err.Error(), "journal") {
		t.Fatalf("passed on a switch whose journal it cannot read: %v", err)
	}
	cfg.TransactionJournalDir = ""
	if err := rehearsePass(t.Context(), prepare(), cfg, configDB{}, h); err == nil {
		t.Fatal("passed without a transaction journal")
	}
}

// The supervisor looks for the protocol in the program before it runs it.
func TestBinaryNamesTheRehearsalProtocol(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the program")
	}
	out := filepath.Join(t.TempDir(), "watchdog")
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", out, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, b)
	}
	data, err := os.ReadFile(out)
	if err != nil || !bytes.Contains(data, []byte(rehearsal.Protocol)) {
		t.Fatalf("%s is not in the program: %v", rehearsal.Protocol, err)
	}
}
