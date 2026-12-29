// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// selectorFixture is a leaf whose EVPN objects select mappings by label.
func selectorFixture(mappings int) *compileFixture {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
	f.add("VXLANTunnel", &api.SwitchVXLANTunnel{ObjectMeta: om("vtep"), Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.0.1", EVPNNVO: "nvo"}})
	f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om("spine"), Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, Address: "10.1.0.0", RemoteASN: 65000, LocalAddress: "10.1.0.1", AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}})
	// One explicitly referenced mapping next to the selected ones.
	f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("admin-vni"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 10, VNI: 10010,
		RouteDistinguisher: "10.255.0.1:10", ImportRouteTargets: []api.RouteIdentifier{"65000:10010"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10010"}}})
	refs := []api.NetworkSwitchReference{{Name: "admin-vni"}}
	for i := range mappings {
		vlan := uint32(1000 + i)
		rt := api.RouteIdentifier(fmt.Sprintf("65000:%d", 100000+i))
		m := &api.SwitchVLANVNI{ObjectMeta: om(fmt.Sprintf("subnet-%02d", i)), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: vlan, VNI: 100000 + uint32(i),
			RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.255.0.1:%d", vlan)), ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
		m.Labels = map[string]string{api.IntentKindLabel: "Subnet"}
		f.addSubnetProduct(m)
	}
	// A selected mapping that cannot compile, and one that is not selected.
	broken := &api.SwitchVLANVNI{ObjectMeta: om("subnet-broken"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "other", VLANID: 3000, VNI: 300000,
		RouteDistinguisher: "10.255.0.1:3000", ImportRouteTargets: []api.RouteIdentifier{"65000:300000"}, ExportRouteTargets: []api.RouteIdentifier{"65000:300000"}}}
	broken.Labels = map[string]string{api.IntentKindLabel: "Subnet"}
	f.addSubnetProduct(broken)
	f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("unselected"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 3001, VNI: 300001,
		RouteDistinguisher: "10.255.0.1:3001", ImportRouteTargets: []api.RouteIdentifier{"65000:300001"}, ExportRouteTargets: []api.RouteIdentifier{"65000:300001"}}})
	f.add("EVPN", &api.SwitchEVPN{ObjectMeta: om("evpn"), Spec: api.SwitchEVPNSpec{NetworkResourceSpec: manage, Tunnel: "vtep", AdminState: api.AdminStateUp, MappingRefs: refs, MappingSelector: selector}})
	f.add("EVPNPeer", &api.SwitchEVPNPeer{ObjectMeta: om("spine-evpn"), Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Leaf", Address: "10.1.0.0", RemoteASN: 65000, LocalAddress: "10.1.0.1",
		AdminState: api.AdminStateUp, MappingRefs: refs, MappingSelector: selector}})
	return f
}

// addSubnetProduct adds a SwitchVLANVNI that the SwitchConfig reconciler
// verified as the product of an existing Subnet.
func (f *compileFixture) addSubnetProduct(m *api.SwitchVLANVNI) {
	f.add("VLANVNI", m)
	f.sources[len(f.sources)-1].SubnetProduct = true
}

// fullPeerFixture is selectorFixture for tests of the route target limit of
// an EVPN peer: the platform's mapping has two route targets and is the only
// mapping next to the selected ones, so the peer is full before the switch is
// at its limit of L2VNIs.
func fullPeerFixture(mappings int) *compileFixture {
	f := selectorFixture(mappings)
	f.sources = slices.DeleteFunc(f.sources, func(s compileSource) bool { return s.Obj.GetName() == "unselected" })
	for _, s := range f.sources {
		if m, ok := s.Obj.(*api.SwitchVLANVNI); ok && m.Name == "admin-vni" {
			m.Spec.ImportRouteTargets = []api.RouteIdentifier{"65000:10010", "65000:20010"}
			m.Spec.ExportRouteTargets = m.Spec.ImportRouteTargets
		}
	}
	return f
}

func TestSwitchConfigCompileMappingSelector(t *testing.T) {
	r := compileSwitchConfig(1, selectorFixture(3).sources, fixtureResolver)
	for _, id := range []string{"EVPN/evpn", "EVPNPeer/spine-evpn", "BGPPeer/spine"} {
		if o := r.Outcomes[id]; !o.Compiled {
			t.Fatalf("%s not compiled: %+v", id, o)
		}
	}
	if o := r.Outcomes["VLANVNI/subnet-broken"]; o.Compiled {
		t.Fatalf("broken mapping compiled: %+v", o)
	}
	advertised := map[uint32]bool{}
	for _, v := range r.Spec.VLANs {
		if v.L2VNI != nil && v.L2VNI.Advertise {
			advertised[v.ID] = true
		}
	}
	for _, id := range []uint32{10, 1000, 1001, 1002} {
		if !advertised[id] {
			t.Errorf("VLAN %d is not advertised: %v", id, advertised)
		}
	}
	if advertised[3001] {
		t.Errorf("an unselected mapping is advertised")
	}
	peer := r.Spec.EVPNPeers[0]
	want := []api.RouteIdentifier{"65000:100000", "65000:100001", "65000:100002", "65000:10010"}
	if fmt.Sprint(peer.ImportRouteTargets) != fmt.Sprint(want) || fmt.Sprint(peer.ExportRouteTargets) != fmt.Sprint(want) {
		t.Errorf("peer route targets = %v / %v, want %v", peer.ImportRouteTargets, peer.ExportRouteTargets, want)
	}

	// Determinism: the input order does not matter.
	f := selectorFixture(3)
	reversed := make([]compileSource, len(f.sources))
	for i, s := range f.sources {
		reversed[len(f.sources)-1-i] = s
	}
	again := compileSwitchConfig(1, reversed, fixtureResolver)
	if !specEqual(&again.Spec, &r.Spec) {
		t.Errorf("compiling in another order changed the spec")
	}
}

func TestSwitchConfigCompileMappingSelectorOverflowDropsMappingNotPeer(t *testing.T) {
	// Two route targets of the platform plus 63 selected mappings: 65 route
	// targets, one over the schema version 1 limit of an EVPN peer.
	r := compileSwitchConfig(1, fullPeerFixture(63).sources, fixtureResolver)
	if o := r.Outcomes["EVPNPeer/spine-evpn"]; !o.Compiled {
		t.Fatalf("the peer must stay compiled: %+v", o)
	}
	if len(r.Spec.EVPNPeers) != 1 || len(r.Spec.EVPNPeers[0].ImportRouteTargets) != maxEVPNPeerRouteTargets {
		t.Fatalf("peer = %+v", r.Spec.EVPNPeers)
	}
	last := r.Outcomes["VLANVNI/subnet-62"]
	if last.Compiled || last.Reason != compiledReasonNotRepresentable || !strings.Contains(last.Message, "limit of 64 import and 64 export route targets") {
		t.Fatalf("the mapping in the highest VLAN must be left out: %+v", last)
	}
	for _, v := range r.Spec.VLANs {
		if v.ID == 1062 && v.L2VNI != nil {
			t.Fatalf("the dropped mapping's L2VNI is still in the spec")
		}
	}
	if o := r.Outcomes["VLANVNI/subnet-61"]; !o.Compiled {
		t.Fatalf("mappings that fit stay compiled: %+v", o)
	}
}

// The largest generation the compiler emits is one that the switchlet
// translates: 64 L2VNIs, all of them on the peer. The switchlet refuses a
// generation with more as a whole, so the compiler leaves out the newest
// Subnet mapping instead.
func TestSwitchConfigCompileFillsAGenerationTheSwitchletAccepts(t *testing.T) {
	translate := func(spec api.SwitchConfigSpec) error {
		_, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: spec}, 0, nil)
		return err
	}
	l2vnis := func(spec api.SwitchConfigSpec) (n int) {
		for _, v := range spec.VLANs {
			if v.L2VNI != nil {
				n++
			}
		}
		return n
	}

	f := selectorFixture(63)
	unselected := func(s compileSource) bool { return s.Obj.GetName() == "unselected" }
	r := compileSwitchConfig(1, slices.DeleteFunc(slices.Clone(f.sources), unselected), fixtureResolver)
	if o := r.Outcomes["VLANVNI/subnet-62"]; !o.Compiled {
		t.Fatalf("one platform mapping and 63 Subnets must fit: %+v", o)
	}
	if n := l2vnis(r.Spec); n != maxGenerationL2VNIs || len(r.Spec.EVPNPeers) != 1 ||
		len(r.Spec.EVPNPeers[0].ImportRouteTargets) != maxEVPNPeerRouteTargets || len(r.Spec.EVPNPeers[0].ExportRouteTargets) != maxEVPNPeerRouteTargets {
		t.Fatalf("%d L2VNIs, peers %+v", n, r.Spec.EVPNPeers)
	}
	if err := translate(r.Spec); err != nil {
		t.Fatalf("the switchlet refuses a full generation: %v", err)
	}

	// A platform mapping that no peer references uses no route target, but it
	// is one more L2VNI.
	r = compileSwitchConfig(1, f.sources, fixtureResolver)
	if o := r.Outcomes["VLANVNI/subnet-62"]; o.Compiled || o.Reason != compiledReasonNotRepresentable || !strings.Contains(o.Message, "limit of 64 L2VNIs") {
		t.Fatalf("the newest Subnet mapping must be left out: %+v", o)
	}
	for _, id := range []string{"VLANVNI/subnet-61", "VLANVNI/unselected", "EVPN/evpn", "EVPNPeer/spine-evpn"} {
		if o := r.Outcomes[id]; !o.Compiled {
			t.Errorf("%s must stay compiled: %+v", id, o)
		}
	}
	if n := l2vnis(r.Spec); n != maxGenerationL2VNIs || slices.Contains(r.Spec.EVPNPeers[0].ImportRouteTargets, "65000:100062") {
		t.Fatalf("%d L2VNIs, peer %+v", n, r.Spec.EVPNPeers[0])
	}
	// One more L2VNI is what the switchlet refuses: maxGenerationL2VNIs must
	// follow its limit.
	r.Spec.VLANs = append(r.Spec.VLANs, evpnVLAN(3500, 350000))
	if err := translate(r.Spec); err == nil || !strings.Contains(err.Error(), "65 vlans[].l2vni (at most 64") {
		t.Fatalf("the switchlet's limit differs from the compiler's: %v", err)
	}
}

// Explicit route targets and explicit mappings are never left out: a peer
// with more than 64 in one direction is excluded.
func TestSwitchConfigCompileEVPNPeerExplicitRouteTargetLimit(t *testing.T) {
	rts := func(first, n int) (out []api.RouteIdentifier) {
		for i := range n {
			out = append(out, api.RouteIdentifier(fmt.Sprintf("65000:%d", first+i)))
		}
		return out
	}
	// leaf references mappings with 63 route targets in each direction, and one
	// more mapping with the given number of them. transit lists as many.
	leaf := func(imports, exports int) *compileFixture {
		f := selectorOnlyFixture()
		manage := f.common(api.NetworkManagementPolicyManage)
		peer := &f.sources[len(f.sources)-1].Obj.(*api.SwitchEVPNPeer).Spec
		peer.MappingSelector = nil
		add := func(i int, in, out []api.RouteIdentifier) {
			name := fmt.Sprintf("platform-%d", i)
			vlan := uint32(100 + i)
			f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om(name), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: vlan, VNI: 1000 + vlan,
				RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.255.0.1:%d", vlan)), ImportRouteTargets: in, ExportRouteTargets: out}})
			peer.MappingRefs = append(peer.MappingRefs, api.NetworkSwitchReference{Name: name})
		}
		for i := range 7 {
			add(i, rts(1000*(i+1), 8), rts(1000*(i+1), 8))
		}
		add(7, rts(8000, 7), rts(8000, 7))
		add(8, rts(9000, imports), rts(9000, exports))
		return f
	}
	transit := func(imports, exports int) *compileFixture {
		f := selectorOnlyFixture()
		peer := &f.sources[len(f.sources)-1].Obj.(*api.SwitchEVPNPeer).Spec
		peer.Role, peer.MappingSelector = "Transit", nil
		peer.ImportRouteTargets, peer.ExportRouteTargets = rts(1000, 63+imports), rts(1000, 63+exports)
		return f
	}
	for name, fixture := range map[string]func(int, int) *compileFixture{"Leaf": leaf, "Transit": transit} {
		r := compileSwitchConfig(1, fixture(1, 1).sources, fixtureResolver)
		if o := r.Outcomes["EVPNPeer/spine-evpn"]; !o.Compiled || len(r.Spec.EVPNPeers) != 1 ||
			len(r.Spec.EVPNPeers[0].ImportRouteTargets) != 64 || len(r.Spec.EVPNPeers[0].ExportRouteTargets) != 64 {
			t.Errorf("%s: 64 import and 64 export route targets must compile: %+v", name, o)
		}
		if name == "Transit" {
			continue // the SwitchEVPNPeer itself has at most 64 explicit ones
		}
		for _, over := range [][2]int{{2, 1}, {1, 2}} {
			r = compileSwitchConfig(1, fixture(over[0], over[1]).sources, fixtureResolver)
			if o := r.Outcomes["EVPNPeer/spine-evpn"]; o.Compiled || o.Reason != compiledReasonNotRepresentable || len(r.Spec.EVPNPeers) != 0 ||
				o.Message != "an EVPN peer has at most 64 import and 64 export route targets in schema version 1" {
				t.Errorf("%s with %v over 63: %+v", name, over, o)
			}
		}
	}
}

func TestSwitchConfigCompileMappingSelectorOverflowKeepsOlderMappings(t *testing.T) {
	// Two platform route targets plus 62 running Subnet mappings on VLANs
	// 1001-1062 fill the peer. A Subnet created later gets the freed VLAN
	// 1000 again: it must be the one left out, not the running mapping in
	// the highest VLAN.
	f := fullPeerFixture(63)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, s := range f.sources {
		m, ok := s.Obj.(*api.SwitchVLANVNI)
		if !ok || !strings.HasPrefix(m.Name, "subnet-") || m.Name == "subnet-broken" {
			continue
		}
		created := base.Add(time.Duration(m.Spec.VLANID-1000) * time.Hour)
		if m.Spec.VLANID == 1000 {
			created = base.Add(100 * time.Hour)
		}
		m.CreationTimestamp = metav1.NewTime(created)
	}
	r := compileSwitchConfig(1, f.sources, fixtureResolver)
	if o := r.Outcomes["EVPNPeer/spine-evpn"]; !o.Compiled {
		t.Fatalf("the peer must stay compiled: %+v", o)
	}
	if o := r.Outcomes["VLANVNI/subnet-62"]; !o.Compiled {
		t.Fatalf("the running mapping on VLAN 1062 was displaced by a newer one: %+v", o)
	}
	if o := r.Outcomes["VLANVNI/subnet-00"]; o.Compiled || o.Reason != compiledReasonNotRepresentable {
		t.Fatalf("the newest mapping must be left out: %+v", o)
	}
	for _, v := range r.Spec.VLANs {
		if v.ID == 1062 && v.L2VNI == nil {
			t.Fatalf("the running mapping's L2VNI was removed")
		}
		if v.ID == 1000 && v.L2VNI != nil {
			t.Fatalf("the newest mapping's L2VNI is in the spec")
		}
	}
}

func TestMappingSelectorValidation(t *testing.T) {
	if _, err := mappingSelector(&metav1.LabelSelector{}); err == nil {
		t.Fatal("an empty selector selects every mapping and must be refused")
	}
	if _, err := mappingSelector(&metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Bogus"}}}); err == nil {
		t.Fatal("an invalid selector must be refused")
	}
	evpn := &api.SwitchEVPN{ObjectMeta: metav1.ObjectMeta{Name: "e", UID: "u"}, Spec: api.SwitchEVPNSpec{
		NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "s"}, ManagementPolicy: api.NetworkManagementPolicyManage},
		Tunnel:              "vtep", AdminState: api.AdminStateUp, MappingSelector: &metav1.LabelSelector{}}}
	if _, _, err := networkDesired("EVPN", evpn); err == nil {
		t.Fatal("networkDesired accepted an empty selector")
	}
	evpn.Spec.MappingSelector = &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
	if _, _, err := networkDesired("EVPN", evpn); err != nil {
		t.Fatalf("Up with only a selector: %v", err)
	}
}

func TestIntentObjectName(t *testing.T) {
	if intentObjectName("subnet", "a-b", "c") == intentObjectName("subnet", "a", "b-c") {
		t.Fatal("different parts yield the same name")
	}
	if got := intentObjectName("subnet", "a", "leaf1"); !strings.HasPrefix(got, "subnet-a-leaf1-") || len(got) != len("subnet-a-leaf1-")+10 {
		t.Fatalf("name %q", got)
	}
	long := intentObjectName("subnet", strings.Repeat("a", 250), "leaf1")
	if len(long) > 253 || !strings.HasPrefix(long, "subnet-aaa") {
		t.Fatalf("long name %q", long)
	}
}

// selectorOnlyFixture is a leaf whose only EVPN policy for its shared
// underlay neighbor is a mappingSelector, with the given mappings.
func selectorOnlyFixture(mappings ...*api.SwitchVLANVNI) *compileFixture {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
	f.add("VXLANTunnel", &api.SwitchVXLANTunnel{ObjectMeta: om("vtep"), Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.0.1", EVPNNVO: "nvo"}})
	f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om("spine"), Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, Address: "10.1.0.0", RemoteASN: 65000, LocalAddress: "10.1.0.1", AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}})
	for _, m := range mappings {
		m.Spec.NetworkResourceSpec = manage
		f.addSubnetProduct(m)
	}
	f.add("EVPNPeer", &api.SwitchEVPNPeer{ObjectMeta: om("spine-evpn"), Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Leaf", Address: "10.1.0.0", RemoteASN: 65000, LocalAddress: "10.1.0.1",
		AdminState: api.AdminStateUp, MappingSelector: selector}})
	return f
}

func subnetMapping(name, tunnel string, vlan uint32) *api.SwitchVLANVNI {
	rt := api.RouteIdentifier(fmt.Sprintf("65000:%d", 100000+vlan))
	m := &api.SwitchVLANVNI{ObjectMeta: om(name), Spec: api.SwitchVLANVNISpec{Tunnel: api.RedundancyName(tunnel), VLANID: vlan, VNI: 100000 + vlan,
		RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.255.0.1:%d", vlan)), ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
	m.Labels = map[string]string{api.IntentKindLabel: "Subnet"}
	return m
}

func TestSwitchConfigCompileSelectorWithoutMappingKeepsSharedNeighborDown(t *testing.T) {
	// A selector that selects nothing is no explicit EVPN policy: neither the
	// shared underlay neighbor nor the EVPN peer may be activated with an
	// empty route target policy.
	r := compileSwitchConfig(1, selectorOnlyFixture().sources, fixtureResolver)
	if o := r.Outcomes["BGPPeer/spine"]; o.Compiled || o.Reason != compiledReasonDependencyMissing {
		t.Fatalf("shared neighbor activated without any selected mapping: %+v", o)
	}
	if o := r.Outcomes["EVPNPeer/spine-evpn"]; o.Compiled {
		t.Fatalf("EVPN peer compiled without any mapping: %+v", o)
	}
	if len(r.Spec.EVPNPeers) != 0 {
		t.Fatalf("EVPN peer with empty route targets in the spec: %+v", r.Spec.EVPNPeers)
	}

	// A selected mapping that does not compile leaves the peer without any
	// route target: the EVPN peer is not activated either.
	r = compileSwitchConfig(1, selectorOnlyFixture(subnetMapping("subnet-broken", "other", 1000)).sources, fixtureResolver)
	if o := r.Outcomes["EVPNPeer/spine-evpn"]; o.Compiled || o.Reason != compiledReasonDependencyMissing {
		t.Fatalf("EVPN peer compiled with no compiled mapping: %+v", o)
	}
	if len(r.Spec.EVPNPeers) != 0 {
		t.Fatalf("EVPN peer with empty route targets in the spec: %+v", r.Spec.EVPNPeers)
	}

	// With a selected, compiled mapping both are activated.
	r = compileSwitchConfig(1, selectorOnlyFixture(subnetMapping("subnet-a", "vtep", 1000)).sources, fixtureResolver)
	for _, id := range []string{"BGPPeer/spine", "EVPNPeer/spine-evpn"} {
		if o := r.Outcomes[id]; !o.Compiled {
			t.Fatalf("%s not compiled: %+v", id, o)
		}
	}
	if len(r.Spec.EVPNPeers) != 1 || fmt.Sprint(r.Spec.EVPNPeers[0].ImportRouteTargets) != "[65000:101000]" {
		t.Fatalf("EVPN peers = %+v", r.Spec.EVPNPeers)
	}
}

func TestSwitchConfigCompileDroppedMappingLeavesNoPeerRouteTarget(t *testing.T) {
	// Two peers. The second one carries two more platform route targets, so
	// the newest selected mapping fits on the first peer but not on the
	// second. Left out of the generation, it must not stay on the first peer.
	f := fullPeerFixture(61)
	manage := f.common(api.NetworkManagementPolicyManage)
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
	f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("admin-vni2"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 11, VNI: 10011,
		RouteDistinguisher: "10.255.0.1:11", ImportRouteTargets: []api.RouteIdentifier{"65000:10011", "65000:20011"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10011", "65000:20011"}}})
	f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om("spine2"), Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, Address: "10.2.0.0", RemoteASN: 65000, LocalAddress: "10.2.0.1", AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}})
	f.add("EVPNPeer", &api.SwitchEVPNPeer{ObjectMeta: om("spine2-evpn"), Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Leaf", Address: "10.2.0.0", RemoteASN: 65000, LocalAddress: "10.2.0.1",
		AdminState: api.AdminStateUp, MappingRefs: []api.NetworkSwitchReference{{Name: "admin-vni"}, {Name: "admin-vni2"}}, MappingSelector: selector}})
	r := compileSwitchConfig(1, f.sources, fixtureResolver)
	dropped := r.Outcomes["VLANVNI/subnet-60"]
	if dropped.Compiled || dropped.Reason != compiledReasonNotRepresentable {
		t.Fatalf("the newest mapping must be left out: %+v", dropped)
	}
	if len(r.Spec.EVPNPeers) != 2 {
		t.Fatalf("EVPN peers = %+v", r.Spec.EVPNPeers)
	}
	for _, p := range r.Spec.EVPNPeers {
		for _, rt := range append(slices.Clone(p.ImportRouteTargets), p.ExportRouteTargets...) {
			if rt == "65000:100060" {
				t.Errorf("peer %s still permits the route target of the left-out mapping: %v / %v", p.Address, p.ImportRouteTargets, p.ExportRouteTargets)
			}
		}
		if len(p.ImportRouteTargets) < 62 {
			t.Errorf("peer %s lost mappings that fit: %v", p.Address, p.ImportRouteTargets)
		}
	}
	for _, v := range r.Spec.VLANs {
		if v.ID == 1060 && v.L2VNI != nil {
			t.Fatalf("the left-out mapping's L2VNI is in the spec")
		}
	}
}

func TestSwitchConfigCompileSelectorIgnoresUnverifiedMappings(t *testing.T) {
	// A SwitchVLANVNI that only carries the intent label, without being the
	// verified product of a Subnet, is not selected: it is neither advertised
	// nor added to the platform's peer, and does not use up route targets.
	f := fullPeerFixture(62)
	manage := f.common(api.NetworkManagementPolicyManage)
	forged := subnetMapping("forged", "vtep", 2000)
	forged.Spec.NetworkResourceSpec = manage
	f.add("VLANVNI", forged)
	// Created before every real Subnet mapping: if it were selected, it
	// would push the newest real one out.
	f.sources[len(f.sources)-1].Obj.SetCreationTimestamp(metav1.NewTime(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)))
	r := compileSwitchConfig(1, f.sources, fixtureResolver)
	for _, v := range r.Spec.VLANs {
		if v.ID == 2000 && v.L2VNI != nil && v.L2VNI.Advertise {
			t.Errorf("the unverified mapping is advertised")
		}
	}
	peer := r.Spec.EVPNPeers[0]
	if slices.Contains(peer.ImportRouteTargets, "65000:102000") || slices.Contains(peer.ExportRouteTargets, "65000:102000") {
		t.Errorf("the unverified mapping's route target is on the platform's peer: %v", peer.ImportRouteTargets)
	}
	if o := r.Outcomes["VLANVNI/subnet-61"]; !o.Compiled {
		t.Errorf("a real Subnet mapping was pushed out by the unverified one: %+v", o)
	}
}

func TestSwitchConfigCompileDroppedMappingIsDroppedFromExplicitRefs(t *testing.T) {
	// As above, the second peer has no room for the newest selected mapping,
	// so it is left out of the generation. A third peer names that mapping in
	// its explicit mappingRefs, and a fourth names only that mapping: neither
	// may permit the route target of a VNI that is not configured.
	f := fullPeerFixture(61)
	manage := f.common(api.NetworkManagementPolicyManage)
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
	f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("admin-vni2"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 11, VNI: 10011,
		RouteDistinguisher: "10.255.0.1:11", ImportRouteTargets: []api.RouteIdentifier{"65000:10011", "65000:20011"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10011", "65000:20011"}}})
	for i, refs := range [][]api.NetworkSwitchReference{
		{{Name: "admin-vni"}, {Name: "admin-vni2"}},
		{{Name: "admin-vni"}, {Name: "subnet-60"}},
		{{Name: "subnet-60"}},
	} {
		n := i + 2
		address, local := api.NetworkIP(fmt.Sprintf("10.%d.0.0", n)), api.NetworkIP(fmt.Sprintf("10.%d.0.1", n))
		f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om(fmt.Sprintf("spine%d", n)), Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, Address: address, RemoteASN: 65000, LocalAddress: local,
			AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateDown}})
		peer := api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Leaf", Address: address, RemoteASN: 65000, LocalAddress: local, AdminState: api.AdminStateUp, MappingRefs: refs}
		if i == 0 {
			peer.MappingSelector = selector
		}
		f.add("EVPNPeer", &api.SwitchEVPNPeer{ObjectMeta: om(fmt.Sprintf("spine%d-evpn", n)), Spec: peer})
	}
	r := compileSwitchConfig(1, f.sources, fixtureResolver)
	dropped := r.Outcomes["VLANVNI/subnet-60"]
	if dropped.Compiled || dropped.Reason != compiledReasonNotRepresentable {
		t.Fatalf("the newest mapping must be left out: %+v", dropped)
	}
	for _, v := range r.Spec.VLANs {
		if v.ID == 1060 && v.L2VNI != nil {
			t.Fatalf("the left-out mapping's L2VNI is in the spec")
		}
	}
	for _, p := range r.Spec.EVPNPeers {
		for _, rt := range append(slices.Clone(p.ImportRouteTargets), p.ExportRouteTargets...) {
			if rt == "65000:100060" {
				t.Errorf("peer %s permits the route target of the left-out mapping: %v / %v", p.Address, p.ImportRouteTargets, p.ExportRouteTargets)
			}
		}
		if len(p.ImportRouteTargets) == 0 {
			t.Errorf("peer %s is in the spec with no route target", p.Address)
		}
	}
	if o := r.Outcomes["EVPNPeer/spine3-evpn"]; !o.Compiled {
		t.Errorf("a peer that also names other mappings stays compiled without the left-out one: %+v", o)
	}
	if o := r.Outcomes["EVPNPeer/spine4-evpn"]; o.Compiled || o.Reason != compiledReasonDependencyMissing || !strings.Contains(o.Message, "subnet-60") {
		t.Errorf("a peer whose only mapping is left out must not be activated: %+v", o)
	}
}
