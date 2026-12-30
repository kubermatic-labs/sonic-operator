// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	key         = "-----BEGIN PRIVATE KEY-----\n"
	certificate = key + "-----BEGIN CERTIFICATE-----\n"
	config      = `{"DEVICE_METADATA":{"localhost":{"mtu":9100}},"VRF":{"Vrf-a":{}},"SNMP_COMMUNITY":{"s3cret":{"TYPE":"RO"}}}`
)

// profileLine is how the old ZTP script records the host profile it wrote.
var profileLine = fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("profile")), hostProfile)

func TestMain(m *testing.M) {
	syncFile, syncAll = func(*os.File) error { return nil }, func() {}
	os.Exit(m.Run())
}

// switchHost is a switch in a directory, with a systemd that knows its units.
type switchHost struct {
	t       *testing.T
	root    string
	enabled map[string]bool
	active  map[string]bool
	calls   []string
	live    string
	version map[string]string
	// work are the transient units that run host commands.
	work []string
	// on is called for every program, before it takes effect.
	on func(call string) error
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "beta1", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (h *switchHost) path(p string) string { return filepath.Join(h.root, p) }

func (h *switchHost) write(p, content string, mode fs.FileMode) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(p)), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(p), []byte(content), mode); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Chmod(h.path(p), mode); err != nil {
		h.t.Fatal(err)
	}
}

func (h *switchHost) mkdir(p string) {
	h.t.Helper()
	if err := os.MkdirAll(h.path(p), 0o700); err != nil {
		h.t.Fatal(err)
	}
}

func (h *switchHost) remove(p string) {
	h.t.Helper()
	if err := os.RemoveAll(h.path(p)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *switchHost) has(p string) bool {
	_, err := os.Lstat(h.path(p))
	return err == nil
}

// newHost is a switch as the ZTP script of the old release leaves it, enrolled and
// with one applied generation.
func newHost(t *testing.T, supervisor bool) *switchHost {
	t.Helper()
	h := &switchHost{t: t, root: t.TempDir(), live: config, enabled: map[string]bool{}, active: map[string]bool{}, version: map[string]string{
		AgentBinary:    "sonic-operator-agent v0.2.0-beta.1 commit 14addc78 go1.26\n",
		recoveryBinary: "sonic-operator-host-recovery v0.2.0-beta.1 commit 14addc78 go1.26\n",
	}}
	for _, u := range []string{agentUnit, recoveryTimer} {
		h.enabled[u], h.active[u] = true, true
	}
	unit := "agent.service"
	if supervisor {
		unit = "agent-supervised.service"
		h.enabled[supervisorUnit], h.active[supervisorUnit] = true, true
		h.write(unitDir+supervisorUnit, fixture(t, "artifact-supervisor.service"), 0o644)
		h.write(supervisorBinary, "supervisor", 0o755)
		h.write("/etc/sonic-operator-agent/artifact-baseline.json", "{}", 0o600)
		h.write(supervisorState+"/journal.json", `{"version":1,"phase":"Confirmed"}`, 0o600)
		h.write(supervisorState+"/reservation.json", `{"version":1,"phase":"Idle"}`, 0o600)
	}
	h.write(AgentUnitFile, fixture(t, unit), 0o644)
	h.write(AgentBinary, "agent", 0o755)
	h.write(recoveryBinary, "recovery", 0o755)
	h.write(unitDir+recoveryUnit, fixture(t, "host-recovery.service"), 0o644)
	h.write(unitDir+recoveryTimer, fixture(t, "host-recovery.timer"), 0o644)
	h.write(recoveryConfig, fixture(t, "host-recovery.json"), 0o600)
	h.write(hostProfile, "profile", 0o600)
	h.write(ztpRecord, "abc  "+AgentBinary+"\n"+profileLine, 0o600)
	h.write("/etc/sonic/sonic_version.yml", "build_version: 'one'\n", 0o644)
	h.write(ztpLock, "", 0o600)
	h.write("/etc/sonic-operator/enrollment/bootstrap.json", "{}", 0o600)
	h.write("/etc/sonic-operator/credentials/kubeconfig", "container's", 0o600)
	h.write(clientFile, certificate, 0o600)
	h.write(transactionJournal+"/journal.json", fixture(t, "transaction-settled.json"), 0o600)
	h.write(transactionJournal+"/.lock", "", 0o600)
	h.write(networkJournal+"/network.json", fixture(t, "network-settled.json"), 0o600)
	h.write(networkJournal+"/relay-runtime/launch.json", "{}", 0o600)
	h.write(hostJournal+"/host.json", `{"applied":{}}`, 0o600)
	h.write(vlanJournal+"/.lock", "", 0o600)
	h.mkdir(breakoutJournal)
	h.write(ownershipDir+"/ownership.json", `{"version":1,"claims":["VRF/Vrf-a"]}`, 0o600)
	h.write(commandRecord+"/executed-requests.json", "[]", 0o600)
	h.write(hostUnits+"/.config-save.lock", "", 0o600)
	h.write("/etc/sonic/sonic-operator-management.json", "{}", 0o600)
	h.write(interfacesDropIns+"/90-sonic-operator-management.conf", "[Service]\nExecStartPost="+recoveryBinary+" --apply-boot-mac\n", 0o644)
	h.write(savedConfig, `{"DEVICE_METADATA":{"localhost":{"mtu":"9100"}},"VRF":{"Vrf-a":{}},"SNMP_COMMUNITY":{"s3cret":{"TYPE":"RO"}}}`, 0o644)
	h.write("/etc/systemd/system/somebody-elses.service", "[Unit]\n", 0o644)
	h.write("/proc/1/cmdline", "/sbin/init\x00", 0o600)
	h.write("/proc/42/cmdline", AgentBinary+"\x00--switchlet\x00", 0o600)
	h.write("/sys/class/net/eth0/address", "aa:bb:cc:00:00:01\n", 0o444)
	return h
}

// installNew leaves what the ZTP script of this release installs.
func (h *switchHost) installNew() {
	h.write(recoveryBinary, "new recovery", 0o755)
	h.write(unitDir+recoveryUnit, "new", 0o644)
	h.write(unitDir+recoveryTimer, "new", 0o644)
	h.write(recoveryConfig, "{}", 0o600)
	h.write(switchletBinary, "switchlet", 0o755)
	h.write(unitDir+switchletUnit, "new", 0o644)
	h.write(unitDir+supervisorUnit, "new", 0o644)
	h.write(supervisorBinary, "new", 0o755)
	h.write(switchletPolicy+"/artifact-baseline.json", "{}", 0o600)
	h.write("/etc/sonic-operator/enrollment/bootstrap.json", "{new}", 0o600)
	h.write(clientFile, key, 0o600)
	h.write(credentials+"/enrollment.csr", "csr", 0o600)
	h.write(transactionJournal+"/watchdog.json", "{}", 0o600)
	h.write(ownershipDir+"/ownership.json", `{"version":1,"claims":[]}`, 0o600)
	h.mkdir(networkJournal)
	h.mkdir(hostJournal)
	h.write(ztpRecord, "new  record\n", 0o600)
	for _, u := range []string{recoveryTimer, supervisorUnit, switchletUnit} {
		h.enabled[u], h.active[u] = true, true
	}
}

func (h *switchHost) reboot() {
	for _, u := range []string{agentUnit, recoveryTimer, supervisorUnit, switchletUnit} {
		h.active[u] = h.enabled[u] && h.has(unitDir+u)
	}
}

func (h *switchHost) run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := strings.Join(append([]string{strings.TrimPrefix(name, h.root)}, args...), " ")
	h.calls = append(h.calls, call)
	if h.on != nil {
		if err := h.on(call); err != nil {
			return nil, err
		}
	}
	if len(args) == 1 && args[0] == "--version" {
		return []byte(h.version["/"+strings.TrimPrefix(strings.TrimPrefix(name, h.root), "/")]), nil
	}
	if call == "sonic-cfggen -d --print-data" {
		return []byte(h.live), nil
	}
	if name != "systemctl" {
		return nil, fmt.Errorf("unexpected program %s", call)
	}
	unit := args[len(args)-1]
	switch args[0] {
	case "daemon-reload":
		return nil, nil
	case "list-units":
		return []byte(strings.Join(h.work, "\n")), nil
	case "show":
		state, file, pid := "inactive", "", "0"
		if h.active[unit] {
			state = "active"
			if unit == agentUnit {
				pid = "42"
			}
		}
		if h.has(unitDir + unit) {
			file = "disabled"
			if h.enabled[unit] {
				file = "enabled"
			}
		}
		return fmt.Appendf(nil, "MainPID=%s\nActiveState=%s\nUnitFileState=%s\n", pid, state, file), nil
	}
	if !h.has(unitDir + unit) {
		return nil, fmt.Errorf("unit %s not found", unit)
	}
	switch args[0] {
	case "start":
		h.active[unit] = true
	case "stop":
		h.active[unit] = false
	case "enable":
		h.enabled[unit] = true
	case "disable":
		h.enabled[unit] = false
	default:
		return nil, fmt.Errorf("unexpected call %s", call)
	}
	h.process()
	return nil, nil
}

// process puts the agent's process where its unit is active.
func (h *switchHost) process() {
	h.remove("/proc/42")
	if h.active[agentUnit] {
		h.write("/proc/42/cmdline", AgentBinary+"\x00", 0o600)
	}
}

func (h *switchHost) migration(out *bytes.Buffer) *Migration {
	return &Migration{Root: h.root, Out: out, Run: h.run, Sleep: func(time.Duration) {}}
}

// tree is every file of the switch but those of the migration.
func (h *switchHost) tree() map[string]string {
	h.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(h.root, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		path := strings.TrimPrefix(file, h.root)
		if path == StateDir {
			return filepath.SkipDir
		}
		if path == installationFile {
			return nil
		}
		info, err := d.Info()
		if err != nil || strings.HasPrefix(path, "/proc") || path == "" {
			return err
		}
		out[path] = info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(file)
			out[path] += " " + string(data)
			return err
		}
		return nil
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *switchHost) units() string {
	return fmt.Sprint(h.enabled[agentUnit], h.active[agentUnit], h.enabled[recoveryTimer], h.active[recoveryTimer], h.enabled[supervisorUnit], h.active[supervisorUnit])
}

func differ(a, b map[string]string) []string {
	var out []string
	for _, pair := range [][2]map[string]string{{a, b}, {b, a}} {
		for k, v := range pair[0] {
			if pair[1][k] != v {
				out = append(out, k)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (h *switchHost) phase() phase {
	st, err := h.migration(&bytes.Buffer{}).load()
	if err != nil {
		h.t.Fatal(err)
	}
	if st == nil {
		return ""
	}
	return st.Phase
}

func migrated(t *testing.T, h *switchHost, before map[string]string) {
	t.Helper()
	if got := h.phase(); got != phaseMigrated {
		t.Fatalf("phase %q", got)
	}
	after := h.tree()
	for path, content := range before {
		gone := slices.ContainsFunc(items, func(i item) bool { return !i.keep && under(path, i.path) })
		if _, there := after[path]; there == gone {
			t.Errorf("%s: there %t, want %t", path, there, !gone)
		} else if !gone && after[path] != content && path != ztpRecord {
			t.Errorf("%s changed", path)
		}
	}
	if !strings.Contains(after[MarkerFile], `"image":"SONiC-OS-one"`) {
		t.Errorf("marker %q", after[MarkerFile])
	}
	for path := range after {
		if _, ok := before[path]; !ok && path != MarkerFile {
			t.Errorf("%s is new", path)
		}
	}
	if units := h.units(); strings.Contains(units, "true") {
		t.Errorf("units enabled or active: %s", units)
	}
	record := after[ztpRecord]
	if strings.Count(record, "\n") != 2 || !strings.Contains(record, "  "+recoveryBinary+"\n") || !strings.HasSuffix(record, "\n"+profileLine) {
		t.Errorf("record %q", record)
	}
}

func restored(t *testing.T, h *switchHost, before map[string]string, units string) {
	t.Helper()
	if d := differ(before, h.tree()); len(d) > 0 {
		t.Errorf("not as before: %s", d)
	}
	if h.units() != units {
		t.Errorf("units %s, want %s", h.units(), units)
	}
	for _, path := range []string{StateDir, MarkerFile, installationFile} {
		if h.has(path) {
			t.Errorf("%s is left", path)
		}
	}
}

func TestMigrateAndRestore(t *testing.T) {
	for _, supervisor := range []bool{false, true} {
		h := newHost(t, supervisor)
		before, units := h.tree(), h.units()
		out := &bytes.Buffer{}
		m := h.migration(out)
		if err := m.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
		if d := differ(before, h.tree()); len(d) > 0 || h.units() != units || h.has(StateDir) {
			t.Errorf("the check changed %s", d)
		}
		for _, want := range []string{"SN-1", "aa:bb:cc:00:00:01"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("the check does not print %s: %s", want, out)
			}
		}
		for range 2 { // The second one finds nothing to do.
			if err := m.Migrate(t.Context()); err != nil {
				t.Fatal(err)
			}
			migrated(t, h, before)
		}
		if err := m.Restore(t.Context()); err != nil {
			t.Fatal(err)
		}
		restored(t, h, before, units)
		if err := m.Restore(t.Context()); err == nil || !strings.Contains(err.Error(), "nothing to restore") {
			t.Errorf("second restore: %v", err)
		}
	}
}

// A unit that was off before the migration is off after a restore.
func TestRestoreKeepsUnitStates(t *testing.T) {
	h := newHost(t, true)
	h.enabled[supervisorUnit], h.active[agentUnit] = false, false
	h.remove("/proc/42")
	before, units := h.tree(), h.units()
	m := h.migration(&bytes.Buffer{})
	if err := errors.Join(m.Migrate(t.Context()), m.Restore(t.Context())); err != nil {
		t.Fatal(err)
	}
	restored(t, h, before, units)
}

type interrupted struct{}

// interruptAt runs f and stops it before its step number n. It reports the step,
// or "" when f has fewer steps.
func interruptAt(t *testing.T, m *Migration, n int, f func(context.Context) error) (step string) {
	t.Helper()
	count := 0
	m.step = func(name string) {
		if count++; count == n {
			step = name
			panic(interrupted{})
		}
	}
	defer func() {
		m.step = nil
		if r := recover(); r != nil && r != (interrupted{}) {
			panic(r)
		}
	}()
	if err := f(t.Context()); err != nil {
		t.Fatal(err)
	}
	return step
}

// safe checks what has to hold whenever a run stops.
func safe(t *testing.T, h *switchHost, before map[string]string) {
	t.Helper()
	now := h.tree()
	for _, path := range []string{savedConfig, recoveryBinary, commandRecord + "/executed-requests.json", "/etc/systemd/system/somebody-elses.service"} {
		if now[path] != before[path] {
			t.Errorf("%s changed", path)
		}
	}
	if p := h.phase(); p != phaseMigrated && p != phaseRestored && p != "" && !h.has(StateFile) {
		t.Errorf("phase %s has no state", p)
	} else if p == "" && differ(before, now) != nil {
		t.Errorf("files are gone, but there is no state: %s", differ(before, now))
	} else if p == phaseMigrated && h.has(AgentUnitFile) {
		t.Error("the phase is Migrated, but the old unit is there")
	}
	// The agent and the watchdog never run, now or after a reboot, unless all
	// their files are there.
	incomplete := differ(before, now) != nil
	for _, u := range []string{agentUnit, recoveryTimer, supervisorUnit} {
		if incomplete && (h.active[u] || h.enabled[u]) {
			t.Errorf("%s is active or enabled, and missing: %s", u, differ(before, now))
		}
	}
}

func TestInterruptedMigration(t *testing.T) {
	steps := 0
	for n := 1; ; n++ {
		var step string
		for _, mode := range []string{"continue", "restore", "reboot and continue", "reboot and restore"} {
			h := newHost(t, true)
			before, units := h.tree(), h.units()
			m := h.migration(&bytes.Buffer{})
			if step = interruptAt(t, m, n, m.Migrate); step == "" {
				break
			}
			t.Run(fmt.Sprintf("%d %s/%s", n, strings.ReplaceAll(step, "/", "_"), mode), func(t *testing.T) {
				steps++
				safe(t, h, before)
				if strings.HasPrefix(mode, "reboot") {
					h.reboot()
					if h.active[agentUnit] {
						h.write("/proc/42/cmdline", AgentBinary+"\x00", 0o600)
					}
				}
				if strings.HasSuffix(mode, "continue") {
					if err := m.Migrate(t.Context()); err != nil {
						t.Fatal(err)
					}
					migrated(t, h, before)
					if err := m.Restore(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else if p := h.phase(); p != "" {
					if err := m.Restore(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if h.phase() == "" {
					// Stopped before the state was written.
					h.remove(StateDir)
					h.remove(installationFile)
				}
				restored(t, h, before, units)
			})
		}
		if step == "" {
			break
		}
	}
	if steps < 100 {
		t.Errorf("only %d interruptions", steps)
	}
}

func TestInterruptedRestore(t *testing.T) {
	steps := 0
	for _, installed := range []bool{false, true} {
		for n := 1; ; n++ {
			h := newHost(t, true)
			before, units := h.tree(), h.units()
			m := h.migration(&bytes.Buffer{})
			if err := m.Migrate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if installed {
				h.installNew()
			}
			step := interruptAt(t, m, n, m.Restore)
			if step == "" {
				restored(t, h, before, units)
				break
			}
			t.Run(fmt.Sprintf("installed %t/%d %s", installed, n, strings.ReplaceAll(step, "/", "_")), func(t *testing.T) {
				steps++
				if !h.has(recoveryBinary) {
					t.Errorf("%s is gone, and the management interface needs it at boot", recoveryBinary)
				}
				if h.phase() != "" && h.phase() != phaseMigrated && h.phase() != phaseRestored && m.Migrate(t.Context()) == nil {
					t.Error("a migration ran into an interrupted restore")
				}
				h.reboot()
				if h.active[agentUnit] {
					h.write("/proc/42/cmdline", AgentBinary+"\x00", 0o600)
				}
				if h.active[agentUnit] && differ(before, h.tree()) != nil {
					t.Errorf("the old agent starts without: %s", differ(before, h.tree()))
				}
				if h.phase() != "" {
					if err := m.Restore(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else {
					h.remove(StateDir)
					h.remove(installationFile)
				}
				restored(t, h, before, units)
			})
		}
	}
	if steps < 100 {
		t.Errorf("only %d interruptions", steps)
	}
}

// Once the old agent was started again, it works with its journals. A restore that
// is repeated then must not put back the archived ones.
func TestRepeatedRestoreKeepsWhatTheAgentDid(t *testing.T) {
	journal := transactionJournal + "/journal.json"
	steps := 0
	for n := 1; ; n++ {
		h := newHost(t, true)
		m := h.migration(&bytes.Buffer{})
		if err := m.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		if interruptAt(t, m, n, m.Restore) == "" {
			break
		}
		h.reboot()
		if !h.active[agentUnit] {
			continue
		}
		steps++
		h.write("/proc/42/cmdline", AgentBinary+"\x00", 0o600)
		h.write(journal, fixture(t, "transaction-applying.json"), 0o600)
		if h.phase() != "" {
			if err := m.Restore(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if got := h.tree()[journal]; !strings.Contains(got, `"phase":"Applying"`) || !h.active[agentUnit] || !h.enabled[agentUnit] {
			t.Errorf("step %d: agent active %t, journal %s", n, h.active[agentUnit], got)
		}
	}
	if steps == 0 {
		t.Error("the agent was never started")
	}
}

func TestRestoreRefusesAnEnrolledSwitch(t *testing.T) {
	for name, enroll := range map[string]func(*switchHost){
		"certificate": func(h *switchHost) { h.write(clientFile, certificate, 0o600) },
		"claims": func(h *switchHost) {
			h.write(ownershipDir+"/ownership.json", `{"version":1,"claims":["VRF/x"]}`, 0o600)
		},
		"transaction": func(h *switchHost) {
			h.write(transactionJournal+"/journal.json", fixture(h.t, "transaction-applying.json"), 0o600)
		},
		"unreadable ownership": func(h *switchHost) { h.write(ownershipDir+"/ownership.json", "x", 0o600) },
	} {
		// Before the restore, and in the middle of it.
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s late %t", name, late), func(t *testing.T) {
				h := newHost(t, true)
				m := h.migration(&bytes.Buffer{})
				if err := m.Migrate(t.Context()); err != nil {
					t.Fatal(err)
				}
				h.installNew()
				if late {
					h.on = func(call string) error {
						if call == "systemctl stop "+switchletUnit {
							enroll(h)
						}
						return nil
					}
				} else {
					enroll(h)
				}
				err := m.Restore(t.Context())
				if err == nil || !strings.Contains(err.Error(), "reinstall SONiC through ONIE") {
					t.Fatalf("restore: %v", err)
				}
				if !h.active[switchletUnit] || !h.active[recoveryTimer] || !h.active[supervisorUnit] || !h.enabled[switchletUnit] {
					t.Error("the new switchlet does not run any more")
				}
				if h.phase() != phaseMigrated || h.has(AgentUnitFile) {
					t.Errorf("phase %s", h.phase())
				}
			})
		}
	}
}

// A switchlet that enrolls after a restore was interrupted before it changed
// anything keeps the switch, and the ZTP script works again.
func TestEnrolledAfterAnInterruptedRestore(t *testing.T) {
	h := newHost(t, false)
	m := h.migration(&bytes.Buffer{})
	if err := m.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.installNew()
	for n := 1; h.phase() != phaseRestoring; n++ {
		if interruptAt(t, m, n, m.Restore) == "" {
			t.Fatal("never restoring")
		}
	}
	h.reboot()
	h.write(clientFile, certificate, 0o600)
	if err := m.Restore(t.Context()); err == nil || !strings.Contains(err.Error(), "has enrolled") {
		t.Fatalf("restore: %v", err)
	}
	if h.phase() != phaseMigrated || !h.active[switchletUnit] {
		t.Errorf("phase %s, switchlet active %t", h.phase(), h.active[switchletUnit])
	}
}

func TestRefusals(t *testing.T) {
	corrupt := func(name string) string {
		return strings.Replace(fixture(t, name), `"records":{`, `"records": {`, 1)
	}
	for name, c := range map[string]struct {
		edit func(*switchHost)
		want string
	}{
		"applying": {func(h *switchHost) {
			h.write(transactionJournal+"/journal.json", fixture(t, "transaction-applying.json"), 0o600)
		}, "generation 8 of the SwitchConfig is not confirmed yet"},
		"confirmed": {func(h *switchHost) {
			h.write(transactionJournal+"/journal.json", fixture(t, "transaction-confirmed.json"), 0o600)
		}, "phase Confirmed"},
		"rolling back": {func(h *switchHost) {
			h.write(transactionJournal+"/journal.json", fixture(t, "transaction-rollingback.json"), 0o600)
		}, "is being rolled back (deadline)"},
		"transaction checksum": {func(h *switchHost) {
			h.write(transactionJournal+"/journal.json", strings.Replace(fixture(t, "transaction-applying.json"), `"entry"`, `"extra"`, 1), 0o600)
		}, "checksum is wrong"},
		"transaction journal of a later version": {func(h *switchHost) { h.write(transactionJournal+"/journal.json", `{"version":2}`, 0o600) }, "not a journal of version 1"},
		"empty transaction journal":              {func(h *switchHost) { h.write(transactionJournal+"/journal.json", "", 0o600) }, "cannot be trusted"},
		"public transaction journal": {func(h *switchHost) {
			h.write(transactionJournal+"/journal.json", fixture(t, "transaction-settled.json"), 0o644)
		}, "not a private regular file"},
		"network pending": {func(h *switchHost) {
			h.write(networkJournal+"/network.json", fixture(t, "network-pending.json"), 0o600)
		}, "the write of VRF/Vrf-a is not finished"},
		"network checksum":  {func(h *switchHost) { h.write(networkJournal+"/network.json", corrupt("network-settled.json"), 0o600) }, "checksum is wrong"},
		"FRR migration":     {func(h *switchHost) { h.mkdir(networkJournal + "/frr-migration") }, "not from a switchlet installed by ZTP"},
		"host pending":      {func(h *switchHost) { h.write(hostJournal+"/host.json", `{"pending":{"a":1}}`, 0o600) }, "management settings is not confirmed"},
		"host journal":      {func(h *switchHost) { h.write(hostJournal+"/host.json", "null", 0o600) }, "not valid JSON"},
		"SNMP restart":      {func(h *switchHost) { h.write(hostJournal+"/native-runtime/snmp.restore-restart.json", "{}", 0o600) }, "still has to restart snmp"},
		"push VLAN":         {func(h *switchHost) { h.write(vlanJournal+"/vlan-5.json", "{}", 0o600) }, "managed by push delivery"},
		"push breakout":     {func(h *switchHost) { h.write(breakoutJournal+"/breakout.json", "{}", 0o600) }, "managed by push delivery"},
		"upgrade in flight": {func(h *switchHost) { h.write(supervisorState+"/journal.json", `{"version":1,"phase":"Trial"}`, 0o600) }, "upgrade of the agent is in flight (phase Trial"},
		"upgrade conflict": {func(h *switchHost) {
			h.write(supervisorState+"/journal.json", `{"version":1,"phase":"Conflict"}`, 0o600)
		}, "stopped with a conflict"},
		"reservation": {func(h *switchHost) {
			h.write(supervisorState+"/reservation.json", `{"version":1,"phase":"Held"}`, 0o600)
		}, "holds a reservation"},
		"unreadable upgrade": {func(h *switchHost) { h.write(supervisorState+"/journal.json", `{}`, 0o600) }, "not a journal of the artifact supervisor"},
		"unknown file":       {func(h *switchHost) { h.write("/host/sonic-operator-other/x", "", 0o600) }, "/host/sonic-operator-other is not known"},
		"unknown state":      {func(h *switchHost) { h.write(ztpDir+"/other", "", 0o600) }, ztpDir + "/other is not known"},
		"new switchlet":      {func(h *switchHost) { h.write(switchletBinary, "", 0o755) }, "is from a later release"},
		"push bootstrap":     {func(h *switchHost) { h.mkdir("/host/sonic-operator-host-bootstrap") }, "push delivery"},
		"missing journal":    {func(h *switchHost) { h.remove(transactionJournal) }, transactionJournal + " does not exist"},
		"missing timer":      {func(h *switchHost) { h.remove(unitDir + recoveryTimer) }, recoveryTimer + " does not exist"},
		"masked unit": {func(h *switchHost) {
			h.remove(unitDir + recoveryUnit)
			if err := os.Symlink("/dev/null", h.path(unitDir+recoveryUnit)); err != nil {
				t.Fatal(err)
			}
		}, "neither a file nor a directory"},
		"other journal": {func(h *switchHost) {
			h.write(AgentUnitFile, strings.Replace(fixture(t, "agent.service"), "=/host/sonic-operator-network-journal", "=/data/j", 1), 0o644)
		}, "--network-journal-dir=/data/j"},
		"gRPC agent": {func(h *switchHost) {
			h.write(AgentUnitFile, strings.Replace(fixture(t, "agent.service"), " --switchlet ", " ", 1), 0o644)
		}, "does not run the agent as switchlet"},
		"drop-in": {func(h *switchHost) {
			h.write(AgentUnitFile+".d/x.conf", "[Service]\nExecStart=\nExecStart=/bin/x\n", 0o644)
		}, "x.conf changes ExecStart"},
		"other recovery": {func(h *switchHost) { h.write(recoveryConfig, `{"journalDir":"/x"}`, 0o600) }, "may watch other journals"},
		"other version":  {func(h *switchHost) { h.version[AgentBinary] = "sonic-operator-agent v0.1.0 commit x\n" }, "is version v0.1.0"},
		"no version":     {func(h *switchHost) { h.version[recoveryBinary] = "" }, recoveryBinary + " does not print its version"},
		"container":      {func(h *switchHost) { h.write("/proc/77/cmdline", "/switch-agent-server\x00--switchlet\x00", 0o600) }, "process 77 (switch-agent-server)"},
		"unsaved":        {func(h *switchHost) { h.live = strings.Replace(config, "9100", "1500", 1) }, "differs from /etc/sonic/config_db.json in DEVICE_METADATA|localhost"},
		"unsaved secret": {func(h *switchHost) { h.live = strings.Replace(config, "s3cret", "s4cret", 1) }, "SNMP_COMMUNITY|(not shown)"},
		"no saved":       {func(h *switchHost) { h.remove(savedConfig) }, "cannot read the saved configuration"},
		"locked state":   {func(h *switchHost) { h.write(archiveDir+"/x", "", 0o600) }, "how far the migration got is unknown"},
		"unknown phase": {func(h *switchHost) {
			h.write(StateFile, `{"version":1,"phase":"Other","units":[{"name":"x","enabled":true,"active":true}]}`, 0o600)
		}, "unknown phase"},
		"no old agent": {func(h *switchHost) { h.remove(AgentUnitFile); h.remove(AgentBinary); h.remove(vlanJournal) }, "there is no sonic-operator-agent"},
		"other image":  {func(h *switchHost) { h.otherImage() }, "Boot the image that has the old agent"},
		"no free space": {func(h *switchHost) {
			statfs = func(_ string, s *syscall.Statfs_t) error { s.Bavail, s.Bsize = 1, 4096; return nil }
		}, "only 0 MiB are free"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t, true)
			defer func() { statfs = syscall.Statfs }()
			c.edit(h)
			before, units := h.tree(), h.units()
			m := h.migration(&bytes.Buffer{})
			for command, f := range map[string]func(context.Context) error{"check": m.Check, "run": m.Migrate} {
				err := f(t.Context())
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("%s: %v, want %q", command, err, c.want)
				} else if strings.Contains(err.Error(), "cret") {
					t.Errorf("%s shows the secret: %v", command, err)
				}
			}
			if d := differ(before, h.tree()); len(d) > 0 || h.units() != units {
				t.Errorf("changed: %s, units %s", d, h.units())
			}
			for _, call := range h.calls {
				if f := strings.Fields(call); f[0] == "systemctl" && f[1] != "show" && f[1] != "list-units" {
					t.Errorf("a refusal ran %s", call)
				}
			}
		})
	}
}

func TestAllowUnsaved(t *testing.T) {
	h := newHost(t, false)
	h.live = strings.Replace(config, "9100", "1500", 1)
	before := h.tree()
	m := h.migration(&bytes.Buffer{})
	m.AllowUnsaved = true
	if err := m.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	migrated(t, h, before)
}

// A generation that begins between the check and the stop is finished by the old
// agent, not cut off.
func TestChangeBeginsWhileStopping(t *testing.T) {
	for _, stop := range []string{agentUnit, recoveryTimer} {
		h := newHost(t, true)
		units := h.units()
		h.on = func(call string) error {
			if call == "systemctl stop "+stop {
				h.write(transactionJournal+"/journal.json", fixture(t, "transaction-applying.json"), 0o600)
			}
			return nil
		}
		err := h.migration(&bytes.Buffer{}).Migrate(t.Context())
		if err == nil || !strings.Contains(err.Error(), "the old agent runs again") || !strings.Contains(err.Error(), "not confirmed yet") {
			t.Fatalf("%s: %v", stop, err)
		}
		if h.units() != units || h.has(StateDir) || !h.has(AgentUnitFile) {
			t.Errorf("%s: units %s", stop, h.units())
		}
		if stop == agentUnit && slices.Contains(h.calls, "systemctl stop "+recoveryTimer) {
			t.Error("the watchdog was stopped with a change in flight")
		}
	}
}

// Interrupted after the watchdog was stopped. The next run looks again before it
// stops or disables anything, and starts both again instead of leaving a change
// without a watchdog.
func TestInterruptedAndRefused(t *testing.T) {
	for want, change := range map[string]func(*switchHost){
		"not confirmed yet": func(h *switchHost) {
			h.write(transactionJournal+"/journal.json", fixture(t, "transaction-applying.json"), 0o600)
		},
		"differs from /etc/sonic/config_db.json":  func(h *switchHost) { h.live = strings.Replace(config, "9100", "1500", 1) },
		"/host/sonic-operator-other is not known": func(h *switchHost) { h.mkdir("/host/sonic-operator-other") },
	} {
		h := newHost(t, false)
		units := h.units()
		m := h.migration(&bytes.Buffer{})
		for n := 1; h.active[recoveryTimer]; n++ {
			if interruptAt(t, m, n, m.Migrate) == "" {
				t.Fatal("never stopped")
			}
		}
		change(h)
		h.calls = nil
		if err := m.Migrate(t.Context()); err == nil || !strings.Contains(err.Error(), "the old agent runs again") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
		if h.units() != units || h.has(StateDir) {
			t.Errorf("%s: units %s", want, h.units())
		}
		for _, call := range h.calls {
			if strings.HasPrefix(call, "systemctl stop") || strings.HasPrefix(call, "systemctl disable") {
				t.Errorf("%s: %s, although the run was refused", want, call)
			}
		}
	}
}

func TestDamagedArchive(t *testing.T) {
	for _, restore := range []bool{false, true} {
		h := newHost(t, false)
		m := h.migration(&bytes.Buffer{})
		for n := 1; h.phase() != phaseRemoving; n++ {
			if interruptAt(t, m, n, m.Migrate) == "" {
				t.Fatal("never removing")
			}
		}
		h.write(archiveDir+AgentBinary, "damaged", 0o755)
		before := h.tree()
		f := m.Migrate
		if restore {
			f = m.Restore
		}
		if err := f(t.Context()); err == nil || !strings.Contains(err.Error(), "not what was archived") {
			t.Errorf("restore %t: %v", restore, err)
		}
		if d := differ(before, h.tree()); len(d) > 0 {
			t.Errorf("restore %t changed %s", restore, d)
		}
	}
}

// A file that changed after it was archived is not removed.
func TestChangedOriginal(t *testing.T) {
	h := newHost(t, false)
	m := h.migration(&bytes.Buffer{})
	for n := 1; h.phase() != phaseRemoving; n++ {
		if interruptAt(t, m, n, m.Migrate) == "" {
			t.Fatal("never removing")
		}
	}
	h.write(hostJournal+"/new.json", "x", 0o600)
	before := h.tree()
	if err := m.Migrate(t.Context()); err == nil || !strings.Contains(err.Error(), hostJournal+"/new.json changed after it was archived") {
		t.Errorf("migrate: %v", err)
	}
	if d := differ(before, h.tree()); len(d) > 0 {
		t.Errorf("changed %s", d)
	}
}

func TestLocked(t *testing.T) {
	h := newHost(t, false)
	unlock, err := h.migration(nil).lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := h.migration(&bytes.Buffer{}).Migrate(t.Context()); err == nil || !strings.Contains(err.Error(), "is locked") {
		t.Errorf("migrate: %v", err)
	}
}

func TestCommandLine(t *testing.T) {
	if Requested([]string{"x"}) || !Requested([]string{"x", "migrate"}) {
		t.Error("Requested")
	}
	for args, want := range map[string]int{"": 2, "other": 2, "restore --allow-unsaved": 2, "run x": 2, "check --allow-unsaved x": 2, "--help": 0} {
		var out, errs bytes.Buffer
		if got := Main(t.Context(), strings.Fields(args), &out, &errs); got != want {
			t.Errorf("%q: %d, want %d", args, got, want)
		}
		if !strings.Contains(out.String()+errs.String(), "Usage: ") {
			t.Errorf("%q prints no usage", args)
		}
	}
}

// The guard of the ZTP script names these paths and the phase.
func TestPathsOfTheGuard(t *testing.T) {
	want := map[string]string{"unit": "/etc/systemd/system/sonic-operator-agent.service", "binary": "/usr/local/sbin/sonic-operator-agent",
		"state": "/host/sonic-operator-agent-migration/state.json", "phase": "Migrated"}
	if have := (map[string]string{"unit": AgentUnitFile, "binary": AgentBinary, "state": StateFile, "phase": string(phaseMigrated)}); !maps.Equal(have, want) {
		t.Errorf("have %v", have)
	}
}

// A run killed between renaming the state and syncing its directory leaves a
// phase that a power loss can still take back. The next run must not remove or
// replace a file on the strength of it.
func TestPhaseIsDurableBeforeItIsActedOn(t *testing.T) {
	for _, want := range []phase{phaseRemoving, phaseRestoring} {
		t.Run(string(want), func(t *testing.T) {
			h := newHost(t, true)
			m := h.migration(&bytes.Buffer{})
			run := m.Migrate
			if want == phaseRestoring {
				if err := m.Migrate(t.Context()); err != nil {
					t.Fatal(err)
				}
				run = m.Restore
			}
			for n := 1; h.phase() != want; n++ {
				if interruptAt(t, m, n, run) == "" {
					t.Fatalf("never stopped in phase %s", want)
				}
			}
			var synced []string
			old := syncFile
			defer func() { syncFile = old }()
			syncFile = func(f *os.File) error {
				synced = append(synced, f.Name())
				return nil
			}
			if step := interruptAt(t, m, 1, run); step == "" {
				t.Fatal("the run was not stopped at its first step")
			}
			for _, dir := range []string{h.path(StateDir), filepath.Dir(h.path(StateDir))} {
				if !slices.Contains(synced, dir) {
					t.Errorf("%s was not synced before the first step, only %q", dir, synced)
				}
			}
		})
	}
}

// The state is read before the lock is held. Another run may have ended in
// between.
func TestStateChangedBeforeTheLock(t *testing.T) {
	for name, f := range map[string]func(*Migration) error{
		"run":     func(m *Migration) error { return m.Migrate(t.Context()) },
		"restore": func(m *Migration) error { return m.Restore(t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t, true)
			m := h.migration(&bytes.Buffer{})
			if name == "restore" {
				interruptAt(t, m, 3, m.Migrate)
			}
			var after map[string]string
			var units string
			m.locking = func() {
				m.locking = nil
				if err := h.migration(&bytes.Buffer{}).Migrate(t.Context()); err != nil {
					t.Fatal(err)
				}
				after, units = h.tree(), h.units()
			}
			if err := f(m); err == nil || !strings.Contains(err.Error(), "another run") {
				t.Errorf("got %v", err)
			}
			if d := differ(after, h.tree()); d != nil || h.units() != units || h.phase() != phaseMigrated {
				t.Errorf("changed: %s, units %s, phase %s", d, h.units(), h.phase())
			}
		})
	}
}
