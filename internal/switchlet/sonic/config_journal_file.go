// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"golang.org/x/sys/unix"
)

func vlanAuthorityDigestValid(d string) bool {
	decoded, err := hex.DecodeString(d)
	return err == nil && len(decoded) == sha256.Size && d == strings.ToLower(d)
}

// initJournalDir creates the private directory dir of a journal, with its
// lock file, durably, or checks the one that is there.
func initJournalDir(dir string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("a journal requires root")
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if err := vlanAuthoritySecure(info, true); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil {
		return err
	}
	if err := vlanAuthoritySecure(info, false); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return err
	}
	// Persist the directory entry itself as well as its contents.
	parent, err := os.Open(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Sync()
}

func vlanAuthoritySecure(info os.FileInfo, directory bool) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("journal requires private owner-only files and directory")
	}
	if directory && !info.IsDir() || !directory && (!info.Mode().IsRegular() || stat.Nlink != 1) {
		return fmt.Errorf("invalid journal file type or hard link")
	}
	return nil
}

type vlanAuthorityJournal struct {
	artifactDir string
	root        *os.Root
	lock        *os.File
	syncDir     func(*os.File) error
}

func (j *vlanAuthorityJournal) close() {
	_ = unix.Flock(int(j.lock.Fd()), unix.LOCK_UN)
	_ = j.lock.Close()
	_ = j.root.Close()
}

// lockJournalDir locks the journal in dir for this process and every other.
// Opening/locking never creates files, including on snapshot reads.
func (m *SonicBackend) lockJournalDir(ctx context.Context, dir string) (*vlanAuthorityJournal, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if err := vlanAuthoritySecure(info, true); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	f, err := root.OpenFile(".lock", os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	j := &vlanAuthorityJournal{root: root, lock: f, syncDir: m.journalSync, artifactDir: m.artifactStateDir}
	info, err = f.Stat()
	if err == nil {
		err = vlanAuthoritySecure(info, false)
	}
	if err != nil {
		j.close()
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			j.close()
			return nil, err
		}
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			// A previous rename/unlink may be visible despite a failed fsync.
			// Establish durability before trusting either records OR their absence,
			// including after restart. Never recover from visibility alone.
			if err := j.sync(); err != nil {
				j.close()
				return nil, fmt.Errorf("journal directory durability uncertain: %w", err)
			}
			return j, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			j.close()
			return nil, err
		}
		if err := txn.Backoff(ctx, 10*time.Millisecond); err != nil {
			j.close()
			return nil, err
		}
	}
}

func (j *vlanAuthorityJournal) sync() error {
	d, err := j.root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if j.syncDir != nil {
		return j.syncDir(d)
	}
	return d.Sync()
}
