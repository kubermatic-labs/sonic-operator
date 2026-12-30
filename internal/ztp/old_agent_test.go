// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"os"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/migration"
)

const (
	testMigrationState = "host/sonic-operator-agent-migration/state.json"
	testMarker         = "host/sonic-operator-agent-migrated"
	// journalsLine is how the parts of the script that are only for a switch
	// without a switchlet recognize one that had it.
	journalsLine = `JOURNALS = ("` + host.FleetTransactionJournalDir + `/journal.json", "` + migration.MarkerFile + `")`
)

func TestZTPRefusesTheOldAgent(t *testing.T) {
	for name, c := range map[string]struct{ file, content string }{
		"unit":            {"etc/systemd/system/sonic-operator-agent.service", "[Service]\n"},
		"binary":          {"usr/local/sbin/sonic-operator-agent", "agent"},
		"stopping":        {testMigrationState, `{"version":1,"phase":"Stopping"}`},
		"removing":        {testMigrationState, `{"version":1,"phase":"Removing"}`},
		"restoring":       {testMigrationState, `{"version":1,"phase":"Restoring"}`},
		"restored":        {testMigrationState, `{"version":1,"phase":"Restored"}`},
		"unreadable":      {testMigrationState, `{`},
		"without a phase": {testMigrationState, `{}`},
	} {
		// At once, and when it appears only while the script waits for its lock.
		for _, late := range []bool{false, true} {
			h := newZTPHost(t)
			before := h.read("etc/sonic/config_db.json")
			if late {
				h.edit = func(script string) string {
					appear := "mkdir -p \"$(dirname " + h.path(c.file) + ")\"; printf '%s' '" + c.content + "' >" + h.path(c.file)
					if !strings.Contains(script, "\nflock -w 300 9 ") {
						t.Fatal("the script takes no lock")
					}
					return strings.Replace(script, "\nflock -w 300 9 ", "\n"+appear+"\nflock -w 300 9 ", 1)
				}
			} else {
				h.write(c.file, c.content, 0o600)
			}
			out, err := h.run()
			if err == nil || !strings.Contains(out, "sonic-operator-switchlet migrate check") || !strings.Contains(out, h.path(c.file)) {
				t.Errorf("%s, late %t: %v: %s", name, late, err, out)
			}
			if h.read(c.file) != c.content || !h.missing(testSwitchletPath) || !h.missing("usr/local/sbin/sonic-operator-host-recovery") || strings.Contains(h.calls(), "systemctl") {
				t.Errorf("%s, late %t: the script went on: %s", name, late, h.calls())
			}
			if !late && (h.calls() != "" || h.read("etc/sonic/config_db.json") != before) {
				t.Errorf("%s: the script changed the switch: %s", name, h.calls())
			}
		}
	}
}

// After a migration the watchdog binary of the old release is still there, and the
// record it leaves names it, so the script replaces it.
func TestZTPInstallsAfterAMigration(t *testing.T) {
	h := newZTPHost(t)
	h.write(testMigrationState, `{"version":1,"phase":"Migrated"}`, 0o600)
	const watchdog = "usr/local/sbin/sonic-operator-host-recovery"
	h.write(watchdog, "old watchdog", 0o755)
	h.write("var/lib/sonic-operator/ztp-installed", strings.TrimPrefix(digestOf("old watchdog"), "sha256:")+"  "+h.path(watchdog)+"\n", 0o600)
	if out, err := h.run(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if h.read(watchdog) != h.watchdog || h.read(testSwitchletPath) != h.switchlet {
		t.Error("the switchlet is not installed")
	}
}

func TestOldAgentGuardKnowsTheMigration(t *testing.T) {
	data, err := os.ReadFile("templates/old-agent.sh.gotmpl")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{migration.StateFile, migration.AgentUnitFile, migration.AgentBinary, migration.LeftoverDir,
		"/etc/systemd/system/" + switchletUnit, switchletCredentialsDir + "/client.pem"} {
		if !strings.Contains(string(data), path) {
			t.Errorf("the guard does not know %s", path)
		}
	}
}

// The old agent runs without its service, or only its journals are left.
func TestZTPRefusesRemainsOfTheOldAgent(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*ztpHost)
		want    string
	}{
		"container": {func(h *ztpHost) {
			h.write("proc/77/cmdline", "/switch-agent-server\x00--switchlet\x00", 0o600)
		}, "process 77 is an agent of v0.2.0-beta.1"},
		"renamed": {func(h *ztpHost) {
			h.write("proc/78/cmdline", "agent\x00", 0o600)
			if err := os.Symlink("/x/sonic-operator-agent (deleted)", h.path("proc/78/exe")); err != nil {
				t.Fatal(err)
			}
		}, "process 78 is an agent of v0.2.0-beta.1"},
		"no processes": {func(h *ztpHost) {
			if err := os.RemoveAll(h.path("proc")); err != nil {
				t.Fatal(err)
			}
		}, "cannot list the processes"},
		"other image": {func(h *ztpHost) {
			h.write("host/sonic-operator-vlan-journal/.lock", "", 0o600)
			h.write("etc/sonic/sonic-operator-host-recovery.json", "{}", 0o600)
		}, "If the SONiC image changes"},
	} {
		h := newZTPHost(t)
		h.write("proc/1/cmdline", "/sbin/init\x00", 0o600)
		h.write("proc/2/cmdline", "", 0o600)
		h.write("proc/3/cmdline", "vi\x00/etc/sonic-operator-agent\x00", 0o600)
		h.edit = func(script string) string {
			return strings.ReplaceAll(script, `PROC = "/proc"`, `PROC = "`+h.path("proc")+`"`)
		}
		if name == "container" {
			if out, err := h.run(); err != nil {
				t.Fatalf("without the old agent: %v: %s", err, out)
			}
			h = newZTPHost(t)
			h.edit = func(script string) string {
				return strings.ReplaceAll(script, `PROC = "/proc"`, `PROC = "`+h.path("proc")+`"`)
			}
		}
		c.prepare(h)
		out, err := h.run()
		if err == nil || !strings.Contains(out, c.want) {
			t.Errorf("%s: %v: %s", name, err, out)
		}
		if h.calls() != "" || !h.missing(testSwitchletPath) {
			t.Errorf("%s: the script changed the switch: %s", name, h.calls())
		}
	}
}

// The base configuration changed while the old agent managed the switch. The
// migration archives the journal by which the script knows such a switch.
func TestBaseConfigurationAfterAMigration(t *testing.T) {
	for name, newHost := range map[string]func(*testing.T) *ztpHost{"breakouts": breakoutHost, "frrMode": unifiedHost} {
		for _, stateLeft := range []bool{true, false} {
			h := newHost(t)
			h.sw.Spec.ProvisioningGeneration = 1
			h.write(testMarker, "{}", 0o600)
			if stateLeft {
				h.write(testMigrationState, `{"version":1,"phase":"Migrated"}`, 0o600)
			}
			saved, live := h.read(testSaved), h.read("live.json")
			out, err := h.run()
			if err == nil || !strings.Contains(out, "its switchlet") || !strings.Contains(out, h.path(testMarker)+" exists") || !strings.Contains(out, "'Reinstall a switch'") {
				t.Errorf("%s: %v: %s", name, err, out)
			}
			if h.read(testSaved) != saved || h.read("live.json") != live || h.calls() != "" || !h.missing(testSwitchletPath) {
				t.Errorf("%s: the script changed the switch: %s", name, h.calls())
			}
		}
	}
}

// A switch that was reinstalled with /host kept, and has its switchlet since: the
// journals of the old agent do not keep the script from running again. Without the
// unit or the certificate they do.
func TestZTPKeepsAnEnrolledSwitchlet(t *testing.T) {
	const client = "var/lib/sonic-operator/switchlet/client.pem"
	const key = "-----BEGIN PRIVATE KEY-----\n"
	h := newZTPHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	h.write("host/sonic-operator-vlan-journal/.lock", "", 0o600)
	unit := h.read(testUnitPath)
	refused := func(why string) {
		t.Helper()
		calls := h.calls()
		if out, err := h.run(); err == nil || !strings.Contains(out, "If the SONiC image changes") || h.calls() != calls {
			t.Errorf("%s: %v: %s", why, err, out)
		}
	}
	refused("no key")
	h.write(client, key, 0o600)
	refused("no certificate")
	h.write(client, key+"-----BEGIN CERTIFICATE-----\n", 0o600)
	if err := os.Remove(h.path(testUnitPath)); err != nil {
		t.Fatal(err)
	}
	refused("no unit")
	h.write(testUnitPath, unit, 0o644)
	if out, err := h.run(); err != nil {
		t.Errorf("enrolled: %v: %s", err, out)
	}
	// The old agent itself is still refused.
	h.write("usr/local/sbin/sonic-operator-agent", "agent", 0o755)
	if out, err := h.run(); err == nil || !strings.Contains(out, "still has sonic-operator-agent") {
		t.Errorf("with the old agent: %v: %s", err, out)
	}
}
