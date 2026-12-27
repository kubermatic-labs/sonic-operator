// SPDX-License-Identifier: Apache-2.0
package host

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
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

// shiftingLocks lists locks the way the kernel does: a read returns whole lines
// from the current list and the next one continues at the line number. After
// every read the first lock is released, so the rest moves up by one line.
type shiftingLocks struct {
	locks []string
	next  int
}

func (l *shiftingLocks) Read(p []byte) (int, error) {
	n := 0
	for l.next < len(l.locks) && n+len(l.locks[l.next]) <= len(p) {
		n += copy(p[n:], l.locks[l.next])
		l.next++
	}
	if n == 0 {
		return 0, io.EOF
	}
	l.locks = l.locks[1:]
	return n, nil
}

func TestReadLocksKeepsEntriesWhileOtherLocksAreReleased(t *testing.T) {
	const count = 60
	l := &shiftingLocks{}
	for i := range count {
		l.locks = append(l.locks, fmt.Sprintf("%d: FLOCK  ADVISORY  WRITE 1234 fc:00:%d 0 EOF\n", i+1, 657000+i))
	}
	want := strings.Join(l.locks, "")
	got, err := readLocks(l)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("read %d of %d locks that were all listed at the start", strings.Count(got, "\n"), count)
	}
}
