// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"golang.org/x/sys/unix"
)

// ErrBusy means no host lock was acquired. A caller holding writer locks must
// release the complete lock set before retrying; it is not a recovery permit.
var ErrBusy = errors.New("host record lock busy")

func syncDirectory(f *os.File, syncFn func(*os.File) error) error {
	if syncFn != nil {
		return syncFn(f)
	}
	return f.Sync()
}
func lockMutex(ctx context.Context, mu *sync.Mutex) error {
	for !mu.TryLock() {
		if err := txn.Backoff(ctx, 5*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}
func openStore(dir string) (*os.Root, error) {
	info, e := os.Lstat(dir)
	if e != nil || secureFile(info, true) != nil {
		return nil, ErrStorage
	}
	r, e := os.OpenRoot(dir)
	if e != nil {
		return nil, ErrStorage
	}
	return r, nil
}
func readRecord(root *os.Root) (*record, error) {
	r, _, release, err := readRecordSnapshot(root)
	if release != nil {
		release()
	}
	return r, err
}

// The identity belongs to the same open file whose authenticated bytes were
// decoded. A separate path stat could accidentally identify a later publication.
func readRecordSnapshot(root *os.Root) (*record, os.FileInfo, func(), error) {
	r := &record{}
	f, e := root.OpenFile("host.json", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(e, os.ErrNotExist) {
		return r, nil, func() {}, nil
	}
	if e != nil {
		return nil, nil, nil, ErrStorage
	}
	release := func() { _ = f.Close() }
	info, e := f.Stat()
	if e != nil || secureFile(info, false) != nil {
		release()
		return nil, nil, nil, ErrStorage
	}
	b, e := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if e != nil || StrictDecode(b, r) != nil {
		release()
		return nil, nil, nil, ErrStorage
	}
	latest, e := f.Stat()
	if e != nil || !sameRecordIdentity(info, latest) {
		release()
		return nil, nil, nil, ErrConflict
	}
	return r, info, release, nil
}

func sameRecordIdentity(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && a.Mode() == b.Mode()
}
func lockRecord(ctx context.Context, dir string, syncFn func(*os.File) error) (*record, func(), error) {
	return lockRecordMode(ctx, dir, syncFn, false)
}

func lockRecordMode(ctx context.Context, dir string, syncFn func(*os.File) error, attempt bool) (*record, func(), error) {
	root, e := openStore(dir)
	if e != nil {
		return nil, nil, e
	}
	f, e := root.OpenFile("lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		_ = root.Close()
		return nil, nil, ErrStorage
	}
	unlock := func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close(); _ = root.Close() }
	info, e := f.Stat()
	if e != nil || secureFile(info, false) != nil {
		unlock()
		return nil, nil, ErrStorage
	}
	for {
		if e = ctx.Err(); e != nil {
			unlock()
			return nil, nil, e
		}
		e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if e == nil {
			break
		}
		if !errors.Is(e, syscall.EWOULDBLOCK) && !errors.Is(e, syscall.EAGAIN) {
			unlock()
			return nil, nil, ErrStorage
		}
		if attempt {
			unlock()
			return nil, nil, ErrBusy
		}
		if e = txn.Backoff(ctx, 5*time.Millisecond); e != nil {
			unlock()
			return nil, nil, e
		}
	}
	d, e := root.Open(".")
	if e != nil {
		unlock()
		return nil, nil, ErrStorage
	}
	e = syncDirectory(d, syncFn)
	_ = d.Close()
	if e != nil {
		unlock()
		return nil, nil, ErrStorage
	}
	r, e := readRecord(root)
	if e != nil {
		unlock()
		return nil, nil, e
	}
	return r, unlock, nil
}

// RecordLockHeld reports whether the kernel lists a flock on the host record
// lock of dir. It is a hint for a caller that waits after ErrBusy, never a
// permit. It reads /proc/locks instead of trying the lock, because even a
// momentary flock would make the switchlet's non-blocking attempt fail. False also
// means unknown: an unreadable file, a filesystem that lists another device, or
// an entry that readLocks missed.
func RecordLockHeld(dir string) bool {
	var parent, lock unix.Stat_t
	if unix.Lstat(dir, &parent) != nil || unix.Lstat(filepath.Join(dir, "lock"), &lock) != nil {
		return false
	}
	f, err := os.Open("/proc/locks")
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	locks, err := readLocks(f)
	if err != nil {
		return false
	}
	// The kernel lists the mounted filesystem's device. On overlayfs only a
	// directory reports that one; a file may report the layer it is stored in.
	id := fmt.Sprintf("%02x:%02x:%d", unix.Major(uint64(parent.Dev)), unix.Minor(uint64(parent.Dev)), lock.Ino) //nolint:unconvert // Dev is an int32 on macOS, where kubectl sonic builds this package.
	for line := range strings.Lines(locks) {
		// "1: FLOCK  ADVISORY  WRITE 1234 fc:00:657691 0 EOF"
		if f := strings.Fields(line); len(f) > 5 && f[1] == "FLOCK" && f[5] == id {
			return true
		}
	}
	return false
}

// readLocks reads the kernel's lock list with as few read calls as possible. One
// call sees one state of the list, but the next continues at a line number: if
// an earlier entry went away in between, the list has moved up and an entry that
// was there the whole time is skipped. os.ReadFile starts with 512 bytes, about
// ten locks. The kernel returns at most about a page per call, whatever the size
// of the buffer, so a list of more than about 75 locks still needs several calls
// and can still miss an entry.
func readLocks(r io.Reader) (string, error) {
	var b bytes.Buffer
	b.Grow(64 << 10)
	_, err := b.ReadFrom(r)
	return b.String(), err
}
