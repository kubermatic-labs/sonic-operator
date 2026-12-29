// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"os"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/migration"
)

const testMigrationState = "host/sonic-operator-agent-migration/state.json"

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
	for _, path := range []string{migration.StateFile, migration.AgentUnitFile, migration.AgentBinary} {
		if !strings.Contains(string(data), path) {
			t.Errorf("the guard does not know %s", path)
		}
	}
}
