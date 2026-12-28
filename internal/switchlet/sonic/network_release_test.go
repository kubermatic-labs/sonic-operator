// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// releaseSwitchlet has a network journal with records and no CONFIG_DB client: a
// release that read or wrote CONFIG_DB would fail.
func releaseSwitchlet(t *testing.T, records map[string]*networkRecord) *SonicBackend {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := &SonicBackend{networkJournalDir: dir}
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	if err := storeNetworkJournal(j, &networkJournalState{Version: 1, Records: records}); err != nil {
		t.Fatal(err)
	}
	return m
}

func releaseRecord(kind, owner string, fields vlanChangeDB) *networkRecord {
	return &networkRecord{Kind: kind, OwnerID: owner, Fields: fields, Owned: fields, Fingerprint: vlanChangeHash([]byte("x"))}
}

func heldClaims(t *testing.T, m *SonicBackend) string {
	t.Helper()
	claims, err := m.NetworkClaims(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(slices.Sorted(maps.Keys(claims)), ",")
}

// A release drops exactly the records of the named claims, reports the keys
// they covered, and works without CONFIG_DB.
func TestReleaseNetworkClaimsDropsOnlyTheNamedRecords(t *testing.T) {
	m := releaseSwitchlet(t, map[string]*networkRecord{
		"BGP|default":  releaseRecord("BGP", "u1", vlanChangeDB{"BGP_GLOBALS|default": {"local_asn": "65000"}}),
		"BGP|Vrf-red":  releaseRecord("BGP", "u2", vlanChangeDB{"BGP_GLOBALS|Vrf-red": {"local_asn": "65001"}}),
		"VRF|Vrf-red":  releaseRecord("VRF", "u1", vlanChangeDB{"VRF|Vrf-red": {"NULL": "NULL"}}),
		"VRF|Vrf-blue": releaseRecord("VRF", "u3", vlanChangeDB{"VRF|Vrf-blue": {"NULL": "NULL"}}),
	})
	keys, err := m.NetworkClaimKeys(t.Context())
	if err != nil || len(keys) != 4 || !slices.Equal(keys["BGP/u1"], []string{"BGP_GLOBALS|default"}) {
		t.Fatalf("keys %v %v", keys, err)
	}
	released, err := m.ReleaseNetworkClaims(t.Context(), []string{"BGP/u1", "BGP/absent"})
	if err != nil || len(released) != 1 || !slices.Equal(released["BGP/u1"], []string{"BGP_GLOBALS|default"}) {
		t.Fatalf("released %v %v", released, err)
	}
	if got := heldClaims(t, m); got != "BGP/u2,VRF/u1,VRF/u3" {
		t.Fatalf("held after the release: %s", got)
	}
}

// While a transaction is in flight nothing is released.
func TestReleaseNetworkClaimsRefusedDuringATransaction(t *testing.T) {
	m := releaseSwitchlet(t, map[string]*networkRecord{"VRF|Vrf-red": releaseRecord("VRF", "u1", vlanChangeDB{"VRF|Vrf-red": {"NULL": "NULL"}})})
	busy := errors.New("in flight")
	m.SetTransactionGuard(func(context.Context) error { return busy })
	if _, err := m.ReleaseNetworkClaims(t.Context(), []string{"VRF/u1"}); !errors.Is(err, busy) {
		t.Fatal(err)
	}
	if got := heldClaims(t, m); got != "VRF/u1" {
		t.Fatalf("held %s", got)
	}
}

// The write paths of ACL bindings and EVPN look the records of their
// dependencies up, so a record that stays keeps them.
func TestRecordNeededBy(t *testing.T) {
	mappings := []swtypes.EVPNMappingSnapshot{{Name: "m", UID: "u", Generation: 1}}
	kept := map[string]*networkRecord{
		"ACLBinding|DATA":           {Kind: "ACLBinding", OwnerID: "b"},
		"EVPNPeer|default|10.0.0.1": {Kind: "EVPNPeer", OwnerID: "p"},
		"EVPN|default":              {Kind: "EVPN", OwnerID: "g", EVPNMappings: mappings},
	}
	for identity, want := range map[string]string{
		"ACLPolicy|DATA":            "ACLBinding/b",
		"ACLPolicy|OTHER":           "",
		"BGPPeer|default|10.0.0.1":  "EVPNPeer/p",
		"BGPPeer|default|10.0.0.2":  "",
		"EVPN|default":              "EVPNPeer/p",
		"VLANVNI|vtep|10":           "EVPN/g",
		"BGP|default":               "",
		"EVPNPeer|default|10.0.0.1": "",
	} {
		if got := recordNeededBy(identity, kept); got != want {
			t.Errorf("%s: needed by %q, want %q", identity, got, want)
		}
	}
	if got := recordNeededBy("EVPN|default", nil); got != "" {
		t.Errorf("needed by %q with nothing kept", got)
	}
}
