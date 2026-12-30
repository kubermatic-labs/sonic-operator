// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

func TestHostAdapterRejectsUnallowlistedDatabaseChanges(t *testing.T) {
	before := host.Database{"MGMT_INTERFACE": {"eth0|10.0.0.11/24": {"gwaddr": "10.0.0.1"}}}
	for _, after := range []host.Database{{"SYSLOG_CONFIG": {"GLOBAL": {"severity": "warn"}}}, {"DEVICE_METADATA": {"other": {"timezone": "UTC"}}}, {"DNS_OPTIONS": {"GLOBAL": {"ndots": "1"}}}, {"PORT": {"Ethernet0": {"admin_status": "down"}}}, {"MGMT_PORT": {"eth0": {"admin_status": "down"}}}, {"MGMT_INTERFACE": {"eth1|10.0.0.99/24": {"gwaddr": "10.0.0.1"}}}} {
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

// Of DEVICE_METADATA the host write path sees, compares and writes the time
// zone alone.
func TestHostAdapterSeesOnlyTheTimeZoneOfTheMetadata(t *testing.T) {
	db := hostDatabase(vlanChangeDB{"DEVICE_METADATA|localhost": {"mac": "02:00:00:00:00:01", "timezone": "UTC"}, "DEVICE_METADATA|other": {"timezone": "x"}, "SYSLOG_SERVER|192.0.2.10": {"NULL": "NULL"}, "SYSLOG_CONFIG|GLOBAL": {"severity": "notice", "format": "welf"}})
	if want := (host.Database{"DEVICE_METADATA": {"localhost": {"timezone": "UTC"}}, "SYSLOG_SERVER": {"192.0.2.10": {"NULL": "NULL"}}, "SYSLOG_CONFIG": {"GLOBAL": {"severity": "notice"}}}); !reflect.DeepEqual(db, want) {
		t.Fatalf("%v", db)
	}
	if db := hostDatabase(vlanChangeDB{"DEVICE_METADATA|localhost": {"mac": "02:00:00:00:00:01"}}); len(db["DEVICE_METADATA"]) != 0 {
		t.Fatalf("%v", db)
	}
}
