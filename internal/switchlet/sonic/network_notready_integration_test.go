//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// withoutCarrier takes the carrier of the underlay's egress away.
func withoutCarrier(t *testing.T, ctx context.Context) context.Context {
	return withKernel(ctx, evpnTestKernel(t, func(k *fakeKernel) {
		k.links["Ethernet0"].Attrs().OperState = netlink.OperDown
	}))
}

// dispatchAll writes every entry, also after one failed, and the VLANVNI
// entries together, as the switchlet server does (dispatchSwitchConfig). Like
// switchConfigNotReady it answers txn.ErrNotReady only if every failure is
// NOT_READY.
func dispatchAll(ctx context.Context, m *SonicBackend, entries []*swtypes.NetworkRequest, statuses map[string]*swtypes.Status) error {
	var failed error
	ready := true
	for _, r := range entries {
		var st *swtypes.Status
		if r.Kind == networkKindVLANVNI {
			_, all := m.NetworkVLANVNIs(ctx, []*swtypes.NetworkRequest{r}, true)
			st = all[0]
		} else {
			_, st = m.EnsureNetworkResource(ctx, r)
		}
		statuses[r.Kind] = st
		if st == nil {
			continue
		}
		failed = errors.Join(failed, fmt.Errorf("%s: %s", r.Kind, st.Message))
		ready = ready && st.Code == swerrors.NOT_READY
	}
	if failed != nil && ready {
		return fmt.Errorf("%w: %w", txn.ErrNotReady, failed)
	}
	return failed
}

func codeOf(st *swtypes.Status) uint32 {
	if st == nil {
		return 0
	}
	return st.Code
}

// While the underlay has no carrier, the tunnel is not ready, and the
// mapping, the global EVPN configuration and the EVPN peer cannot be planned
// without it. That does not latch the generation: it is applied once the
// carrier is there.
func TestEntriesDependingOnNotReadyTunnelAreNotReady(t *testing.T) {
	k, frr := firstBootFixture(t)
	ctx := frr.context(t.Context())
	entries := firstBootEntries(t, "Down")
	before := k.config(t)
	statuses := map[string]*swtypes.Status{}
	apply := func(ctx context.Context) error {
		k.m.txnPreflightWait = 0 // do not wait for the carrier
		return dispatchAll(ctx, k.m, entries, statuses)
	}

	down := withoutCarrier(t, ctx)
	if r, err := k.engine.Apply(down, k.plan(1, apply), "c1"); err == nil || !strings.Contains(err.Error(), "attempt 1 of") {
		t.Fatalf("%+v %v", r, err)
	}
	for kind, want := range map[string]string{"BGP": "", "BGPPeer": "", "VXLANTunnel": "no actual carrier", "VLANVNI": "VXLANTunnel|vtep1", "EVPN": "VXLANTunnel|vtep1", "EVPNPeer": "VXLANTunnel|vtep1"} {
		st := statuses[kind]
		if want == "" && st == nil {
			continue
		}
		if want == "" || codeOf(st) != swerrors.NOT_READY || !strings.Contains(st.Message, want) {
			t.Errorf("%s: %+v, want NOT_READY with %q", kind, st, want)
		}
	}
	if st, err := k.engine.Status(ctx); err != nil || st.Failed != nil {
		t.Fatalf("latched: %+v %v", st.Failed, err)
	}
	if after := k.config(t); !reflect.DeepEqual(before, after) || *k.saves != 0 {
		t.Fatalf("not rolled back, or saved (%d):\n%v\n%v", *k.saves, before, after)
	}

	if r, err := k.engine.Apply(ctx, k.plan(1, apply), "c2"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("with the carrier: %+v %v %v", r, err, statuses)
	}
}

// A carrier that stays away still latches the generation after the bounded
// number of attempts.
func TestEntriesDependingOnNotReadyTunnelLatchAfterBound(t *testing.T) {
	k, frr := firstBootFixture(t)
	ctx := withoutCarrier(t, frr.context(t.Context()))
	entries := firstBootEntries(t, "Down")
	for attempt := 1; attempt <= txn.DefaultMaxNotReady; attempt++ {
		_, _ = k.engine.Apply(ctx, k.plan(1, func(ctx context.Context) error {
			k.m.txnPreflightWait = 0
			return dispatchAll(ctx, k.m, entries, map[string]*swtypes.Status{})
		}), fmt.Sprint(attempt))
		st, err := k.engine.Status(ctx)
		if err != nil || (st.Failed != nil) != (attempt == txn.DefaultMaxNotReady) {
			t.Fatalf("attempt %d: latched %+v, %v", attempt, st.Failed, err)
		}
	}
}

// The same holds for the other kinds. An artifact operation that ends while
// the generation is applied is the only way for their entries to be not
// ready and for a later one to be tried.
func TestEntriesDependingOnReservedEntryAreNotReady(t *testing.T) {
	vlan := &swtypes.NetworkRequest{Kind: networkKindVLAN, OwnerID: "vlan", Spec: json.RawMessage(`{"vlanID":20,"members":[],"reconcilePolicy":"Additive"}`)}
	vrf := &swtypes.NetworkRequest{Kind: "VRF", OwnerID: "vrf", Spec: json.RawMessage(`{"name":"VrfA"}`)}
	bgp := firstBootEntries(t, "Down")[:2]
	for _, tc := range []struct {
		name             string
		first, dependent *swtypes.NetworkRequest
	}{
		{"BGP peer", bgp[0], bgp[1]},
		{"L3 interface in a VRF", vrf, &swtypes.NetworkRequest{Kind: "L3Interface", OwnerID: "l3", Spec: json.RawMessage(`{"name":"Loopback7","vrf":"VrfA","addresses":["198.51.100.7/32"]}`)}},
		{"L3 interface of a VLAN", vlan, &swtypes.NetworkRequest{Kind: "L3Interface", OwnerID: "l3", Spec: json.RawMessage(`{"name":"Vlan20","addresses":["203.0.113.1/24"]}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, frr := firstBootFixture(t)
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			k.m.artifactStateDir = dir
			reserve := func(phase string) {
				t.Helper()
				if err := artifactstate.Store(dir, artifactstate.Reservation{Version: 1, Owner: "u", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: phase}); err != nil {
					t.Fatal(err)
				}
			}
			before := k.config(t)
			statuses := map[string]*swtypes.Status{}
			if _, err := k.engine.Apply(frr.context(t.Context()), k.plan(1, func(ctx context.Context) error {
				k.m.txnPreflightWait = 0
				reserve("Active")
				first := dispatchAll(ctx, k.m, []*swtypes.NetworkRequest{tc.first}, statuses)
				reserve("Idle")
				if err := dispatchAll(ctx, k.m, []*swtypes.NetworkRequest{tc.dependent}, statuses); !errors.Is(err, txn.ErrNotReady) {
					return err
				}
				return first
			}), "c1"); err == nil || !strings.Contains(err.Error(), "attempt 1 of") {
				t.Fatalf("latched: %v %v", statuses[tc.first.Kind], statuses[tc.dependent.Kind])
			}
			if after := k.config(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("written:\n%v\n%v", before, after)
			}
		})
	}
}

// An entry that waits for one that was not ready is still refused for the
// observed keys it would write: the caller learns them.
func TestPlannedKeysOfDependentEntry(t *testing.T) {
	k, frr := firstBootFixture(t)
	entries := firstBootEntries(t, "Down")
	_, _ = k.engine.Apply(withoutCarrier(t, frr.context(t.Context())), k.plan(1, func(ctx context.Context) error {
		k.m.txnPreflightWait = 0
		err := dispatchAll(ctx, k.m, entries[:len(entries)-1], map[string]*swtypes.Status{})
		keys, planErr := k.m.NetworkPlannedKeys(ctx, entries[len(entries)-1])
		if planErr != nil || keys["BGP_NEIGHBOR_AF|default|192.0.2.2|l2vpn_evpn"] == nil {
			t.Errorf("%v %v", keys, planErr)
		}
		return err
	}), "c1")
}

// An entry that depends on one that was not ready, and also has a failure of
// its own, still fails with it.
func TestOwnFailureOfDependentEntryIsKept(t *testing.T) {
	const vni, rt = "BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|100", "BGP_GLOBALS_EVPN_VNI_RT|default|l2vpn_evpn|100|65009:9"
	for _, tc := range []struct {
		name, kind string
		seed       vlanChangeDB
		edit       func(map[string]any)
		record     *networkRecord
	}{
		{name: "invalid mapping", kind: "VLANVNI", edit: func(s map[string]any) { s["vni"] = 0 }},
		{name: "mapping without its VLAN", kind: "VLANVNI", edit: func(s map[string]any) { s["vlanID"] = 77 }},
		{name: "foreign route distinguisher", kind: "VLANVNI", seed: vlanChangeDB{vni: {"route-distinguisher": "65009:1"}}},
		{name: "foreign route target", kind: "VLANVNI", seed: vlanChangeDB{rt: {"route-target-type": "both"}}},
		{name: "another tunnel", kind: "EVPN", edit: func(s map[string]any) { s["tunnel"] = "vtep9" }},
		{name: "foreign global EVPN", kind: "EVPN", seed: vlanChangeDB{evpnGlobalKey: {"advertise-all-vni": "true", "advertise-svi-ip": "true"}}},
		{name: "field of another record", kind: "EVPN", record: &networkRecord{Kind: "EVPN", OwnerID: "x", Fields: vlanChangeDB{evpnGlobalKey: evpnGlobalFields(true)}}},
		{name: "peer with another ASN", kind: "EVPNPeer", edit: func(s map[string]any) { s["remoteASN"] = 65009 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, frr := firstBootFixture(t)
			ctx := withoutCarrier(t, frr.context(t.Context()))
			entries := firstBootEntries(t, "Down")
			for _, r := range entries {
				if r.Kind != tc.kind || tc.edit == nil {
					continue
				}
				var s map[string]any
				if err := json.Unmarshal(r.Spec, &s); err != nil {
					t.Fatal(err)
				}
				tc.edit(s)
				r.Spec, _ = json.Marshal(s)
			}
			if tc.record != nil {
				addNetworkRecord(t, k.m, "EVPN|other", tc.record)
			}
			statuses := map[string]*swtypes.Status{}
			if _, err := k.engine.Apply(ctx, k.plan(1, func(ctx context.Context) error {
				// What another writer or an earlier generation left, just
				// before the entry is written.
				k.m.txnPreflightWait = 0
				var first, rest []*swtypes.NetworkRequest
				for i, r := range entries {
					if r.Kind == "VXLANTunnel" {
						first, rest = entries[:i+1], entries[i+1:]
					}
				}
				err := dispatchAll(ctx, k.m, first, statuses)
				for key, row := range tc.seed {
					if err := k.m.clientPool["CONFIG_DB"].HSet(ctx, key, row).Err(); err != nil {
						t.Fatal(err)
					}
				}
				if codeOf(statuses["VXLANTunnel"]) != swerrors.NOT_READY {
					t.Fatalf("tunnel: %v", err)
				}
				if e := dispatchAll(ctx, k.m, rest, statuses); !errors.Is(e, txn.ErrNotReady) {
					return errors.New("latch")
				}
				return err
			}), "c1"); err != nil {
				t.Fatal(err)
			}
			if code := codeOf(statuses[tc.kind]); code == 0 || code == swerrors.NOT_READY {
				t.Fatalf("%s: %+v", tc.kind, statuses[tc.kind])
			}
			if tc.record != nil && statuses[tc.kind].Message != TrackedFieldMessage {
				t.Fatalf("%s: %+v", tc.kind, statuses[tc.kind])
			}
			if st, err := k.engine.Status(ctx); err != nil || st.Failed == nil {
				t.Fatalf("not latched: %+v %v", st, err)
			}
			if *k.saves != 0 {
				t.Fatal("saved")
			}
		})
	}
}

// addNetworkRecord adds a completed record to the network journal.
func addNetworkRecord(t *testing.T, m *SonicBackend, identity string, r *networkRecord) {
	t.Helper()
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	r.Owned, r.Fingerprint = vlanChangeDB{}, vlanAuthorityHash(nil)
	state.Records[identity] = r
	if err := storeNetworkJournal(j, state); err != nil {
		t.Fatal(err)
	}
}
