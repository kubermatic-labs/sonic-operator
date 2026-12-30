// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Migration works on one switch. Every step can be interrupted: run and restore
// take up what an earlier run left.
type Migration struct {
	// Root is prepended to every path. Only tests set it.
	Root string
	// AllowUnsaved permits a running configuration that differs from the saved one.
	AllowUnsaved bool
	// Out gets what is done.
	Out io.Writer
	// Run runs a program and returns its output.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// Sleep waits between two looks at a unit.
	Sleep func(time.Duration)

	// step is called before every change. Tests stop a run there.
	step func(string)
	// locking is called by tests before the lock is taken.
	locking func()
}

// New returns a migration of this switch.
func New(out io.Writer) *Migration {
	return &Migration{Out: out, Run: runProgram, Sleep: time.Sleep}
}

func runProgram(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}

func (m *Migration) p(path string) string { return filepath.Join(m.Root, path) }

func (m *Migration) before(step string) {
	if m.step != nil {
		m.step(step)
	}
}

func (m *Migration) logf(format string, args ...any) { _, _ = fmt.Fprintf(m.Out, format+"\n", args...) }

func (m *Migration) exists(path string) bool {
	_, err := os.Lstat(m.p(path))
	return !errors.Is(err, fs.ErrNotExist)
}

// lock keeps the ZTP script and a second migration away. The script holds the
// same lock while it installs.
func (m *Migration) lock() (func(), error) {
	if m.locking != nil {
		m.locking()
	}
	f, err := os.OpenFile(m.p(ztpLock), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", ztpLock, unwrapPath(err))
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("the ZTP script or another migration is running on this switch (%s is locked); wait until it ended", ztpLock)
	}
	return func() { _ = f.Close() }, nil
}

const (
	runHint     = "; run 'sonic-operator-switchlet migrate run' again to go on, or 'sonic-operator-switchlet migrate restore' to go back to the old agent"
	restoreHint = "; run 'sonic-operator-switchlet migrate restore' again to go on"
	ztpNext     = "The switch has no agent now. Next: a new provisioning generation of its Switch and the generated ZTP script (docs/usage/provisioning.md)."
)

// Check reports whether Migrate can start, and changes nothing.
func (m *Migration) Check(ctx context.Context) error {
	st, err := m.load()
	if err != nil {
		return err
	}
	if m.migrated(st) {
		return m.reportMigrated(st)
	}
	if st != nil {
		if err := m.sameInstallation(st); err != nil {
			return err
		}
		switch st.Phase {
		case phaseStopping, phaseRemoving:
			return fmt.Errorf("a migration was interrupted (phase %s in %s)%s", st.Phase, StateFile, runHint)
		default:
			return fmt.Errorf("a restore was interrupted (phase %s in %s)%s", st.Phase, StateFile, restoreHint)
		}
	}
	if problems := m.problems(ctx); len(problems) > 0 {
		return refusal(problems)
	}
	if err := m.savedProblem(ctx); err != nil {
		return refusal([]string{err.Error()})
	}
	m.logf("This switch can be migrated from sonic-operator-agent %s.", FromVersion)
	if serial := m.serial(); serial != "" {
		m.logf("Serial number of the old agent: %s", serial)
	}
	if mac, err := os.ReadFile(m.p("/sys/class/net/eth0/address")); err == nil {
		m.logf("MAC address of eth0: %s (spec.macAddress of its Switch must be the same)", strings.TrimSpace(string(mac)))
	}
	return nil
}

func refusal(problems []string) error {
	return fmt.Errorf("refused, nothing was changed:\n  - %s", strings.Join(problems, "\n  - "))
}

// Migrate archives the old agent and takes it off the switch.
func (m *Migration) Migrate(ctx context.Context) error {
	st, err := m.load()
	if err != nil {
		return err
	}
	if m.migrated(st) {
		return m.reportMigrated(st)
	}
	if st != nil {
		if err := m.sameInstallation(st); err != nil {
			return err
		}
	}
	if st != nil && (st.Phase == phaseRestoring || st.Phase == phaseRestored) {
		return fmt.Errorf("a restore was interrupted (phase %s in %s)%s", st.Phase, StateFile, restoreHint)
	}
	if st == nil && !m.exists(ztpDir) {
		// Without the directory there is no lock to take.
		if problems := m.problems(ctx); len(problems) > 0 {
			return refusal(problems)
		}
		return refusal([]string{ztpDir + " does not exist: there is no agent installed by the ZTP script of " + FromVersion + " on this switch"})
	}
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.settled(st); err != nil {
		return err
	}
	if st == nil || st.Phase == phaseStopping {
		if st, err = m.archive(ctx, st); err != nil {
			return err
		}
	}
	if st.Phase == phaseRemoving {
		if err := m.remove(ctx, st); err != nil {
			return fmt.Errorf("the migration stopped: %w%s", err, runHint)
		}
	}
	m.logf("The files of the old agent are in %s.", archiveDir)
	return m.reportMigrated(st)
}

// archive stops the old agent and copies its files. Nothing of it is changed,
// except that its units are stopped and disabled.
func (m *Migration) archive(ctx context.Context, st *state) (*state, error) {
	// Also when a run is taken up: the switch may have rebooted or been changed
	// since.
	problems := m.problems(ctx)
	if len(problems) == 0 {
		if err := m.savedProblem(ctx); err != nil {
			problems = []string{err.Error()}
		}
	}
	if st == nil {
		if len(problems) > 0 {
			return nil, refusal(problems)
		}
		units, err := m.unitStates(ctx)
		if err != nil {
			return nil, refusal([]string{err.Error()})
		}
		st = &state{Phase: phaseStopping, Units: units, Image: m.image()}
		if st.Installation, err = m.markInstallation(); err != nil {
			return nil, err
		}
		if err := m.save(st); err != nil {
			return nil, err
		}
	} else if len(problems) > 0 {
		// The interrupted run may have left the agent and the watchdog stopped in
		// the middle of a change.
		return nil, m.abandon(ctx, st, problems)
	}
	m.logf("Stopping the old agent and its rollback watchdog.")
	// Once more after each stop: a change may have begun in between, and the
	// agent or the watchdog has to finish it. So the watchdog goes last.
	for _, units := range [][]string{{supervisorUnit, agentUnit}, {recoveryTimer}} {
		if err := m.stop(ctx, units); err != nil {
			return nil, m.abandon(ctx, st, []string{err.Error()})
		}
		if problems := m.busy(ctx); len(problems) > 0 {
			return nil, m.abandon(ctx, st, problems)
		}
	}
	// Before the first file is removed: a reboot from here on starts nothing.
	if err := m.disable(ctx, []string{supervisorUnit, agentUnit, recoveryTimer}); err != nil {
		return nil, m.abandon(ctx, st, []string{err.Error()})
	}
	m.logf("Archiving its files in %s.", archiveDir)
	entries, err := m.copyToArchive()
	if err != nil {
		return nil, fmt.Errorf("the migration stopped, and the old agent is stopped too: %w%s", err, runHint)
	}
	st.Phase, st.Entries = phaseRemoving, entries
	if err := m.save(st); err != nil {
		return nil, fmt.Errorf("the migration stopped, and the old agent is stopped too: %w%s", err, runHint)
	}
	return st, nil
}

// abandon starts the old agent again after a refusal in phaseStopping, in which
// all its files are where they were, and forgets the migration.
func (m *Migration) abandon(ctx context.Context, st *state, problems []string) error {
	reason := strings.Join(problems, "\n  - ")
	if err := m.startRecorded(ctx, st); err != nil {
		return fmt.Errorf("refused, but the old agent could not be started again: %w%s. The migration was refused because of:\n  - %s", err, runHint, reason)
	}
	if err := m.clean(); err != nil {
		return fmt.Errorf("refused, and the old agent runs again, but: %w%s. The migration was refused because of:\n  - %s", err, runHint, reason)
	}
	return fmt.Errorf("refused, the old agent runs again and its files are unchanged:\n  - %s", reason)
}

func (m *Migration) copyToArchive() ([]entry, error) {
	if err := m.removeArchive(); err != nil {
		return nil, err
	}
	var all []entry
	for _, i := range items {
		entries, err := m.capture("", i.path)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			continue
		}
		if err := os.MkdirAll(m.p(archiveDir+filepath.Dir(i.path)), 0o700); err != nil {
			return nil, fmt.Errorf("cannot create %s: %w", archiveDir, unwrapPath(err))
		}
		if err := m.copyTree(entries, "", archiveDir); err != nil {
			return nil, err
		}
		all = append(all, entries...)
	}
	// Also the directories above the items.
	syncAll()
	return all, m.verifyArchive(all)
}

// verifyArchive checks that the archive still is what the manifest says.
func (m *Migration) verifyArchive(entries []entry) error {
	for _, i := range items {
		have, err := m.capture(archiveDir, i.path)
		if err != nil {
			return err
		}
		if !slices.Equal(have, ofItem(entries, i.path)) {
			return fmt.Errorf("the archived copy of %s in %s is not what was archived: it was changed or is damaged. Nothing else was changed", i.path, archiveDir)
		}
	}
	return nil
}

func ofItem(entries []entry, path string) []entry {
	var out []entry
	for _, e := range entries {
		if under(e.Path, path) {
			out = append(out, e)
		}
	}
	return out
}

// remove takes the archived files off the switch.
func (m *Migration) remove(ctx context.Context, st *state) error {
	if err := m.verifyArchive(st.Entries); err != nil {
		return err
	}
	if err := m.stopped(ctx); err != nil {
		return err
	}
	// The ZTP script may replace a file only if this record names it.
	// The binary printed the version of the old release; a host profile that the
	// old script did not write is the operator's.
	written, err := os.ReadFile(m.p(archiveDir + ztpRecord))
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", archiveDir+ztpRecord, unwrapPath(err))
	}
	var record strings.Builder
	for _, e := range st.Entries {
		line := e.SHA256 + "  " + e.Path
		if e.Path == recoveryBinary || e.Path == hostProfile && slices.Contains(strings.Split(string(written), "\n"), line) {
			record.WriteString(line + "\n")
		}
	}
	// All are looked at before the first is removed.
	var gone [][]entry
	for _, i := range items {
		have, err := m.capture("", i.path)
		if err != nil {
			return err
		}
		own := ofItem(st.Entries, i.path)
		if i.path == ztpRecord {
			if data, err := os.ReadFile(m.p(ztpRecord)); err == nil && string(data) == record.String() {
				continue
			}
		}
		for _, e := range have {
			if !slices.Contains(own, e) {
				return fmt.Errorf("%s changed after it was archived; it is left alone. If the change is not needed, remove the file", e.Path)
			}
		}
		if i.keep && len(have) != len(own) {
			return fmt.Errorf("%s disappeared after it was archived; it is needed on this switch", i.path)
		}
		if !i.keep {
			gone = append(gone, have)
		}
	}
	// Before the journals go, which tell the ZTP script the same.
	if err := m.writeMarker(st); err != nil {
		return err
	}
	m.logf("Removing the old agent.")
	if own := ofItem(st.Entries, ztpRecord); len(own) == 1 {
		if err := m.writeFile(ztpRecord, []byte(record.String()), own[0].Mode.Perm()); err != nil {
			return err
		}
	}
	for _, have := range gone {
		if err := m.removeTree(have); err != nil {
			return err
		}
	}
	if err := m.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	st.Phase = phaseMigrated
	return m.save(st)
}

// Restore puts the old agent back.
func (m *Migration) Restore(ctx context.Context) error {
	st, err := m.load()
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("there is nothing to restore: no migration was started on this switch (%s does not exist)", StateFile)
	}
	if err := m.sameInstallation(st); err != nil {
		return err
	}
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.settled(st); err != nil {
		return err
	}
	if st.Phase == phaseRemoving || st.Phase == phaseMigrated || st.Phase == phaseRestoring {
		if err := m.putBack(ctx, st); err != nil {
			return err
		}
	}
	// Before the first unit starts: from then on the journals are the agent's
	// again, and a repeated restore must not put back the archived ones.
	if st.Phase != phaseRestored {
		st.Phase = phaseRestored
		if err := m.save(st); err != nil {
			return err
		}
	}
	m.logf("Starting the old agent.")
	if err := m.startRecorded(ctx, st); err != nil {
		return fmt.Errorf("the restore stopped: %w%s", err, restoreHint)
	}
	if err := m.clean(); err != nil {
		return fmt.Errorf("the old agent runs again, but: %w%s", err, restoreHint)
	}
	m.logf("The old agent and its files are back as they were. CONFIG_DB and config_db.json are what they are now; the migration did not write them. If the provisioning generation of its Switch was raised since, its certificate is revoked: " +
		"it keeps the configuration and its rollback watchdog, but gets no changes until the switch is migrated and enrolls again.")
	return nil
}

func (m *Migration) putBack(ctx context.Context, st *state) error {
	if err := m.verifyArchive(st.Entries); err != nil {
		return err
	}
	switch {
	case st.Phase == phaseRemoving:
		if err := m.stopped(ctx); err != nil {
			return err
		}
	case st.Phase == phaseMigrated || m.exists(unitDir+switchletUnit):
		// A switchlet may have been installed since. It must not have enrolled.
		if err := m.stopNew(ctx); err != nil {
			if st.Phase == phaseRestoring {
				// It enrolled after a restore was interrupted before it changed a
				// file: the unit of the switchlet is the last thing that goes
				// before the first file of the old agent comes back.
				st.Phase = phaseMigrated
				err = errors.Join(err, m.save(st))
			}
			return err
		}
	}
	if st.Phase != phaseRestoring {
		st.Phase = phaseRestoring
		if err := m.save(st); err != nil {
			return err
		}
	}
	m.logf("Putting back the files of the old agent.")
	if err := m.putBackFiles(ctx, st); err != nil {
		return fmt.Errorf("the restore stopped: %w%s", err, restoreHint)
	}
	return nil
}

func (m *Migration) putBackFiles(ctx context.Context, st *state) error {
	if err := m.disable(ctx, []string{switchletUnit, supervisorUnit, agentUnit, recoveryTimer}); err != nil {
		return err
	}
	// What a ZTP script that was interrupted was about to install.
	for _, path := range slices.Concat(newNames, itemPaths()) {
		if err := os.Remove(m.p(path + ztpTempSuffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot remove %s: %w", path+ztpTempSuffix, unwrapPath(err))
		}
	}
	// The unit of the switchlet goes last: as long as it is there, a repeated
	// restore checks again that the switchlet has not enrolled.
	for _, path := range []string{switchletBinary, switchletPolicy, unitDir + switchletUnit + ".d", unitDir + switchletUnit} {
		have, err := m.capture("", path)
		if err != nil {
			return err
		}
		if err := m.removeTree(have); err != nil {
			return err
		}
	}
	for _, i := range items {
		have, err := m.capture("", i.path)
		if err != nil {
			return err
		}
		own := ofItem(st.Entries, i.path)
		if slices.Equal(have, own) {
			continue
		}
		// A file is replaced in one step: the watchdog binary must be there at
		// every boot.
		if len(own) != 1 || len(have) != 1 || !own[0].Mode.IsRegular() || !have[0].Mode.IsRegular() {
			if err := m.removeTree(have); err != nil {
				return err
			}
		}
		if len(own) == 0 {
			continue
		}
		if err := m.makeParent(i.path); err != nil {
			return err
		}
		if err := m.copyTree(own, archiveDir, ""); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(m.p(i.path))); err != nil {
			return err
		}
		if have, err = m.capture("", i.path); err != nil {
			return err
		}
		if !slices.Equal(have, own) {
			return fmt.Errorf("%s is not what was archived after it was put back", i.path)
		}
	}
	// The transaction journal is back and says the same.
	if err := os.Remove(m.p(MarkerFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot remove %s: %w", MarkerFile, unwrapPath(err))
	}
	if err := syncDir(m.p(filepath.Dir(MarkerFile))); err != nil {
		return err
	}
	return m.systemctl(ctx, "daemon-reload")
}
