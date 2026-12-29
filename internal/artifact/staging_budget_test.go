// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRepeatedLatePathFailureDoesNotAccumulatePayloads(t *testing.T) {
	f := newFakeSwitch(t)
	// The unit is staged after the large binary.
	unit := filepath.Join(f.root, switchletUnitPath)
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", unit); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := f.e.Ensure(f.b, time.Now()); err == nil {
			t.Fatal("late symlink accepted")
		}
	}
	entries, _ := os.ReadDir(filepath.Join(f.root, "host/artifacts"))
	for _, entry := range entries {
		if entry.IsDir() && len(entry.Name()) == 32 {
			t.Fatal("failed staging accumulated a token payload directory")
		}
	}
}

func TestStagingPreservesRecoverySpaceReserve(t *testing.T) {
	f := newFakeSwitch(t)
	f.e.AvailableSpace = func(string) (uint64, error) { return RecoveryReserveBytes, nil }
	if _, err := f.e.Ensure(f.b, time.Now()); err == nil {
		t.Fatal("staging consumed the recovery reserve")
	}
}
