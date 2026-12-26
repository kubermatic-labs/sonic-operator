// SPDX-License-Identifier: Apache-2.0
package host

import (
	"path/filepath"
	"testing"
)

func TestRecordLockHeldFollowsTheRecordLock(t *testing.T) {
	e, _, _ := newTestEngine(t)
	if RecordLockHeld(e.dir) || RecordLockHeld(filepath.Join(e.dir, "missing")) {
		t.Fatal("a store without a lock file reported as held")
	}
	for range 2 {
		_, unlock, err := lockRecord(t.Context(), e.dir, e.syncDir)
		if err != nil {
			t.Fatal(err)
		}
		held := RecordLockHeld(e.dir)
		unlock()
		if !held {
			t.Fatal("held record lock not seen")
		}
		if RecordLockHeld(e.dir) {
			t.Fatal("released record lock reported as held")
		}
	}
}
