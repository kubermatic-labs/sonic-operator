// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

func TestHostAdapterRejectsUnallowlistedDatabaseChanges(t *testing.T) {
	before := host.Database{"MGMT_INTERFACE": {"eth0|10.0.0.11/24": {"gwaddr": "10.0.0.1"}}}
	for _, after := range []host.Database{{"PORT": {"Ethernet0": {"admin_status": "down"}}}, {"MGMT_PORT": {"eth0": {"admin_status": "down"}}}, {"MGMT_INTERFACE": {"eth1|10.0.0.99/24": {"gwaddr": "10.0.0.1"}}}} {
		if _, _, err := hostChanges(before, after); err == nil {
			t.Fatal("unallowlisted write accepted")
		}
	}
}

func TestHostJournalRejectsNestedDependencyOrArtifactRoots(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "host")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*SonicBackend{{networkJournalDir: root}, {artifactStateDir: root}, {networkJournalDir: filepath.Join(dir, "child")}} {
		if err := m.ConfigureHostJournal(dir); err == nil {
			t.Fatal("nested state ownership accepted")
		}
	}
}
