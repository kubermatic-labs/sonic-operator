// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The switchlet derives from a compiled SwitchConfig the VXLAN, EVPN and
// DHCP relay requests that push delivery sends for the same device objects.
// Only the identity of the mappings (name, UID, generation) differs: the
// SwitchConfig does not carry the SwitchVLANVNI objects.
func TestSwitchletSendsTheOverlayPushDeliverySends(t *testing.T) {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	vlan := func(name string, id uint32, policy api.VLANManagementPolicy) {
		f.add(compileKindVLAN, &api.SwitchVLAN{ObjectMeta: om(name), Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "leaf1"}, VLANID: id, ManagementPolicy: policy}})
	}
	want := map[string]client.Object{}
	add := func(kind, source string, obj client.Object) {
		f.add(kind, obj)
		want[source] = obj
	}
	vlan("v10", 10, api.VLANManagementPolicyManage)
	vlan("v20", 20, api.VLANManagementPolicyObserve)
	vlan("v100", 100, api.VLANManagementPolicyManage)
	f.add("VRF", &api.SwitchVRF{ObjectMeta: om("blue"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfBlue"}})
	f.add("L3Interface", &api.SwitchL3Interface{ObjectMeta: om("svi"), Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage, Name: "Vlan100", VRF: "VrfBlue", Addresses: []api.NetworkInterfaceAddress{"10.0.0.1/24"}}})
	f.add("BGP", &api.SwitchBGP{ObjectMeta: om("bgp"), Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage, VRF: "default", LocalASN: 65001, RouterID: "192.0.2.1"}})
	for name, addr := range map[string]api.NetworkIP{"p1": "192.0.2.2", "p2": "192.0.2.3"} {
		f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om(name), Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, VRF: "default", Address: addr, LocalAddress: "192.0.2.1", RemoteASN: 65100, AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateDown}})
	}
	add("VXLANTunnel", "VXLANTunnel/vtep1", &api.SwitchVXLANTunnel{ObjectMeta: om("tunnel"), Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep1", SourceAddress: "192.0.2.1", EVPNNVO: "nvo1"}})
	mapping := func(name string, id uint32, imports, exports []api.RouteIdentifier) {
		add("VLANVNI", "VLANVNI/vtep1/"+map[uint32]string{10: "10", 20: "20", 30: "30"}[id], &api.SwitchVLANVNI{ObjectMeta: om(name), Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep1", VLANID: id, VNI: 1000 + id,
			RouteDistinguisher: imports[0], ImportRouteTargets: imports, ExportRouteTargets: exports}})
	}
	mapping("tenant-b", 10, []api.RouteIdentifier{"65001:10"}, []api.RouteIdentifier{"65001:10", "65001:11"})
	mapping("tenant-a", 20, []api.RouteIdentifier{"65001:20"}, []api.RouteIdentifier{"65001:20"})
	// No SwitchVLAN for VLAN 30.
	mapping("tenant-c", 30, []api.RouteIdentifier{"65001:30"}, []api.RouteIdentifier{"65001:30"})
	refs := func(names ...string) (out []api.NetworkSwitchReference) {
		for _, n := range names {
			out = append(out, api.NetworkSwitchReference{Name: n})
		}
		return out
	}
	add("EVPN", "EVPN/default", &api.SwitchEVPN{ObjectMeta: om("evpn"), Spec: api.SwitchEVPNSpec{NetworkResourceSpec: manage, Tunnel: "vtep1", MappingRefs: refs("tenant-b", "tenant-a"), AdminState: api.AdminStateUp}})
	add("EVPNPeer", "EVPNPeer/default/192.0.2.2", &api.SwitchEVPNPeer{ObjectMeta: om("e1"), Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Leaf", VRF: "default", Address: "192.0.2.2", LocalAddress: "192.0.2.1", RemoteASN: 65100, AdminState: api.AdminStateUp, MappingRefs: refs("tenant-b", "tenant-c")}})
	add("EVPNPeer", "EVPNPeer/default/192.0.2.3", &api.SwitchEVPNPeer{ObjectMeta: om("e2"), Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Transit", VRF: "default", Address: "192.0.2.3", LocalAddress: "192.0.2.1", RemoteASN: 65100, AdminState: api.AdminStateDown,
		ImportRouteTargets: []api.RouteIdentifier{"65001:10", "65001:77"}, ExportRouteTargets: []api.RouteIdentifier{"65001:20"}}})
	add("DHCPRelay", "DHCPRelay/100", &api.SwitchDHCPRelay{ObjectMeta: om("relay"), Spec: api.SwitchDHCPRelaySpec{NetworkResourceSpec: manage, VLANID: 100, VRF: "VrfBlue", IPv4Servers: []string{"192.0.2.10", "192.0.2.11"}}})
	add("DHCPRelay", "DHCPRelay/20", &api.SwitchDHCPRelay{ObjectMeta: om("relay20"), Spec: api.SwitchDHCPRelaySpec{NetworkResourceSpec: manage, VLANID: 20, VRF: "default", IPv6Servers: []string{"2001:db8::10"}}})

	compiled := compileSwitchConfig(1, f.sources, fixtureResolver)
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sent, vlans := map[string]*agent.NetworkRequest{}, []string{}
	for _, e := range d.Entries {
		sent[e.Source] = e.Network
		if e.Network.Kind == compileKindVLAN {
			vlans = append(vlans, e.Source)
		}
	}
	// Push delivery writes no VLAN for an Observe SwitchVLAN (20), nor for a
	// mapping without a SwitchVLAN (30).
	if !slices.Equal(vlans, []string{"VLAN/10", "VLAN/100"}) {
		t.Errorf("VLAN entries %v", vlans)
	}

	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "switch-uid"}}
	objects := []client.Object{sw}
	for _, s := range f.sources {
		objects = append(objects, s.Obj)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	r := &NetworkReconciler{Client: kube, APIReader: kube, AllowNetworkConfig: true, AllowRedundancy: true}
	for source, obj := range want {
		got := sent[source]
		if got == nil {
			t.Errorf("%s is not sent", source)
			continue
		}
		request, _, err := networkDesired(got.Kind, obj)
		if err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		if got.Kind == "EVPN" || got.Kind == "EVPNPeer" {
			if _, err := r.resolveEVPNRequest(t.Context(), obj, sw, request); err != nil {
				t.Fatalf("%s: %v", source, err)
			}
		}
		if g, w := overlayFieldsSent(t, got.Spec), overlayFieldsSent(t, request.Spec); !reflect.DeepEqual(g, w) {
			t.Errorf("%s:\n got %v\nwant %v", source, g, w)
		}
	}
}

// overlayFieldsSent returns the fields of a request without the identity of
// its mappings, which must be consistent with the references.
func overlayFieldsSent(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	refs, _ := out["mappingRefs"].([]any)
	mappings, _ := out["mappings"].([]any)
	if len(refs) != len(mappings) {
		t.Fatalf("%d references for %d mappings", len(refs), len(mappings))
	}
	for i, m := range mappings {
		mapping := m.(map[string]any)
		if mapping["name"] != refs[i].(map[string]any)["name"] {
			t.Fatalf("mapping %d does not match its reference", i)
		}
		for _, field := range []string{"name", "uid", "generation"} {
			delete(mapping, field)
		}
	}
	delete(out, "mappingRefs")
	return out
}
