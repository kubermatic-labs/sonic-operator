// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func l2vni(vlan uint32) api.SwitchConfigVLAN {
	rt := api.RouteIdentifier(fmt.Sprintf("65001:%d", vlan))
	return api.SwitchConfigVLAN{ID: vlan, L2VNI: &api.SwitchConfigL2VNI{VNI: 1000 + vlan, RouteDistinguisher: rt, Advertise: true,
		ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt, rt + "1"}}}
}

// overlaySwitchConfig is a leaf with the L2VNIs of VLAN 10 and 20, a Leaf
// EVPN peer for VLAN 20 and a DHCP relay on VLAN 100.
func overlaySwitchConfig() *api.SwitchConfig {
	return &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "uid-1", Generation: 7}, Spec: api.SwitchConfigSpec{
		SchemaVersion: 1,
		VLANs:         []api.SwitchConfigVLAN{l2vni(20), l2vni(10), {ID: 100, DHCPRelay: &api.SwitchConfigDHCPRelay{IPv4Servers: []string{"192.0.2.10"}}}},
		L3Interfaces:  []api.SwitchConfigL3Interface{{Name: "Vlan100", VRF: "VrfBlue", Addresses: []api.NetworkInterfaceAddress{"10.0.0.1/24"}}},
		VRFs:          []api.SwitchConfigVRF{{Name: "VrfBlue"}},
		BGPPeers:      []api.SwitchConfigBGPPeer{{Address: "192.0.2.2", LocalAddress: "192.0.2.1", RemoteASN: 65100, AdminState: api.AdminStateDown}},
		VXLAN:         &api.SwitchConfigVXLAN{TunnelName: "vtep1", SourceAddress: "192.0.2.1", EVPNNVO: "nvo1", EVPNAdminState: api.AdminStateUp},
		EVPNPeers: []api.SwitchConfigEVPNPeer{{Address: "192.0.2.2", LocalAddress: "192.0.2.1", Role: "Leaf", AdminState: api.AdminStateDown,
			ImportRouteTargets: []api.RouteIdentifier{"65001:20"}, ExportRouteTargets: []api.RouteIdentifier{"65001:20", "65001:201"}}},
	}}
}

func translated(t *testing.T, sc *api.SwitchConfig) (sources []string, specs map[string]string) {
	t.Helper()
	d, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	specs = map[string]string{}
	for _, e := range d.Entries {
		sources = append(sources, e.Source)
		specs[e.Source] = string(e.Network.Spec)
	}
	return sources, specs
}

// Each entry comes after the ones the switchlet needs for it: a VLAN before its
// VLAN interface and L2VNI, the tunnel before EVPN, and EVPN before the L2VNIs,
// whose RD and route targets FRR ignores otherwise.
func TestTranslateOverlayOrder(t *testing.T) {
	sources, _ := translated(t, overlaySwitchConfig())
	want := []string{"VLAN/10", "VLAN/20", "VLAN/100", "VRF/VrfBlue", "L3Interface/Vlan100", "BGPPeer/default/192.0.2.2", "VXLANTunnel/vtep1",
		"EVPN/default", "VLANVNI/vtep1/10", "VLANVNI/vtep1/20", "EVPNPeer/default/192.0.2.2", "DHCPRelay/100"}
	if !slices.Equal(sources, want) {
		t.Fatalf("\n got %v\nwant %v", sources, want)
	}
}

// The switchlet binds the EVPN entry to its mapping snapshots and refuses others
// later, so a new generation must repeat them byte for byte.
func TestTranslateOverlayIsStableAcrossGenerations(t *testing.T) {
	_, first := translated(t, overlaySwitchConfig())
	later := overlaySwitchConfig()
	later.Generation, later.UID = 99, "uid-2"
	slices.Reverse(later.Spec.VLANs)
	_, second := translated(t, later)
	for source, spec := range first {
		if second[source] != spec {
			t.Errorf("%s changed:\n%s\n%s", source, spec, second[source])
		}
	}
	var evpn struct {
		Mappings []struct {
			Name, UID string
			VLANID    uint32
		}
	}
	if err := json.Unmarshal([]byte(first["EVPN/default"]), &evpn); err != nil || len(evpn.Mappings) != 2 {
		t.Fatalf("%v %s", err, first["EVPN/default"])
	}
	if m := evpn.Mappings[0]; m.VLANID != 10 || m.UID != OwnerID("VLANVNI", "vtep1/10") {
		t.Fatalf("the mapping UID must be the owner of the VLANVNI entry: %+v", m)
	}
}

func TestTranslateOverlayWithoutSwitchEVPN(t *testing.T) {
	sc := overlaySwitchConfig()
	sc.Spec.VXLAN.EVPNAdminState = api.AdminStateDown
	if sources, _ := translated(t, sc); !slices.Contains(sources, "EVPN/default") {
		t.Fatal("Down with advertised L2VNIs must be sent")
	}
	for i := range sc.Spec.VLANs {
		if v := sc.Spec.VLANs[i].L2VNI; v != nil {
			v.Advertise = false
		}
	}
	if sources, _ := translated(t, sc); slices.Contains(sources, "EVPN/default") || !slices.Contains(sources, "VXLANTunnel/vtep1") {
		t.Fatalf("only the tunnel is configured: %v", sources)
	}
}

// A VLAN that the generation does not manage is never written, also when it
// is listed for its L2VNI or relay.
func TestTranslateObservedVLANIsNotWritten(t *testing.T) {
	for name, observed := range map[string]api.SwitchConfigObservedTable{
		"key": {Table: "VLAN", Keys: []api.OwnershipKey{"Vlan10", "Vlan100"}}, "table": {Table: "VLAN"},
	} {
		sc := overlaySwitchConfig()
		sc.Spec.Ownership = &api.SwitchConfigOwnership{Observed: []api.SwitchConfigObservedTable{observed}}
		sources, _ := translated(t, sc)
		if slices.Contains(sources, "VLAN/10") || slices.Contains(sources, "VLAN/100") || slices.Contains(sources, "VLAN/20") != (name == "key") ||
			!slices.Contains(sources, "VLANVNI/vtep1/10") || !slices.Contains(sources, "DHCPRelay/100") {
			t.Errorf("%s: %v", name, sources)
		}
		sc.Spec.Ports = []api.SwitchConfigPort{{Name: "Ethernet0", VLANs: &api.SwitchConfigVLANMembership{Tagged: []api.VLANRange{"10"}}}}
		if _, err := Translate(sc, 0, nil); err == nil || !strings.Contains(err.Error(), "VLAN 10 has the member Ethernet0") {
			t.Errorf("%s: member of an observed VLAN: %v", name, err)
		}
	}
}

// What the SwitchConfig lost is refused by name.
func TestTranslateOverlayRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mod        func(*api.SwitchConfigSpec)
	}{
		{"no tunnel", "vlans[10].l2vni needs the vxlan section", func(s *api.SwitchConfigSpec) { s.VXLAN = nil }},
		{"nothing advertised", "no vlans[].l2vni has advertise", func(s *api.SwitchConfigSpec) { s.VLANs[0].L2VNI.Advertise, s.VLANs[1].L2VNI.Advertise = false, false }},
		{"no BGP peer", "evpnPeers[192.0.2.2]: bgpPeers has no such peer", func(s *api.SwitchConfigSpec) { s.BGPPeers = nil }},
		{"BGP peer of another VRF", "bgpPeers has no such peer in the default VRF", func(s *api.SwitchConfigSpec) { s.BGPPeers[0].VRF = "VrfBlue" }},
		{"other local address", "localAddress 192.0.2.1 differs", func(s *api.SwitchConfigSpec) { s.BGPPeers[0].LocalAddress = "192.0.2.9" }},
		{"unknown route target", "import route target 65001:999 belongs to no vlans[].l2vni", func(s *api.SwitchConfigSpec) { s.EVPNPeers[0].ImportRouteTargets[0] = "65001:999" }},
		{"part of an L2VNI", "export route target 65001:201 is missing", func(s *api.SwitchConfigSpec) {
			s.EVPNPeers[0].ExportRouteTargets = s.EVPNPeers[0].ExportRouteTargets[:1]
		}},
		{"other direction", "route target 65001:201 is no import route target", func(s *api.SwitchConfigSpec) {
			s.EVPNPeers[0].ImportRouteTargets = append(s.EVPNPeers[0].ImportRouteTargets, "65001:201")
		}},
		{"no route targets", "needs the route targets of at least one", func(s *api.SwitchConfigSpec) {
			s.EVPNPeers[0].ImportRouteTargets, s.EVPNPeers[0].ExportRouteTargets = nil, nil
		}},
		{"shared route target", "belongs to the L2VNIs of VLAN 10 and VLAN 20", func(s *api.SwitchConfigSpec) { s.VLANs[1].L2VNI.ImportRouteTargets[0] = "65001:20" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := overlaySwitchConfig()
			tc.mod(&sc.Spec)
			if _, err := Translate(sc, 0, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q: %v", tc.want, err)
			}
		})
	}
}

// A generation with more entries than the limits allow is
// refused before anything is written, with the reason for it.
func TestTranslateOverlayLimits(t *testing.T) {
	peers := func(n int) *api.SwitchConfig {
		sc := overlaySwitchConfig()
		sc.Spec.BGPPeers, sc.Spec.EVPNPeers = nil, nil
		for i := range n {
			addr := api.NetworkIP(fmt.Sprintf("192.0.2.%d", 10+i))
			sc.Spec.BGPPeers = append(sc.Spec.BGPPeers, api.SwitchConfigBGPPeer{Address: addr, LocalAddress: "192.0.2.1", RemoteASN: 65100})
			sc.Spec.EVPNPeers = append(sc.Spec.EVPNPeers, api.SwitchConfigEVPNPeer{Address: addr, LocalAddress: "192.0.2.1", Role: "Transit", AdminState: api.AdminStateDown, ImportRouteTargets: []api.RouteIdentifier{"65001:10"}, ExportRouteTargets: []api.RouteIdentifier{"65001:10"}})
		}
		return sc
	}
	vnis := func(n int) *api.SwitchConfig {
		sc := overlaySwitchConfig()
		sc.Spec.VLANs, sc.Spec.EVPNPeers = nil, nil
		for i := range n {
			sc.Spec.VLANs = append(sc.Spec.VLANs, l2vni(uint32(1000+i)))
		}
		return sc
	}
	for _, tc := range []struct {
		fits, over *api.SwitchConfig
		want       string
	}{
		{peers(6), peers(7), "9 EVPN entries (vxlan, its EVPN advertisement and 7 evpnPeers; at most 8"},
		{vnis(64), vnis(65), "65 vlans[].l2vni (at most 64"},
	} {
		translated(t, tc.fits)
		var u *UnsupportedError
		if _, err := Translate(tc.over, 0, nil); !errors.As(err, &u) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want %q: %v", tc.want, err)
		}
	}
}

// A Leaf peer for as many L2VNIs as a generation can have carries one mapping
// for each, and a Transit peer keeps all of its route targets.
func TestTranslatePeerWith64RouteTargets(t *testing.T) {
	sc := overlaySwitchConfig()
	sc.Spec.VLANs = nil
	var rts []api.RouteIdentifier
	for i := range maxL2VNIs {
		v := l2vni(uint32(1000 + i))
		v.L2VNI.ExportRouteTargets = slices.Clone(v.L2VNI.ImportRouteTargets)
		sc.Spec.VLANs = append(sc.Spec.VLANs, v)
		rts = append(rts, v.L2VNI.ImportRouteTargets...)
	}
	sc.Spec.EVPNPeers[0].ImportRouteTargets, sc.Spec.EVPNPeers[0].ExportRouteTargets = rts, rts
	sc.Spec.BGPPeers = append(sc.Spec.BGPPeers, api.SwitchConfigBGPPeer{Address: "192.0.2.3", LocalAddress: "192.0.2.1", RemoteASN: 65100, AdminState: api.AdminStateDown})
	sc.Spec.EVPNPeers = append(sc.Spec.EVPNPeers, api.SwitchConfigEVPNPeer{Address: "192.0.2.3", LocalAddress: "192.0.2.1", Role: "Transit", AdminState: api.AdminStateDown,
		ImportRouteTargets: rts, ExportRouteTargets: rts})
	_, specs := translated(t, sc)
	var leaf, transit evpnPeerRequest
	if err := json.Unmarshal([]byte(specs["EVPNPeer/default/192.0.2.2"]), &leaf); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(specs["EVPNPeer/default/192.0.2.3"]), &transit); err != nil {
		t.Fatal(err)
	}
	if len(leaf.Mappings) != 64 || len(leaf.MappingRefs) != 64 {
		t.Errorf("Leaf peer: %d mappings, %d references", len(leaf.Mappings), len(leaf.MappingRefs))
	}
	if !slices.Equal(transit.ImportRouteTargets, rts) || !slices.Equal(transit.ExportRouteTargets, rts) {
		t.Errorf("Transit peer: %v / %v", transit.ImportRouteTargets, transit.ExportRouteTargets)
	}
}
