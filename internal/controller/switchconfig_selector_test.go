// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// selectorFixture is a leaf whose EVPN objects select mappings by label.
func selectorFixture(mappings int, explicit bool) *compileFixture {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
	f.add("VXLANTunnel", &api.SwitchVXLANTunnel{ObjectMeta: om("vtep"), Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.0.1", EVPNNVO: "nvo"}})
	f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om("spine"), Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, Address: "10.1.0.0", RemoteASN: 65000, LocalAddress: "10.1.0.1", AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}})
	var refs []api.NetworkSwitchReference
	if explicit {
		f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("admin-vni"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 10, VNI: 10010,
			RouteDistinguisher: "10.255.0.1:10", ImportRouteTargets: []api.RouteIdentifier{"65000:10010"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10010"}}})
		refs = []api.NetworkSwitchReference{{Name: "admin-vni"}}
	}
	for i := range mappings {
		vlan := uint32(1000 + i)
		rt := api.RouteIdentifier(fmt.Sprintf("65000:%d", 100000+i))
		m := &api.SwitchVLANVNI{ObjectMeta: om(fmt.Sprintf("subnet-%02d", i)), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: vlan, VNI: 100000 + uint32(i),
			RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.255.0.1:%d", vlan)), ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
		m.Labels = map[string]string{api.IntentKindLabel: "Subnet"}
		f.add("VLANVNI", m)
	}
	// A selected mapping that cannot compile, and one that is not selected.
	broken := &api.SwitchVLANVNI{ObjectMeta: om("subnet-broken"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "other", VLANID: 3000, VNI: 300000,
		RouteDistinguisher: "10.255.0.1:3000", ImportRouteTargets: []api.RouteIdentifier{"65000:300000"}, ExportRouteTargets: []api.RouteIdentifier{"65000:300000"}}}
	broken.Labels = map[string]string{api.IntentKindLabel: "Subnet"}
	f.add("VLANVNI", broken)
	f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("unselected"), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 3001, VNI: 300001,
		RouteDistinguisher: "10.255.0.1:3001", ImportRouteTargets: []api.RouteIdentifier{"65000:300001"}, ExportRouteTargets: []api.RouteIdentifier{"65000:300001"}}})
	f.add("EVPN", &api.SwitchEVPN{ObjectMeta: om("evpn"), Spec: api.SwitchEVPNSpec{NetworkResourceSpec: manage, Tunnel: "vtep", AdminState: api.AdminStateUp, MappingRefs: refs, MappingSelector: selector}})
	f.add("EVPNPeer", &api.SwitchEVPNPeer{ObjectMeta: om("spine-evpn"), Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Leaf", Address: "10.1.0.0", RemoteASN: 65000, LocalAddress: "10.1.0.1",
		AdminState: api.AdminStateUp, MappingRefs: refs, MappingSelector: selector}})
	return f
}

func TestSwitchConfigCompileMappingSelector(t *testing.T) {
	r := compileSwitchConfig(1, selectorFixture(3, true).sources, fixtureResolver)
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
	f := selectorFixture(3, true)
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
	// One explicit mapping plus 16 selected ones: 17 route targets, one over
	// the schema version 1 limit of an EVPN peer.
	r := compileSwitchConfig(1, selectorFixture(16, true).sources, fixtureResolver)
	if o := r.Outcomes["EVPNPeer/spine-evpn"]; !o.Compiled {
		t.Fatalf("the peer must stay compiled: %+v", o)
	}
	if len(r.Spec.EVPNPeers) != 1 || len(r.Spec.EVPNPeers[0].ImportRouteTargets) != 16 {
		t.Fatalf("peer = %+v", r.Spec.EVPNPeers)
	}
	last := r.Outcomes["VLANVNI/subnet-15"]
	if last.Compiled || last.Reason != compiledReasonNotRepresentable || !strings.Contains(last.Message, "limit of 16") {
		t.Fatalf("the mapping in the highest VLAN must be left out: %+v", last)
	}
	for _, v := range r.Spec.VLANs {
		if v.ID == 1015 && v.L2VNI != nil {
			t.Fatalf("the dropped mapping's L2VNI is still in the spec")
		}
	}
	if o := r.Outcomes["VLANVNI/subnet-14"]; !o.Compiled {
		t.Fatalf("mappings that fit stay compiled: %+v", o)
	}
}

func TestSwitchConfigCompileMappingSelectorOverflowKeepsOlderMappings(t *testing.T) {
	// One platform route target plus 15 running Subnet mappings on VLANs
	// 1001-1015 fill the peer. A Subnet created later gets the freed VLAN
	// 1000 again: it must be the one left out, not the running mapping in
	// the highest VLAN.
	f := selectorFixture(16, true)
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
	if o := r.Outcomes["VLANVNI/subnet-15"]; !o.Compiled {
		t.Fatalf("the running mapping on VLAN 1015 was displaced by a newer one: %+v", o)
	}
	if o := r.Outcomes["VLANVNI/subnet-00"]; o.Compiled || o.Reason != compiledReasonNotRepresentable {
		t.Fatalf("the newest mapping must be left out: %+v", o)
	}
	for _, v := range r.Spec.VLANs {
		if v.ID == 1015 && v.L2VNI == nil {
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
	// The per-kind write path never resolves a selector.
	r := &NetworkReconciler{}
	if _, err := r.resolveEVPNRequest(context.Background(), evpn, &api.Switch{}, &agent.NetworkRequest{Spec: []byte(`{}`)}); err == nil || !strings.Contains(err.Error(), "only supported by the SwitchConfig compiler") {
		t.Fatalf("per-kind path accepted a selector: %v", err)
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
