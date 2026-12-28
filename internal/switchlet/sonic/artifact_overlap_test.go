// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func TestArtifactRestartBoundaryAndForeignRecoveryDependency(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "host/sonic-operator-artifacts")
	m := &SonicBackend{legacyVLANDir: filepath.Join(root, "vlan"), legacyBreakoutDir: filepath.Join(root, "breakout"), networkJournalDir: filepath.Join(root, "network"), artifactStateDir: dir}
	for _, p := range []string{m.legacyVLANDir, m.legacyBreakoutDir, m.networkJournalDir} {
		_ = os.MkdirAll(p, 0700)
		_ = os.WriteFile(filepath.Join(p, ".lock"), nil, 0600)
	}
	fence := &ArtifactWriterFence{backend: m}
	fields := vlanChangeDB{"VRF|VrfTest": {"NULL": "NULL"}}
	pending := &networkJournalState{Version: 1, Records: map[string]*networkRecord{"VRF|VrfTest": {Kind: "VRF", OwnerID: "uid-1", Pending: &networkPending{Request: swtypes.NetworkRequest{Kind: "VRF", OwnerID: "uid-1", Spec: json.RawMessage(`{"name":"VrfTest"}`)}, Activation: "Prepared", Before: vlanChangeDB{}, After: fields, Owned: fields, PreHash: strings.Repeat("a", 64), PostHash: strings.Repeat("b", 64)}}}}
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := storeNetworkJournal(j, pending); err != nil {
		t.Fatal(err)
	}
	foreign, _ := os.ReadFile(filepath.Join(m.networkJournalDir, "network.json"))
	_ = storeNetworkJournal(j, &networkJournalState{Version: 1, Records: map[string]*networkRecord{}})
	j.close()
	elf := switchletELF("new")
	old := switchletELF("old-working")
	binaryPath := filepath.Join(root, "usr/local/sbin/sonic-operator-switchlet")
	_ = os.MkdirAll(filepath.Dir(binaryPath), 0700)
	_ = os.WriteFile(binaryPath, old, 0755)
	health := func() error {
		data, _ := os.ReadFile(binaryPath)
		if artifact.Digest(data) != artifact.Digest(old) {
			return os.ErrInvalid
		}
		return nil
	}
	open := func() *artifact.Engine {
		e, err := artifact.Open(root, "/host/sonic-operator-artifacts", switchletPolicy(old), health, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		e.DeferActivation = true
		e.MutationGuard = func(ctx context.Context, fn func() error) error { return fence.WithMutation(ctx, fn) }
		e.SwitchletRecoveryGuard = func(ctx context.Context, owner, token, manifest string, fn func() error) error {
			return fence.WithSwitchletRecovery(ctx, owner, token, manifest, fn)
		}
		e.ActivateSwitchletRecovery = func() error { return nil }
		e.SwitchletRecoveryHealth = health
		return e
	}
	e := open()
	b := switchletRelease(t, root, elf)
	now := time.Now()
	if _, err := e.Ensure(b, now); err != nil {
		t.Fatal(err)
	}
	if artifactstate.CheckPending(dir) != nil {
		t.Fatal("private staging blocked network writers")
	}
	if err := e.Tick(now); err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(now); err != nil {
		t.Fatal(err)
	}
	// A request admitted before restart is rechecked at durable publication.
	j, err = m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := storeNetworkJournal(j, pending); err == nil {
		t.Fatal("restart-boundary request published after reservation")
	}
	j.close()
	// Simulate an already-published legacy foreign record, which must be preserved.
	_ = os.WriteFile(filepath.Join(m.networkJournalDir, "network.json"), foreign, 0600)
	e.Close()
	e = open()
	defer e.Close() // supervisor restart and controller loss
	_ = e.Tick(now.Add(6 * time.Minute))
	if err := health(); err != nil {
		t.Fatal("timed dependency recovery did not restore old switchlet")
	}
	got, _ := os.ReadFile(filepath.Join(m.networkJournalDir, "network.json"))
	if string(got) != string(foreign) {
		t.Fatal("artifact recovery altered foreign journal")
	}
	if artifactstate.CheckPending(dir) == nil {
		t.Fatal("new work admitted before foreign recovery")
	}
	if err := artifactstate.CheckRecovery(dir); err != nil {
		t.Fatal(err)
	}
	j, err = m.lockNetworkJournal(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := storeNetworkJournal(j, &networkJournalState{Version: 1, Records: map[string]*networkRecord{}}); err != nil {
		t.Fatal(err)
	}
	j.close()
	if err := e.Tick(now.Add(7 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := artifactstate.CheckPending(dir); err != nil {
		t.Fatal("reservation not released after recovery")
	}
}

// switchletELF is a structurally valid switchlet binary that nothing executes.
func switchletELF(name string) []byte {
	elf := make([]byte, 120)
	copy(elf, []byte{'\x7f', 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(elf[16:], 2)
	binary.LittleEndian.PutUint16(elf[18:], 62)
	binary.LittleEndian.PutUint32(elf[20:], 1)
	binary.LittleEndian.PutUint64(elf[32:], 64)
	binary.LittleEndian.PutUint16(elf[52:], 64)
	binary.LittleEndian.PutUint16(elf[54:], 56)
	binary.LittleEndian.PutUint16(elf[56:], 1)
	binary.LittleEndian.PutUint32(elf[64:], 1)
	return append(elf, []byte(name+" "+artifact.SwitchletProofProtocol)...)
}

// switchletPolicy is the policy of a switch on which ZTP installed installed.
func switchletPolicy(installed []byte) artifact.Policy {
	return artifact.Policy{Baseline: artifact.SwitchletBaseline, SwitchletUpgrades: &artifact.SwitchletUpgradePolicy{Releases: artifact.SwitchletReleasesDeclared, Accepted: []string{artifact.Digest(installed)}}}
}

// switchletRelease writes the unit of a switchlet to root and returns the
// release that replaces its binary.
func switchletRelease(t *testing.T, root string, data []byte) artifact.Bundle {
	t.Helper()
	options := &artifact.UnitOptions{HostGuard: true, Transactions: true, Ownership: true, ContainerAccess: true, WriteCeiling: []string{"base", "network"}, Switchlet: &artifact.SwitchletOptions{SerialNumber: "ABC123"}}
	unit, err := artifact.SwitchletUnit(*options)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, "etc/systemd/system/sonic-operator-switchlet.service")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, unit, 0644); err != nil {
		t.Fatal(err)
	}
	return artifact.Bundle{Provisioned: true, Owner: "artifact-owner", Target: "switch", Baseline: artifact.SwitchletBaseline, Generation: 1, Unit: options,
		Files: []artifact.File{{Slot: "SwitchletBinary", Data: data, SHA256: artifact.Digest(data)}}}
}
