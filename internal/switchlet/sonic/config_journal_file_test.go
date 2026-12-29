// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func journalTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The journal lock excludes other processes, such as the watchdog.
func TestJournalProcessLock(t *testing.T) {
	if dir := os.Getenv("SONIC_JOURNAL_LOCK_CHILD"); dir != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if j, err := (&SonicBackend{}).lockJournalDir(ctx, dir); err == nil {
			j.close()
			t.Fatal("child bypassed lock")
		}
		fmt.Println("child lock timed out")
		return
	}
	dir := journalTestDir(t)
	j, err := (&SonicBackend{}).lockJournalDir(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJournalProcessLock$")
	cmd.Env = append(os.Environ(), "SONIC_JOURNAL_LOCK_CHILD="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "child lock timed out") {
		t.Fatalf("child lock: %v %s", err, out)
	}
}

func TestJournalDirectorySafety(t *testing.T) {
	for _, name := range []string{"missing lock", "symlink lock", "hard-linked lock", "public lock", "public directory"} {
		t.Run(name, func(t *testing.T) {
			dir := journalTestDir(t)
			lock := filepath.Join(dir, ".lock")
			var err error
			switch name {
			case "missing lock":
				err = os.Remove(lock)
			case "symlink lock":
				if err = os.Rename(lock, lock+".original"); err == nil {
					err = os.Symlink(lock+".original", lock)
				}
			case "hard-linked lock":
				err = os.Link(lock, lock+".link")
			case "public lock":
				err = os.Chmod(lock, 0o644)
			case "public directory":
				err = os.Chmod(dir, 0o755)
			}
			if err != nil {
				t.Fatal(err)
			}
			if j, err := (&SonicBackend{}).lockJournalDir(t.Context(), dir); err == nil {
				j.close()
				t.Fatal("unsafe journal accepted")
			}
		})
	}
}

func TestInitJournalDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	err := initJournalDir(dir)
	if os.Geteuid() != 0 {
		if err == nil {
			t.Fatal("journal created without root")
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("refused journal left files")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := initJournalDir(dir); err != nil {
		t.Fatalf("existing journal: %v", err)
	}
}
