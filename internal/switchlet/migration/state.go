// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// phase is how far a migration got. It is written before the step it names
// begins, so an interrupted run is continued, or restored, from it.
type phase string

const (
	// phaseStopping: the units are being stopped and the archive is being
	// written. Every file of the old agent is where it was.
	phaseStopping phase = "Stopping"
	// phaseRemoving: the archive is complete and verified; the originals are
	// being removed.
	phaseRemoving phase = "Removing"
	// phaseMigrated: the old agent is gone. The only phase in which the ZTP script
	// installs the switchlet.
	phaseMigrated phase = "Migrated"
	// phaseRestoring: the archive is being put back.
	phaseRestoring phase = "Restoring"
	// phaseRestored: every file of the old agent is back. Its units are being
	// started and the archive is being removed.
	phaseRestored phase = "Restored"
)

const stateVersion = 1

// unitState is what a unit was before the migration.
type unitState struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Active  bool   `json:"active"`
}

type state struct {
	Version int   `json:"version"`
	Phase   phase `json:"phase"`
	// Installation is the content of installationFile, and Image the name of the
	// SONiC image, where the migration was started.
	Installation string      `json:"installation"`
	Image        string      `json:"image"`
	Units        []unitState `json:"units"`
	// Entries is the archive's manifest, from phaseRemoving on.
	Entries []entry `json:"entries,omitempty"`
}

// load reads the state. Without a migration it is nil.
func (m *Migration) load() (*state, error) {
	const manual = ". Do not run the ZTP script and do not delete the directory: it may hold the only copy of the old agent's files. Compare its archive directory with the switch by hand, or reinstall SONiC through ONIE"
	info, err := os.Lstat(m.p(StateDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", StateDir, unwrapPath(err))
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is not a private directory%s", StateDir, manual)
	}
	data, err := m.readPrivate(StateFile)
	if err != nil {
		return nil, fmt.Errorf("the state of the migration is unknown: %w%s", err, manual)
	}
	if data == nil {
		// Only a run that stopped before its first or after its last step leaves
		// the directory without a state, and then it holds nothing else.
		entries, err := os.ReadDir(m.p(StateDir))
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", StateDir, unwrapPath(err))
		}
		for _, e := range entries {
			if e.Name() != filepath.Base(StateFile)+tempSuffix {
				return nil, fmt.Errorf("%s holds %s but no %s, so how far the migration got is unknown%s", StateDir, e.Name(), filepath.Base(StateFile), manual)
			}
		}
		return nil, nil
	}
	var st state
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&st); err != nil || d.More() || st.Version != stateVersion || len(st.Units) == 0 {
		return nil, fmt.Errorf("%s is not a state this version knows%s", StateFile, manual)
	}
	switch st.Phase {
	case phaseStopping, phaseRestored:
	case phaseRemoving, phaseMigrated, phaseRestoring:
		if len(st.Entries) == 0 {
			return nil, fmt.Errorf("%s has phase %s but no list of the archived files%s", StateFile, st.Phase, manual)
		}
	default:
		return nil, fmt.Errorf("%s has the unknown phase %q%s", StateFile, st.Phase, manual)
	}
	return &st, nil
}

// settled is called with the lock held and before anything is done in the phase
// of st. It makes sure that st, read before the lock was taken, is still the
// state, and that a power loss cannot take it back: the run that wrote it may
// have been killed before it synced the directories.
func (m *Migration) settled(st *state) error {
	now, err := m.load()
	if err != nil {
		return err
	}
	if (now == nil) != (st == nil) || now != nil && now.Phase != st.Phase {
		return errors.New("another run of the migration ended just now, and this one changed nothing; run 'sonic-operator-switchlet migrate check' to see where it is")
	}
	if now == nil {
		return nil
	}
	return errors.Join(syncDir(m.p(StateDir)), syncDir(m.p(filepath.Dir(StateDir))))
}

func (m *Migration) save(st *state) error {
	if err := os.Mkdir(m.p(StateDir), 0o700); err == nil {
		if err := syncDir(m.p(filepath.Dir(StateDir))); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("cannot create %s: %w", StateDir, unwrapPath(err))
	}
	st.Version = stateVersion
	data, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	return m.writeFile(StateFile, append(data, '\n'), 0o600)
}

// clean removes the archive and the state, in this order: an archive without a
// state is refused by load.
func (m *Migration) clean() error {
	if err := m.removeArchive(); err != nil {
		return err
	}
	m.before("remove " + StateFile)
	// installationFile goes last: a state without it belongs to another image.
	for _, path := range []string{StateFile + tempSuffix, StateFile, StateDir, installationFile} {
		if err := os.Remove(m.p(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot remove %s: %w", path, unwrapPath(err))
		}
	}
	return syncDir(m.p(filepath.Dir(StateDir)))
}

func (m *Migration) removeArchive() error {
	m.before("remove " + archiveDir)
	if err := os.RemoveAll(m.p(archiveDir)); err != nil {
		return fmt.Errorf("cannot remove %s: %w", archiveDir, unwrapPath(err))
	}
	return syncDir(m.p(StateDir))
}
