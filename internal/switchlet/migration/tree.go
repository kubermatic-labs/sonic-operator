// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// entry is one file, directory or symbolic link of the archive's manifest.
type entry struct {
	Path string `json:"path"`
	// Mode are the type and permission bits.
	Mode fs.FileMode `json:"mode"`
	UID  uint32      `json:"uid"`
	GID  uint32      `json:"gid"`
	// SHA256 is the digest of a regular file, Link the target of a link.
	SHA256 string `json:"sha256,omitempty"`
	Link   string `json:"link,omitempty"`
}

// Tests replace these: the disk would take most of their time.
var (
	syncFile = (*os.File).Sync
	syncAll  = syscall.Sync
	lchown   = os.Lchown
	statfs   = syscall.Statfs
)

const modeMask = fs.ModeType | fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

func under(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

// capture lists the tree at path, directories before their content. base is where
// the tree lies: the switch's root, or the archive. A missing tree is empty.
func (m *Migration) capture(base, path string) ([]entry, error) {
	var out []entry
	top := m.p(base + path)
	if _, err := os.Lstat(top); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	err := filepath.WalkDir(top, func(file string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(file)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("no owner of %s", file)
		}
		e := entry{Path: path + strings.TrimPrefix(file, top), Mode: info.Mode() & modeMask, UID: stat.Uid, GID: stat.Gid}
		switch {
		case info.IsDir():
		case info.Mode().IsRegular():
			if e.SHA256, err = digest(file); err != nil {
				return err
			}
		case info.Mode()&fs.ModeType == fs.ModeSymlink:
			if e.Link, err = os.Readlink(file); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s is neither a file, a directory nor a link", e.Path)
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	return out, nil
}

func digest(file string) (string, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyTree writes entries from the tree at from to the one at to. A file appears
// under its name only when it is complete. The caller syncs directories that it
// did not create.
func (m *Migration) copyTree(entries []entry, from, to string) error {
	var dirs []string
	for _, e := range entries {
		src, dst := m.p(from+e.Path), m.p(to+e.Path)
		m.before("write " + to + e.Path)
		var err error
		switch {
		case e.Mode.IsDir():
			if err = os.Mkdir(dst, 0o700); errors.Is(err, fs.ErrExist) {
				err = nil
			}
			dirs = append(dirs, dst)
		case e.Mode&fs.ModeSymlink != 0:
			err = os.Symlink(e.Link, dst)
		default:
			err = copyFile(src, dst, e)
		}
		if err == nil && e.Mode&fs.ModeSymlink == 0 {
			err = setOwner(dst, e)
		} else if err == nil {
			err = lchown(dst, int(e.UID), int(e.GID))
		}
		if err != nil {
			return fmt.Errorf("cannot write %s: %w", to+e.Path, unwrapPath(err))
		}
	}
	for _, d := range slices.Backward(dirs) {
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return nil
}

func setOwner(path string, e entry) error {
	if err := lchown(path, int(e.UID), int(e.GID)); err != nil {
		return err
	}
	// After chown, which clears the set-id bits.
	return os.Chmod(path, e.Mode)
}

const tempSuffix = ".sonic-operator-migrate"

func copyFile(src, dst string, e entry) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp := dst + tempSuffix
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if err == nil && hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		err = errors.New("the content changed while it was copied")
	}
	if err == nil {
		err = setOwner(tmp, e)
	}
	if err == nil {
		err = syncFile(out)
	}
	if err = errors.Join(err, out.Close()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// removeTree removes entries, content before its directory. Missing ones are
// skipped.
func (m *Migration) removeTree(entries []entry) error {
	if len(entries) == 0 {
		return nil
	}
	for _, e := range slices.Backward(entries) {
		m.before("remove " + e.Path)
		if err := os.Remove(m.p(e.Path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot remove %s: %w", e.Path, unwrapPath(err))
		}
	}
	return syncDir(filepath.Dir(m.p(entries[0].Path)))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := syncFile(d); err != nil {
		return fmt.Errorf("cannot sync %s: %w", dir, unwrapPath(err))
	}
	return nil
}

// writeFile replaces path atomically and durably.
func (m *Migration) writeFile(path string, data []byte, mode fs.FileMode) error {
	m.before("replace " + path)
	file := m.p(path)
	tmp := file + tempSuffix
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, unwrapPath(err))
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = syncFile(f)
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(tmp, file)
	}
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, unwrapPath(err))
	}
	return syncDir(filepath.Dir(file))
}

// makeParent creates the directory above path if somebody removed it since.
func (m *Migration) makeParent(path string) error {
	dir := filepath.Dir(m.p(path))
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", filepath.Dir(path), unwrapPath(err))
	}
	return syncDir(filepath.Dir(dir))
}
