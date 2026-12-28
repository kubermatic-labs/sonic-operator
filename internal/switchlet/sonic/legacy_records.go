// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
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
	"strconv"
	"strings"
	"syscall"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
)

// Earlier releases kept a record of every authoritative VLAN
// (vlan-<id>.json) and of the last port breakout (breakout.json) in two
// directories. Nothing writes these records any more. A record that is still
// there means that the switch was not installed again since, so it is respected:
// an unfinished one stops every write, and a finished one of a VLAN keeps the
// switchlet off that VLAN.
const (
	legacyBreakoutFile = "breakout.json"
	legacyRecordLimit  = 16 << 20
	legacyRecordHint   = "This release cannot finish it. Install the switch again, see \"Reinstall a switch\" in docs/usage/provisioning.md"
)

// ConfigureLegacyRecords sets the directories the records of earlier releases
// are looked for in; an empty one is not looked at. It creates nothing: a
// directory that does not exist holds no record.
func (m *SonicBackend) ConfigureLegacyRecords(vlanDir, breakoutDir string) error {
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	for _, dir := range []*string{&vlanDir, &breakoutDir} {
		if *dir == "" {
			continue
		}
		if !filepath.IsAbs(*dir) {
			return fmt.Errorf("the journal directory %q of an earlier release must be an absolute path", *dir)
		}
		*dir = filepath.Clean(*dir)
		if *dir == m.networkJournalDir {
			return fmt.Errorf("VLAN, breakout and network journals require separate directories")
		}
	}
	if vlanDir != "" && vlanDir == breakoutDir {
		return fmt.Errorf("VLAN, breakout and network journals require separate directories")
	}
	m.legacyVLANDir, m.legacyBreakoutDir = vlanDir, breakoutDir
	return nil
}

// checkLegacyRecords refuses while a record of an earlier release is unfinished
// (artifactstate.ErrForeignPending) or cannot be read.
func (m *SonicBackend) checkLegacyRecords() error {
	vlans, err := readLegacyRecords(m.legacyVLANDir)
	if err != nil {
		return err
	}
	for name, pending := range vlans {
		if _, ok := legacyVLANID(name); !ok {
			return fmt.Errorf("%s is not a VLAN record of an earlier release; inspect it before writes", filepath.Join(m.legacyVLANDir, name))
		}
		if pending {
			return unfinishedLegacyRecord(m.legacyVLANDir, name)
		}
	}
	breakouts, err := readLegacyRecords(m.legacyBreakoutDir)
	if err != nil {
		return err
	}
	for name, pending := range breakouts {
		if name != legacyBreakoutFile {
			return fmt.Errorf("%s is not a breakout record of an earlier release; inspect it before writes", filepath.Join(m.legacyBreakoutDir, name))
		}
		if pending {
			return unfinishedLegacyRecord(m.legacyBreakoutDir, name)
		}
	}
	return nil
}

func unfinishedLegacyRecord(dir, name string) error {
	return fmt.Errorf("%w: %s is an unfinished change of an earlier release. %s", artifactstate.ErrForeignPending, filepath.Join(dir, name), legacyRecordHint)
}

// checkLegacyVLAN refuses the VLAN id if a record of an earlier release holds it.
func (m *SonicBackend) checkLegacyVLAN(id uint32) error {
	records, err := readLegacyRecords(m.legacyVLANDir)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("vlan-%d.json", id)
	if _, held := records[name]; held {
		return fmt.Errorf("%w: Vlan%d is held by the record %s of an earlier release. %s", errLegacyVLAN, id, filepath.Join(m.legacyVLANDir, name), legacyRecordHint)
	}
	return nil
}

var errLegacyVLAN = errors.New("VLAN has authoritative ownership")

func legacyVLANID(name string) (uint32, bool) {
	id, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, "vlan-"), ".json"), 10, 32)
	if err != nil || id < 1 || id > 4094 || fmt.Sprintf("vlan-%d.json", id) != name {
		return 0, false
	}
	return uint32(id), true
}

// readLegacyRecords returns the records (*.json) in dir and whether each is
// unfinished. Anything it cannot read or judge is an error.
func readLegacyRecords(dir string) (map[string]bool, error) {
	if dir == "" {
		return nil, nil
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("journal of an earlier release: %w", err)
	}
	if err := vlanAuthoritySecure(info, true); err != nil {
		return nil, fmt.Errorf("journal %s of an earlier release: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("journal of an earlier release: %w", err)
	}
	defer func() { _ = root.Close() }()
	d, err := root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("journal %s of an earlier release: %w", dir, err)
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return nil, fmt.Errorf("journal %s of an earlier release: %w", dir, err)
	}
	records := map[string]bool{}
	for _, entry := range entries {
		// Besides the records, there are only the lock and a temporary file of
		// an interrupted write, which never replaced its record.
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		pending, err := readLegacyRecord(root, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("record %s of an earlier release cannot be read, inspect it before writes: %w", filepath.Join(dir, entry.Name()), err)
		}
		records[entry.Name()] = pending
	}
	return records, nil
}

// readLegacyRecord reports whether the record is unfinished: a VLAN record then
// has the object "pending", a breakout record has it set to true.
func readLegacyRecord(root *os.Root, name string) (bool, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if err := vlanAuthoritySecure(info, false); err != nil {
		return false, err
	}
	data, err := io.ReadAll(io.LimitReader(f, legacyRecordLimit+1))
	if err != nil {
		return false, err
	}
	if len(data) > legacyRecordLimit {
		return false, fmt.Errorf("larger than %d bytes", legacyRecordLimit)
	}
	var record struct {
		Checksum string          `json:"checksum"`
		Version  int             `json:"version"`
		Pending  json.RawMessage `json:"pending"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return false, err
	}
	// The checksum is the first field, and covers the record without it.
	bound := bytes.Replace(data, []byte(`{"checksum":"`+record.Checksum+`"`), []byte(`{"checksum":""`), 1)
	if record.Version < 1 || record.Checksum == "" || record.Checksum != vlanChangeHash(bound) {
		return false, fmt.Errorf("its checksum or version does not match")
	}
	switch p := bytes.TrimSpace(record.Pending); {
	case len(p) == 0, bytes.Equal(p, []byte("null")), bytes.Equal(p, []byte("false")):
		return false, nil
	default:
		return true, nil
	}
}
