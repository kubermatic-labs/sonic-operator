//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func evpnInitializationRequest(t *testing.T) *swtypes.NetworkRequest {
	t.Helper()
	var mapping evpnMapSpec
	if err := json.Unmarshal([]byte(evpnTestMap), &mapping); err != nil {
		t.Fatal(err)
	}
	s := evpnGlobalSpec{Tunnel: mapping.Tunnel, AdminState: "Up", Mappings: []swtypes.EVPNMappingSnapshot{{Name: "mapping", UID: "mapping-owner", Generation: 1, Tunnel: mapping.Tunnel, VLANID: mapping.VLANID, VNI: mapping.VNI, RouteDistinguisher: mapping.RouteDistinguisher, ImportRouteTargets: mapping.ImportRouteTargets, ExportRouteTargets: mapping.ExportRouteTargets}}}
	s.MappingRefs = append(s.MappingRefs, struct {
		Name string `json:"name"`
	}{Name: "mapping"})
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return &swtypes.NetworkRequest{Kind: "EVPN", OwnerID: "global-owner", Spec: raw}
}

func TestEVPNInitializeBeforeNativeVNIReadback(t *testing.T) {
	m, db := evpnRedisFixture(t)
	// No mapping or hardware exists yet. References express the intended set.
	for _, name := range []string{"ASIC_DB", "COUNTERS_DB"} {
		if err := m.clientPool[name].FlushDB(t.Context()).Err(); err != nil {
			t.Fatal(err)
		}
	}
	r := evpnInitializationRequest(t)
	ctx := evpnTestCommands(t, evpnTestFRR, nil)
	m.saveConfig = func(context.Context) *swtypes.Status {
		return &swtypes.Status{Code: 500, Message: "interrupted initialization save"}
	}
	out, st := m.EnsureNetworkResource(ctx, r)
	if st == nil || out == nil || out.PersistenceVerified {
		t.Fatalf("lost initialization save failure: %+v %v", out, st)
	}
	m.saveConfig = func(context.Context) *swtypes.Status { return nil }
	out, st = m.RecoverNetworkResource(ctx, r)
	if st != nil || out == nil || !out.ConfigurationVerified || !out.PersistenceVerified || out.RuntimeVerified {
		t.Fatalf("initialization recovery: %+v %v", out, st)
	}
	// Initialization does not activate a peer. Mapping creation is now possible
	// because native FRR has entered EVPN mode, but hardware is still unverified.
	if db.HGet(t.Context(), "BGP_NEIGHBOR|default|192.0.2.2", "admin_status").Val() != "down" {
		t.Fatal("initialization enabled parent")
	}
	config := evpnTestFRR + " address-family l2vpn evpn\n  advertise-all-vni\n exit-address-family\n"
	ctx = evpnTestCommands(t, config, nil)
	mapping := evpnTestRequest("VLANVNI", evpnTestMap)
	mapping.OwnerID = "mapping-owner"
	foreign := *mapping
	foreign.OwnerID = "replacement-owner"
	if _, st := m.EnsureNetworkResource(ctx, &foreign); st == nil {
		t.Fatal("foreign mapping authorized by global initialization")
	}
	out, st = m.EnsureNetworkResource(ctx, mapping)
	if st != nil || out == nil || !out.PersistenceVerified || out.RuntimeVerified {
		t.Fatalf("mapping after initialization: %+v %v", out, st)
	}
	snapshot, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var global evpnGlobalSpec
	if err := json.Unmarshal(r.Spec, &global); err != nil {
		t.Fatal(err)
	}
	if err := evpnMappingActivationReady(ctx, m, snapshot, []byte(strings.Replace(evpnTestFRR+evpnTestVNI, " address-family l2vpn evpn\n", " address-family l2vpn evpn\n  advertise-all-vni\n", 1)), global.Mappings); err == nil {
		t.Fatal("missing hardware accepted for activation")
	}
	for name, rows := range evpnASICFixture().db {
		for key, row := range rows {
			if err := m.clientPool[name].HSet(t.Context(), key, row).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx = evpnTestCommands(t, strings.Replace(evpnTestFRR+evpnTestVNI, " address-family l2vpn evpn\n", " address-family l2vpn evpn\n  advertise-all-vni\n", 1), nil)
	out, st = m.GetNetworkResource(ctx, r)
	if st != nil || out == nil || !out.RuntimeVerified {
		t.Fatalf("initialized runtime after convergence: %+v %v", out, st)
	}
}

func TestEVPNInitializedGlobalDeclarationCannotDrift(t *testing.T) {
	m, _ := evpnRedisFixture(t)
	r := evpnInitializationRequest(t)
	ctx := evpnTestCommands(t, evpnTestFRR, nil)
	if _, st := m.EnsureNetworkResource(ctx, r); st != nil {
		t.Fatal(st)
	}
	r.Spec = []byte(strings.ReplaceAll(string(r.Spec), "mapping-owner", "replacement-owner"))
	if _, st := m.EnsureNetworkResource(ctx, r); st == nil {
		t.Fatal("global declaration changed without ownership check")
	}
}

func TestEVPNInitializationRejectsNativeActiveNeighbors(t *testing.T) {
	for _, config := range []string{
		strings.Replace(evpnTestFRR, " neighbor 192.0.2.2 shutdown\n", "", 1),
		evpnTestFRR + " neighbor 192.0.2.99 remote-as 65099\n",
		evpnTestFRR + " address-family l2vpn evpn\n  neighbor 192.0.2.2 activate\n exit-address-family\n",
		evpnTestFRR + "!\nrouter bgp 65099 vrf VrfForeign\n neighbor 203.0.113.1 remote-as 65098\n",
		evpnTestFRR + " address-family l2vpn evpn\n  vni 999\n   rd 65001:999\n  exit-vni\n exit-address-family\n",
	} {
		m, _ := evpnRedisFixture(t)
		before, _, err := m.vlanChangeSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, st := m.EnsureNetworkResource(evpnTestCommands(t, config, nil), evpnInitializationRequest(t)); st == nil {
			t.Fatal("unsafe native state accepted")
		}
		after, _, err := m.vlanChangeSnapshot(t.Context())
		if err != nil || vlanAuthorityHash(before) != vlanAuthorityHash(after) {
			t.Fatal("failed preflight changed config")
		}
	}
}

// An EVPN advertisement follows the L2VNIs of the switch: a Subnet that is
// added or deleted changes its mappings. Today the switchlet keeps the first
// set forever, even while every peer is Down, so the generation with the
// other set is refused and rolled back. Remove the skip with the fix, and then
// also change step 6 of the lab scenario 056.
func TestEVPNGlobalMappingsFollowTheL2VNIs(t *testing.T) {
	t.Skip("known bug (issue 61): the switchlet refuses every change of an applied EVPN mapping set")
	both := evpnInitializationRequest(t)
	var spec evpnGlobalSpec
	if err := json.Unmarshal(both.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	second := spec.Mappings[0]
	second.Name, second.UID, second.VLANID, second.VNI, second.RouteDistinguisher = "second", "second-owner", 20, 200, "65001:200"
	second.ImportRouteTargets, second.ExportRouteTargets = []string{"65001:200"}, []string{"65001:200"}
	spec.Mappings = append(spec.Mappings, second)
	spec.MappingRefs = append(spec.MappingRefs, struct {
		Name string `json:"name"`
	}{Name: "second"})
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	both.Spec = raw
	one := evpnInitializationRequest(t)
	for _, tc := range []struct {
		name          string
		before, after *swtypes.NetworkRequest
	}{
		{"a Subnet is added", one, both},
		{"a Subnet is deleted", both, one},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, db := evpnRedisFixture(t)
			if err := db.HSet(t.Context(), "VLAN|Vlan20", "vlanid", "20").Err(); err != nil {
				t.Fatal(err)
			}
			// The only neighbor is shut down: nothing is advertised yet.
			ctx := evpnTestCommands(t, evpnTestFRR, nil)
			if _, st := m.EnsureNetworkResource(ctx, tc.before); st != nil {
				t.Fatalf("first mapping set: %v", st)
			}
			if _, st := m.EnsureNetworkResource(ctx, tc.after); st != nil {
				t.Fatalf("changed mapping set: %v", st)
			}
		})
	}
}
