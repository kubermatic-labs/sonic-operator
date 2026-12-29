// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const supervisorBase = "zebra RUNNING pid 1\nbgpd RUNNING pid 2\nstaticd RUNNING pid 3\nfpmsyncd RUNNING pid 4\ndependent-startup EXITED Sep 12\nzsocket EXITED Sep 12\n"

// The BGP and DHCP relay checks read supervisorctl's report with these.
func TestSupervisorReport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, report                string
		valid, unified, traditional bool
	}{
		{"traditional", supervisorBase + "bgpcfgd RUNNING pid 5\n", true, false, true},
		{"unified", supervisorBase + "frrcfgd RUNNING pid 5\nvtysh_b EXITED Sep 12\n", true, true, false},
		{"both frameworks", supervisorBase + "bgpcfgd RUNNING pid 5\nfrrcfgd RUNNING pid 6\n", true, false, false},
		{"no framework", supervisorBase, true, false, false},
		{"daemon missing", strings.Replace(supervisorBase, "staticd RUNNING pid 3\n", "", 1) + "bgpcfgd RUNNING pid 5\n", true, false, false},
		{"fatal", supervisorBase + "bgpcfgd RUNNING pid 5\nospfd FATAL x\n", false, false, false},
		{"unexpected exit", supervisorBase + "bgpcfgd RUNNING pid 5\nbgpmon EXITED Sep 12\n", false, false, false},
		{"malformed", supervisorBase + "garbage\n", false, false, false},
		{"twice", supervisorBase + "bgpcfgd RUNNING pid 5\nbgpd RUNNING pid 2\n", false, false, false},
		{"empty", "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.report)
			if got := frrMigrationSupervisorReport(data); got != tc.valid {
				t.Errorf("valid %v", got)
			}
			if got := frrMigrationDaemonReady(data, true); got != tc.unified {
				t.Errorf("unified %v", got)
			}
			if got := frrMigrationDaemonReady(data, false); got != tc.traditional {
				t.Errorf("traditional %v", got)
			}
		})
	}
}

func TestFRRMigrationRejectUnsafeFields(t *testing.T) {
	t.Parallel()
	for _, desired := range []vlanChangeDB{
		{},
		{"DEVICE_METADATA|localhost": {"frr_mgmt_framework_config": "true"}},
		{"DEVICE_METADATA|other": {"frr_mgmt_framework_config": "true", "docker_routing_config_mode": "unified"}},
		{"DEVICE_METADATA|localhost": {"frr_mgmt_framework_config": "true", "docker_routing_config_mode": "separated"}},
		{"DEVICE_METADATA|localhost": {"frr_mgmt_framework_config": "true", "docker_routing_config_mode": "unified", "bgp_asn": "65000"}},
	} {
		t.Run(fmt.Sprint(desired), func(t *testing.T) {
			if validateNetworkFields("FRRMigration", desired) == nil {
				t.Fatal("unsafe migration field allowlist")
			}
		})
	}
}

// storedFRRMigration writes what a switchlet of an earlier release left of an
// FRR migration: its receipt, the backup and the journal record.
func storedFRRMigration(t *testing.T, dir string, pending bool) (receipt string) {
	t.Helper()
	files := filepath.Join(dir, "frr-migration")
	if err := os.Mkdir(files, 0o700); err != nil {
		t.Fatal(err)
	}
	digest, hash, backup := strings.Repeat("a", 64), strings.Repeat("b", 64), []byte(`{"startup":"files"}`)
	data, err := json.Marshal(frrMigrationReceipt{
		Mode: "Unified", Owner: "push-uid", Digest: digest, PreHash: hash, PostHash: hash,
		Before:    vlanChangeDB{"DEVICE_METADATA|localhost": {"docker_routing_config_mode": "separated"}},
		StartHash: hash, ContainerHash: hash, ConfigHash: hash, CandidateHash: hash, InputsHash: hash, RoutesHash: hash, BackupHash: vlanChangeHash(backup),
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt = filepath.Join(files, "launch-"+digest+".json")
	for name, content := range map[string][]byte{receipt: data, filepath.Join(files, "backup-"+digest+".json"): backup} {
		if err := os.WriteFile(name, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	fields := frrMigrationDesired("Unified")
	record := &networkRecord{Kind: "FRRMigration", OwnerID: "push-uid", Fields: fields, Owned: fields, Fingerprint: hash}
	if pending {
		record.Fields, record.Owned, record.Fingerprint = nil, nil, ""
		record.Pending = &networkPending{
			Request:    swtypes.NetworkRequest{Kind: "FRRMigration", OwnerID: "push-uid", Spec: json.RawMessage(`{"approvedDigest":"` + digest + `","mode":"Unified"}`)},
			Activation: "Dispatched", Before: vlanChangeDB{}, After: fields, Owned: fields, PreHash: hash, PostHash: hash,
		}
	}
	if err := writeNetworkJournal(&vlanAuthorityJournal{root: root}, &networkJournalState{Version: 1, Records: map[string]*networkRecord{"FRRMigration|unified": record}}); err != nil {
		t.Fatal(err)
	}
	return receipt
}

// The files of a migration stay readable, and stay checked.
func TestStoredFRRMigrationStaysReadable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	receipt := storedFRRMigration(t, dir, false)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	load := func() error {
		_, err := loadNetworkJournal(&vlanAuthorityJournal{root: root})
		return err
	}
	if err := load(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receipt, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if load() == nil {
		t.Fatal("a damaged receipt was accepted")
	}
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", receipt); err != nil {
		t.Fatal(err)
	}
	if load() == nil {
		t.Fatal("a symlink was accepted")
	}
}
