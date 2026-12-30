// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// otherImage boots another SONiC image: /host is the same, /etc/sonic was copied
// when the image was installed, and nothing else of the operator is there.
func (h *switchHost) otherImage() {
	h.t.Helper()
	for _, pattern := range []string{"/usr/local/sbin/sonic-operator-*", unitDir + "sonic-operator-*", "/etc/sonic-operator*", interfacesDropIns, "/var/lib/sonic-operator*"} {
		found, err := filepath.Glob(h.path(pattern))
		if err != nil {
			h.t.Fatal(err)
		}
		for _, file := range found {
			if err := os.RemoveAll(file); err != nil {
				h.t.Fatal(err)
			}
		}
	}
	h.write("/etc/sonic/sonic_version.yml", "build_version: 'two'\n", 0o644)
	h.enabled, h.active = map[string]bool{}, map[string]bool{}
	h.process()
}

func until(t *testing.T, h *switchHost, want phase) *Migration {
	t.Helper()
	m := h.migration(&bytes.Buffer{})
	f := m.Migrate
	if want == phaseRestoring || want == phaseRestored {
		if err := m.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		f = m.Restore
	}
	for n := 1; h.phase() != want; n++ {
		if interruptAt(t, m, n, f) == "" && h.phase() != want {
			t.Fatalf("never in phase %s", want)
		}
	}
	return m
}

// refused runs f, which has to fail with every one of want and change nothing.
func refused(t *testing.T, h *switchHost, f func(context.Context) error, want ...string) {
	t.Helper()
	before, units, was := h.tree(), h.units(), h.phase()
	h.calls = nil
	err := f(t.Context())
	if err == nil {
		t.Fatalf("not refused, want %q", want)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("want %q: %v", w, err)
		}
	}
	if d := differ(before, h.tree()); len(d) > 0 || h.units() != units || h.phase() != was {
		t.Errorf("changed %s, units %s, phase %s", d, h.units(), h.phase())
	}
	for _, call := range h.calls {
		if f := strings.Fields(call); f[0] == "systemctl" && f[1] != "show" && f[1] != "list-units" {
			t.Errorf("a refusal ran %s", call)
		}
	}
}

func TestAnotherImageInTheMiddle(t *testing.T) {
	for _, p := range []phase{phaseStopping, phaseRemoving, phaseRestoring, phaseRestored} {
		t.Run(string(p), func(t *testing.T) {
			h := newHost(t, true)
			until(t, h, p)
			h.otherImage()
			m := h.migration(&bytes.Buffer{})
			for _, f := range []func(context.Context) error{m.Check, m.Migrate, m.Restore} {
				refused(t, h, f, "SONiC-OS-one", "SONiC-OS-two", "sonic-installer set-default SONiC-OS-one", "ONIE")
			}
		})
	}
	// The same image, installed again: only the file in it tells.
	h := newHost(t, true)
	m := until(t, h, phaseRemoving)
	h.remove(installationFile)
	refused(t, h, m.Migrate, "or SONiC was installed again")
	h.write(installationFile, "other\n", 0o600)
	refused(t, h, m.Restore, "or SONiC was installed again")
}

// After a migration, another image either has no agent, or still the old one.
func TestAnotherImageAfterwards(t *testing.T) {
	for _, stateLeft := range []bool{true, false} {
		h := newHost(t, true)
		m := until(t, h, phaseMigrated)
		out := &bytes.Buffer{}
		m.Out = out
		if !stateLeft {
			h.remove(StateDir)
		}
		h.otherImage()
		for _, f := range []func(context.Context) error{m.Check, m.Migrate} {
			out.Reset()
			if err := f(t.Context()); err != nil || !strings.Contains(out.String(), "a new provisioning generation") {
				t.Errorf("state left %t: %v: %s", stateLeft, err, out)
			}
		}
		h.write(AgentUnitFile, fixture(t, "agent.service"), 0o644)
		h.write(AgentBinary, "agent", 0o755)
		h.enabled[agentUnit], h.active[agentUnit] = true, true
		h.process()
		for _, f := range []func(context.Context) error{m.Check, m.Migrate} {
			refused(t, h, f, "migrated in the SONiC image SONiC-OS-one", "booted another image", "set-default SONiC-OS-one", "systemctl disable --now sonic-operator-agent.service")
		}
	}
}

func TestReportAfterAMigration(t *testing.T) {
	for _, stateLeft := range []bool{true, false} {
		h := newHost(t, true)
		m := until(t, h, phaseMigrated)
		out := &bytes.Buffer{}
		m.Out = out
		if !stateLeft {
			h.remove(StateDir)
		}
		says := func(want, not string) {
			t.Helper()
			for _, f := range []func(context.Context) error{m.Check, m.Migrate} {
				out.Reset()
				if err := f(t.Context()); err != nil || !strings.Contains(out.String(), want) || strings.Contains(out.String(), not) {
					t.Errorf("state left %t: %v: want %q without %q: %s", stateLeft, err, want, not, out)
				}
			}
		}
		says("Next: a new provisioning generation", "Do not raise")
		h.installNew()
		says("has not enrolled yet. Do not raise", "Next: a new provisioning generation")
		h.write(clientFile, certificate, 0o600)
		says("has enrolled with the switchlet", "Next: a new provisioning generation")
		h.write(clientFile, certificate, 0o644)
		refused(t, h, m.Check, "whether the switchlet has enrolled is unknown")
	}
}

// Somebody installs the old agent again in the image of the migration.
func TestOldAgentInstalledAgain(t *testing.T) {
	for _, path := range []string{AgentUnitFile, AgentBinary} {
		for _, installed := range []bool{false, true} {
			h := newHost(t, true)
			m := until(t, h, phaseMigrated)
			if installed {
				h.installNew()
			}
			h.write(path, "x", 0o755)
			for _, f := range []func(context.Context) error{m.Check, m.Migrate, m.Restore} {
				refused(t, h, f, path+" exists", "somebody installed it again")
			}
		}
	}
}

// Somebody starts the old agent or its watchdog while a migration is interrupted.
func TestStartedInTheMiddle(t *testing.T) {
	for _, unit := range []string{agentUnit, supervisorUnit, recoveryTimer, recoveryUnit} {
		h := newHost(t, true)
		m := until(t, h, phaseRemoving)
		h.active[unit] = true
		h.process()
		refused(t, h, m.Migrate, unit+" runs, although the migration stopped it")
		refused(t, h, m.Restore, unit+" runs, although the migration stopped it")
	}
}

// A running pass of the watchdog and the host commands of the agent end by
// themselves; until then nothing is disabled or archived.
func TestWaitsForRunningWork(t *testing.T) {
	const command = "sonic-operator-host-1234.service"
	for name, c := range map[string]struct {
		begin, end func(*switchHost)
		runs       func(*switchHost) bool
		never      string
	}{
		"watchdog": {
			func(h *switchHost) { h.active[recoveryUnit] = true }, func(h *switchHost) { h.active[recoveryUnit] = false },
			func(h *switchHost) bool { return h.active[recoveryUnit] }, "does not end within a minute",
		},
		"host command": {
			func(h *switchHost) {
				h.work = []string{recoveryUnit + " loaded inactive dead x", command + " loaded active running x"}
			},
			func(h *switchHost) { h.work = nil },
			func(h *switchHost) bool { return len(h.work) > 0 }, command + " still runs for the agent",
		},
	} {
		for _, ends := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				h := newHost(t, true)
				before, units := h.tree(), h.units()
				m := h.migration(&bytes.Buffer{})
				slept := 0
				m.Sleep = func(time.Duration) {
					if slept++; slept == 3 && ends {
						c.end(h)
					}
				}
				h.on = func(call string) error {
					if call == "systemctl stop "+recoveryTimer {
						c.begin(h)
					}
					if strings.HasPrefix(call, "systemctl disable") && c.runs(h) {
						t.Errorf("%s while the work runs", call)
					}
					return nil
				}
				err := m.Migrate(t.Context())
				if ends {
					if err != nil || slept != 3 {
						t.Fatalf("%v after %d waits", err, slept)
					}
					migrated(t, h, before)
					return
				}
				if err == nil || !strings.Contains(err.Error(), c.never) || !strings.Contains(err.Error(), "the old agent runs again") {
					t.Fatalf("got %v", err)
				}
				restored(t, h, before, units)
			})
		}
	}
}

// Every archived file, and the directories, are on disk before the state says that
// the originals may go.
func TestArchiveIsDurable(t *testing.T) {
	h := newHost(t, true)
	m := h.migration(&bytes.Buffer{})
	synced, complete := map[string]bool{}, false
	oldFile, oldAll := syncFile, syncAll
	defer func() { syncFile, syncAll = oldFile, oldAll }()
	syncFile = func(f *os.File) error {
		synced[strings.TrimSuffix(strings.TrimPrefix(f.Name(), h.root), tempSuffix)] = true
		return nil
	}
	syncAll = func() { complete = h.has(archiveDir + AgentUnitFile) }
	states := 0
	m.step = func(step string) {
		if step != "replace "+StateFile {
			return
		}
		if states++; states != 2 {
			return
		}
		if !complete {
			t.Error("no sync of the complete archive before the phase Removing")
		}
		files := 0
		for _, i := range items {
			entries, err := m.capture("", i.path)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if files++; !synced[archiveDir+e.Path] {
					t.Errorf("the copy of %s was not synced", e.Path)
				}
			}
		}
		if files < 20 {
			t.Errorf("only %d files", files)
		}
	}
	if err := m.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if states < 3 {
		t.Errorf("%d states", states)
	}
}

func TestChangedWhileCopied(t *testing.T) {
	h := newHost(t, true)
	before := h.tree()
	m := h.migration(&bytes.Buffer{})
	journal := hostJournal + "/host.json"
	m.step = func(step string) {
		if step == "write "+archiveDir+journal {
			h.write(journal, `{"applied":{"a":1}}`, 0o600)
		}
	}
	if err := m.Migrate(t.Context()); err == nil || !strings.Contains(err.Error(), "the content changed while it was copied") {
		t.Fatalf("got %v", err)
	}
	if h.phase() != phaseStopping || !slices.Equal(differ(before, h.tree()), []string{journal}) {
		t.Errorf("phase %s, changed %s", h.phase(), differ(before, h.tree()))
	}
}

func TestCopiesKeepOwnerAndMode(t *testing.T) {
	h := newHost(t, false)
	m := h.migration(nil)
	h.write("/from/dir/file", "x", 0o600)
	if err := os.Symlink("file", h.path("/from/dir/link")); err != nil {
		t.Fatal(err)
	}
	h.mkdir("/to")
	entries, err := m.capture("/from", "/dir")
	if err != nil || len(entries) != 3 {
		t.Fatalf("%v: %v", entries, err)
	}
	type owner struct{ uid, gid int }
	want, have := map[string]owner{}, map[string]owner{}
	for i := range entries {
		entries[i].UID, entries[i].GID = uint32(100+i), uint32(200+i)
		want["/to"+entries[i].Path] = owner{100 + i, 200 + i}
		if entries[i].Path == "/dir/file" {
			entries[i].Mode = 0o640 | os.ModeSetgid
		}
	}
	lchown = func(name string, uid, gid int) error {
		have[strings.TrimSuffix(strings.TrimPrefix(name, h.root), tempSuffix)] = owner{uid, gid}
		// As the kernel does.
		if info, err := os.Lstat(name); err == nil && info.Mode().IsRegular() {
			return os.Chmod(name, info.Mode().Perm())
		}
		return nil
	}
	defer func() { lchown = os.Lchown }()
	if err := m.copyTree(entries, "/from", "/to"); err != nil {
		t.Fatal(err)
	}
	for path, o := range want {
		if have[path] != o {
			t.Errorf("%s belongs to %v, want %v", path, have[path], o)
		}
	}
	if info, err := os.Stat(h.path("/to/dir/file")); err != nil || info.Mode() != 0o640|os.ModeSetgid {
		t.Errorf("mode %v: %v", info.Mode(), err)
	}
}

// systemd forgets the units that went, and knows those that came back before one
// of them is started.
func TestReloadsUnits(t *testing.T) {
	h := newHost(t, true)
	m := h.migration(&bytes.Buffer{})
	reloaded := false
	h.on = func(call string) error {
		if call == "systemctl daemon-reload" {
			reloaded = !h.has(AgentUnitFile) && !h.has(unitDir+recoveryTimer)
		}
		return nil
	}
	if err := m.Migrate(t.Context()); err != nil || !reloaded {
		t.Errorf("%v: reloaded after the removal: %t", err, reloaded)
	}
	h.installNew()
	reloaded = false
	h.on = func(call string) error {
		if call == "systemctl daemon-reload" {
			reloaded = h.has(AgentUnitFile) && !h.has(unitDir+switchletUnit)
		}
		if strings.HasPrefix(call, "systemctl start") && !reloaded {
			t.Errorf("%s before the units were read again", call)
		}
		return nil
	}
	if err := m.Restore(t.Context()); err != nil || !reloaded {
		t.Errorf("%v: reloaded after the restore: %t", err, reloaded)
	}
}

// What the ZTP script installed is off before its first file goes, so that a reboot
// in the middle of a restore starts none of it.
func TestRestoreDisablesTheNewUnits(t *testing.T) {
	h := newHost(t, true)
	before, units := h.tree(), h.units()
	m := until(t, h, phaseMigrated)
	h.installNew()
	h.write(switchletBinary+ztpTempSuffix, "x", 0o755)
	h.write(unitDir+recoveryTimer+ztpTempSuffix, "x", 0o600)
	looked := false
	m.step = func(step string) {
		if strings.HasPrefix(step, "remove ") && !looked {
			looked = true
			for _, u := range []string{switchletUnit, supervisorUnit, recoveryTimer} {
				if h.enabled[u] || h.active[u] {
					t.Errorf("%s is enabled or active at %q", u, step)
				}
			}
		}
	}
	if err := m.Restore(t.Context()); err != nil || !looked {
		t.Fatal(err)
	}
	restored(t, h, before, units)
}

func TestRestoreCreatesMissingDirectories(t *testing.T) {
	h := newHost(t, true)
	before, units := h.tree(), h.units()
	m := until(t, h, phaseMigrated)
	h.remove("/etc/sonic-operator")
	if err := m.Restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Only the kubeconfig of a container, which the migration never touched.
	for path := range before {
		if under(path, "/etc/sonic-operator/credentials") {
			delete(before, path)
		}
	}
	restored(t, h, before, units)
}

// What was put back is compared before the old agent starts with it.
func TestRestoreComparesWhatItPutBack(t *testing.T) {
	h := newHost(t, true)
	m := until(t, h, phaseMigrated)
	journal := transactionJournal + "/journal.json"
	m.step = func(step string) {
		if step == "write "+journal {
			h.write(transactionJournal+"/other", "x", 0o600)
		}
	}
	if err := m.Restore(t.Context()); err == nil || !strings.Contains(err.Error(), transactionJournal+" is not what was archived after it was put back") {
		t.Fatalf("got %v", err)
	}
	if h.active[agentUnit] || h.active[recoveryTimer] || h.phase() != phaseRestoring {
		t.Errorf("units %s, phase %s", h.units(), h.phase())
	}
}

// The ZTP script may replace only what the old one wrote.
func TestForeignHostProfile(t *testing.T) {
	h := newHost(t, true)
	h.write(ztpRecord, "abc  "+AgentBinary+"\n", 0o600)
	until(t, h, phaseMigrated)
	if record := h.tree()[ztpRecord]; strings.Contains(record, hostProfile) || !strings.Contains(record, recoveryBinary) {
		t.Errorf("record %q", record)
	}
	if h.tree()[hostProfile] != "-rw------- profile" {
		t.Error("the host profile changed")
	}
}

// A damaged copy is found while every original is still there, and before the state
// says that it may go.
func TestDamagedWhileCopied(t *testing.T) {
	h := newHost(t, true)
	before := h.tree()
	m := h.migration(&bytes.Buffer{})
	m.step = func(step string) {
		if step == "write "+archiveDir+AgentUnitFile {
			h.write(archiveDir+AgentBinary, "damaged", 0o755)
		}
	}
	if err := m.Migrate(t.Context()); err == nil || !strings.Contains(err.Error(), "not what was archived") {
		t.Fatalf("got %v", err)
	}
	if h.phase() != phaseStopping || len(differ(before, h.tree())) > 0 {
		t.Errorf("phase %s, changed %s", h.phase(), differ(before, h.tree()))
	}
}

// Without the watchdog binary the management interface may not come up at boot.
func TestKeptFileDisappeared(t *testing.T) {
	h := newHost(t, true)
	m := until(t, h, phaseRemoving)
	h.remove(recoveryBinary)
	refused(t, h, m.Migrate, recoveryBinary+" disappeared after it was archived")
}

func TestUnitsWithAnotherState(t *testing.T) {
	h := newHost(t, true)
	m := h.migration(&bytes.Buffer{})
	run := m.Run
	m.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := run(ctx, name, args...)
		if args[len(args)-1] == recoveryTimer {
			out = bytes.ReplaceAll(out, []byte("UnitFileState=enabled"), []byte("UnitFileState=static"))
		}
		return out, err
	}
	refused(t, h, m.Migrate, recoveryTimer+` is "static", neither enabled nor disabled`)
}

// A restore is not over while the old agent does not run, and can be repeated.
func TestRestoredAgentDoesNotStayUp(t *testing.T) {
	h := newHost(t, true)
	before, units := h.tree(), h.units()
	m := until(t, h, phaseMigrated)
	run := m.Run
	m.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := run(ctx, name, args...)
		if args[0] == "start" && args[len(args)-1] == agentUnit {
			h.active[agentUnit] = false
		}
		return out, err
	}
	if err := m.Restore(t.Context()); err == nil || !strings.Contains(err.Error(), agentUnit+" does not stay up") {
		t.Fatalf("got %v", err)
	}
	if h.phase() != phaseRestored || !h.has(archiveDir) {
		t.Errorf("phase %s, archive there %t", h.phase(), h.has(archiveDir))
	}
	m.Run = run
	if err := m.Restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	restored(t, h, before, units)
}

// The journals of the old agent say nothing on a switch that the new switchlet
// manages.
func TestLeftoverOfAnEnrolledSwitch(t *testing.T) {
	h := newHost(t, true)
	h.otherImage()
	h.installNew()
	m := h.migration(&bytes.Buffer{})
	refused(t, h, m.Check, "Boot the image that has the old agent")
	h.write(clientFile, certificate, 0o600)
	refused(t, h, m.Check, "there is no sonic-operator-agent on this switch")
}
