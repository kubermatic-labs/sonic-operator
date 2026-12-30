// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// maxJournal bounds what is read of one journal.
const maxJournal = 32 << 20

// readPrivate reads a journal. A missing one is nil.
func (m *Migration) readPrivate(path string) ([]byte, error) {
	f, err := os.OpenFile(m.p(path), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, unwrapPath(err))
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, unwrapPath(err))
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxJournal {
		return nil, fmt.Errorf("%s is not a private regular file of a journal's size", path)
	}
	data := make([]byte, info.Size())
	if n, err := f.ReadAt(data, 0); n != len(data) {
		return nil, fmt.Errorf("cannot read %s: %w", path, unwrapPath(err))
	}
	return data, nil
}

// unwrapPath drops the path that an os error repeats.
func unwrapPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

var (
	transactionHead = regexp.MustCompile(`^\{"version":1,"checksum":"([0-9a-f]{64})"[,}]`)
	networkHead     = regexp.MustCompile(`^\{"checksum":"([0-9a-f]{64})","version":1[,}]`)
)

// verifyChecksum checks a journal of the old release that carries the SHA-256 of
// itself with an empty checksum. head matches the start of the file, which the
// old release wrote with a fixed field order, and its version.
func verifyChecksum(data []byte, head *regexp.Regexp) error {
	at := head.FindSubmatchIndex(data)
	if at == nil {
		return errors.New("it is not a journal of version 1")
	}
	sum := sha256.New()
	_, _ = sum.Write(data[:at[2]])
	_, _ = sum.Write(data[at[3]:])
	if hex.EncodeToString(sum.Sum(nil)) != string(data[at[2]:at[3]]) {
		return errors.New("its checksum is wrong")
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// openWork lists what the old agent has not finished: transactions, rollbacks,
// restarts and upgrades. A journal that cannot be read is in the list too. It
// also runs on the journals of a switchlet that has not enrolled yet, whose
// format is the same.
func (m *Migration) openWork() []string {
	var out []string
	add := func(err error) {
		if err != nil {
			out = append(out, err.Error())
		}
	}
	add(m.openTransaction())
	add(m.openNetworkWrite())
	add(m.openHostChange())
	for _, dir := range []string{vlanJournal, breakoutJournal} {
		add(m.onlyLock(dir))
	}
	add(m.openUpgrade())
	return out
}

const unreadable = "; what it was doing is unknown. Nothing can be done about it by hand: reinstall SONiC through ONIE instead"

func (m *Migration) openTransaction() error {
	path := transactionJournal + "/journal.json"
	data, err := m.readPrivate(path)
	if err != nil {
		return fmt.Errorf("%w%s", err, unreadable)
	}
	if data == nil {
		return nil // The agent has applied nothing yet.
	}
	var j struct {
		Entry *struct {
			Phase      string `json:"phase"`
			Reason     string `json:"reason"`
			Generation struct {
				Number int64 `json:"number"`
			} `json:"generation"`
		} `json:"entry"`
	}
	if err := verifyChecksum(data, transactionHead); err != nil {
		return fmt.Errorf("the transaction journal %s cannot be trusted: %w%s", path, err, unreadable)
	}
	if err := json.Unmarshal(data, &j); err != nil {
		return fmt.Errorf("the transaction journal %s is not valid JSON%s", path, unreadable)
	}
	if e := j.Entry; e != nil {
		what := "is not confirmed yet"
		if e.Phase == "RollingBack" {
			what = "is being rolled back"
			if e.Reason != "" {
				what += " (" + e.Reason + ")"
			}
		}
		return fmt.Errorf("generation %d of the SwitchConfig %s (phase %s in %s): it is confirmed or rolled back within a few minutes, wait and run this again; "+
			"if it stays, see journalctl -u %s -u %s", e.Generation.Number, what, e.Phase, path, agentUnit, recoveryUnit)
	}
	return nil
}

func (m *Migration) openNetworkWrite() error {
	entries, err := os.ReadDir(m.p(networkJournal))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot read %s: %w%s", networkJournal, unwrapPath(err), unreadable)
	}
	for _, e := range entries {
		if !slices.Contains([]string{".lock", "network.json", "network.json.tmp", "relay-runtime"}, e.Name()) {
			return fmt.Errorf("%s/%s is not from a switchlet installed by ZTP%s", networkJournal, e.Name(), unreadable)
		}
	}
	path := networkJournal + "/network.json"
	data, err := m.readPrivate(path)
	if err != nil {
		return fmt.Errorf("%w%s", err, unreadable)
	}
	if data == nil {
		return nil
	}
	if err := verifyChecksum(data, networkHead); err != nil {
		return fmt.Errorf("the network journal %s cannot be trusted: %w%s", path, err, unreadable)
	}
	var j struct {
		Records map[string]*struct {
			Pending json.RawMessage `json:"pending"`
		} `json:"records"`
	}
	if err := json.Unmarshal(data, &j); err != nil || j.Records == nil {
		return fmt.Errorf("the network journal %s has no records%s", path, unreadable)
	}
	var pending []string
	for id, r := range j.Records {
		if r == nil || !isNull(r.Pending) {
			pending = append(pending, id)
		}
	}
	if len(pending) > 0 {
		slices.Sort(pending)
		return fmt.Errorf("the write of %s is not finished (pending in %s): the agent finishes it or rolls it back, wait and run this again; if it stays, see journalctl -u %s",
			strings.Join(pending, ", "), path, agentUnit)
	}
	return nil
}

func (m *Migration) openHostChange() error {
	path := hostJournal + "/host.json"
	data, err := m.readPrivate(path)
	if err != nil {
		return fmt.Errorf("%w%s", err, unreadable)
	}
	if data != nil {
		var j map[string]json.RawMessage
		if err := json.Unmarshal(data, &j); err != nil || j == nil {
			return fmt.Errorf("the host journal %s is not valid JSON%s", path, unreadable)
		}
		if !isNull(j["pending"]) {
			return fmt.Errorf("a change of the management settings is not confirmed or rolled back yet (pending in %s): wait and run this again; if it stays, see journalctl -u %s", path, recoveryUnit)
		}
	}
	owed := hostJournal + "/native-runtime/snmp.restore-restart.json"
	if _, err := os.Lstat(m.p(owed)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("a rollback of the SNMP settings still has to restart snmp (%s): wait and run this again; if it stays, see journalctl -u %s", owed, recoveryUnit)
	}
	return nil
}

// onlyLock refuses a journal of an operation that a switchlet installed by ZTP
// does not have: authoritative VLANs and breakouts of push delivery.
func (m *Migration) onlyLock(dir string) error {
	entries, err := os.ReadDir(m.p(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot read %s: %w%s", dir, unwrapPath(err), unreadable)
	}
	for _, e := range entries {
		if e.Name() != ".lock" {
			return fmt.Errorf("%s/%s is not from a switchlet installed by ZTP: the switch was managed by push delivery, which this migration does not cover; reinstall SONiC through ONIE instead", dir, e.Name())
		}
	}
	return nil
}

func (m *Migration) openUpgrade() error {
	read := func(name string) (string, error) {
		path := filepath.Join(supervisorState, name)
		data, err := m.readPrivate(path)
		if err != nil {
			return "", fmt.Errorf("%w%s", err, unreadable)
		}
		if data == nil {
			return "", nil
		}
		var j struct {
			Version int    `json:"version"`
			Phase   string `json:"phase"`
		}
		if err := json.Unmarshal(data, &j); err != nil || j.Version != 1 || j.Phase == "" {
			return "", fmt.Errorf("%s is not a journal of the artifact supervisor%s", path, unreadable)
		}
		return j.Phase, nil
	}
	phase, err := read("journal.json")
	if err != nil {
		return err
	}
	switch phase {
	case "", "Confirmed", "RolledBack":
	case "Conflict":
		return fmt.Errorf("the last upgrade of the agent stopped with a conflict (%s/journal.json): somebody else changed its files. Declare a release in the SwitchArtifact of the switch again so that it ends, or reinstall SONiC through ONIE", supervisorState)
	default:
		return fmt.Errorf("an upgrade of the agent is in flight (phase %s in %s/journal.json): wait until it is confirmed or rolled back and run this again; see journalctl -u %s", phase, supervisorState, supervisorUnit)
	}
	phase, err = read("reservation.json")
	if err != nil {
		return err
	}
	if phase != "" && phase != "Idle" {
		return fmt.Errorf("the artifact supervisor holds a reservation (phase %s in %s/reservation.json): wait and run this again; see journalctl -u %s", phase, supervisorState, supervisorUnit)
	}
	return nil
}
