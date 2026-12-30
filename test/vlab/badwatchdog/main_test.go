// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/rehearsal"
)

// The scenario needs a watchdog that is installed and then fails.
func TestPassesOnlyTheRehearsal(t *testing.T) {
	program := filepath.Join(t.TempDir(), "badwatchdog")
	if out, err := exec.Command("go", "build", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	groups := []string{"management", "network"}
	dir := filepath.Join(t.TempDir(), "rehearsal")
	if err := rehearsal.Prepare(t.Context(), dir, groups); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(program, "--rehearse="+dir).CombinedOutput(); err != nil {
		t.Fatalf("rehearsal: %v: %s", err, out)
	}
	if err := rehearsal.Check(dir, groups); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(program).Run(); err == nil {
		t.Fatal("a pass succeeded")
	}
}
