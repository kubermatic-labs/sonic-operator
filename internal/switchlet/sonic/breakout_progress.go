// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// breakoutProgressFile is in the transaction journal directory. It holds what
// a rollback must know and the transaction's snapshot, which never changes
// after it was taken, cannot hold.
const (
	breakoutProgressFile    = "breakout-progress.json"
	breakoutProgressVersion = 1
	breakoutProgressLimit   = 64 << 10
)

// breakoutProgress is written durably before the write to CONFIG_DB it
// describes.
type breakoutProgress struct {
	Version int `json:"version"`
	// Snapshot is the ID of the restore point it belongs to.
	Snapshot string `json:"snapshot"`
	// Started: the apply may have written to CONFIG_DB. The snapshot stores
	// the file without it, and then there is nothing to undo.
	Started bool `json:"started"`
	// BootID and OIDs are the SAI OIDs of the ports the rollback deletes, and
	// the boot they are from. SONiC forgets the OID of a port when it removes
	// the port, so a rollback that continues after a restart finds them only
	// here. OIDs of another boot say nothing.
	BootID string            `json:"bootID,omitempty"`
	OIDs   map[string]string `json:"oids,omitempty"`
}

type breakoutProgressStore struct{ dir string }

func (s breakoutProgressStore) path() string { return filepath.Join(s.dir, breakoutProgressFile) }

// load returns the progress of the restore point id. If the file is
// missing or of another transaction, the record is lost: the snapshot wrote
// one. The progress then has no Snapshot. A file that cannot be read or
// understood is an error: it may say that ports were changed.
func (s breakoutProgressStore) load(id string) (breakoutProgress, error) {
	var empty breakoutProgress
	p, err := s.read()
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, fmt.Errorf("the record of how far the breakout got (%s) cannot be read, so it is not known which ports are to be put back: %w; nothing was changed. Compare PORT, BREAKOUT_CFG and the default rows of the ports (CABLE_LENGTH, PORT_QOS_MAP, QUEUE, PFC_WD and the BUFFER tables) in CONFIG_DB with /etc/sonic/config_db.json, put the saved rows of the parent port and its children back by hand if they differ, then remove the file; the rollback is retried", s.path(), err)
	}
	if p.Snapshot != id {
		return empty, nil
	}
	return p, nil
}

func (s breakoutProgressStore) read() (breakoutProgress, error) {
	var p breakoutProgress
	f, err := os.OpenFile(s.path(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return p, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return p, err
	}
	if err := vlanAuthoritySecure(info, false); err != nil {
		return p, err
	}
	data, err := io.ReadAll(io.LimitReader(f, breakoutProgressLimit+1))
	if err != nil {
		return p, err
	}
	if len(data) > breakoutProgressLimit {
		return p, fmt.Errorf("the file is too large")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, fmt.Errorf("the file is invalid: %w", err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) || p.Version != breakoutProgressVersion || p.Snapshot == "" {
		return p, fmt.Errorf("the file is invalid or of another version")
	}
	return p, nil
}

// store writes p durably: a synced temporary file, a rename, and a sync of the
// directory.
func (s breakoutProgressStore) store(p breakoutProgress) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := s.path() + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path()); err != nil {
		return err
	}
	return s.sync()
}

// remove deletes the file durably.
func (s breakoutProgressStore) remove() error {
	if err := os.Remove(s.path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.sync()
}

func (s breakoutProgressStore) sync() error {
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
