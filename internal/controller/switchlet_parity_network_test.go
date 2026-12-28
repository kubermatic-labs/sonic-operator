// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The switchlet derives from a compiled SwitchConfig the port channel, VRF,
// L3 interface, route and BGP requests push delivery sends for the same
// device objects, in the same order of kinds. Only the order inside lists
// differs: the compiler sorts them, and the agent reads each of them as a
// set.
//
// The BGP object is Unified: the switchlet has no way to send another mode,
// because SwitchConfigBGP does not carry it (see
// TestSwitchletSendsATraditionalBGPAsUnified).
func TestSwitchletSendsTheRoutingPushDeliverySends(t *testing.T) {
	f, _ := networkParityFixture()
	sent, kinds := translatedRequests(t, f)
	order := []string{}
	for _, push := range recordedPushRequests(t, "network") {
		kind, _, _ := strings.Cut(push.Source, "/")
		order = append(order, kind)
		got := sent[push.Source]
		if got == nil {
			t.Errorf("%s is not sent", push.Source)
			continue
		}
		delete(sent, push.Source)
		if got, want := requestAsSets(t, got.Spec), requestAsSets(t, push.Spec); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", push.Source, got, want)
		}
	}
	for source := range sent {
		t.Errorf("%s: push delivery sends no such request", source)
	}
	if !slices.Equal(kinds, order) {
		t.Errorf("order of kinds:\n got %v\nwant %v", kinds, order)
	}
}

// A known difference: push delivery sends the mode of a Traditional
// SwitchBGP, and the switchlet leaves it out, which the agent reads as
// Unified. The mode reaches the SwitchConfig only as system.frrMode of a
// SwitchFRRMigration or of the base configuration.
func TestSwitchletSendsATraditionalBGPAsUnified(t *testing.T) {
	f := &compileFixture{switchName: "leaf1"}
	bgp := &api.SwitchBGP{ObjectMeta: om("bgp"), Spec: api.SwitchBGPSpec{NetworkResourceSpec: f.common(api.NetworkManagementPolicyManage),
		Mode: "Traditional", VRF: "default", LocalASN: 65001, RouterID: "192.0.2.1", Prefixes: []api.NetworkPrefix{"192.0.2.1/32"}}}
	f.add("BGP", bgp)
	push, _, err := networkDesired("BGP", bgp)
	if err != nil {
		t.Fatal(err)
	}
	if mode := requestAsSets(t, push.Spec)["mode"]; mode != `"Traditional"` {
		t.Errorf("push delivery sends the mode %v", mode)
	}
	sent, _ := translatedRequests(t, f)
	if sent["BGP/default"] == nil {
		t.Fatalf("the switchlet sends no BGP request: %v", sent)
	}
	if mode := requestAsSets(t, sent["BGP/default"].Spec)["mode"]; mode != nil {
		t.Errorf("the switchlet sends the mode %v: compare it with push delivery in the network fixture instead", mode)
	}
}

// Every kind that SwitchConfig delivery writes has at least one recorded
// request of push delivery.
func TestEveryDeliveredKindHasARecordedPushRequest(t *testing.T) {
	recorded := map[string]bool{}
	files, err := os.ReadDir("testdata/push-requests")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		for _, push := range recordedPushRequests(t, strings.TrimSuffix(file.Name(), ".golden.json")) {
			kind, _, _ := strings.Cut(push.Source, "/")
			recorded[kind] = true
		}
	}
	for _, kind := range agent.SwitchConfigDeliveredKinds() {
		if !recorded[kind] {
			t.Errorf("no recorded request of push delivery for the kind %s", kind)
		}
	}
}

// translatedRequests compiles the objects of f, all of which must compile,
// and returns the requests the switchlet derives by source, and their kinds
// in the order it sends them.
func translatedRequests(t *testing.T, f *compileFixture) (map[string]*agent.NetworkRequest, []string) {
	t.Helper()
	compiled := compileSwitchConfig(1, f.sources, fixtureResolver)
	for id, o := range compiled.Outcomes {
		if !o.Compiled {
			t.Fatalf("%s is not compiled: %s", id, o.Message)
		}
	}
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sent, kinds := map[string]*agent.NetworkRequest{}, []string{}
	for _, e := range d.Entries {
		sent[e.Source] = e.Network
		kinds = append(kinds, e.Network.Kind)
	}
	return sent, kinds
}

// networkParityFixture returns the port channel, L3 and routing objects of a
// switch, in push delivery's order of kinds and, inside a kind, in the order
// of the SwitchConfig. Fields left out get the default of push delivery.
func networkParityFixture() (*compileFixture, []parityObject) {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	n := 0
	var objects []parityObject
	add := func(kind, target string, obj client.Object) {
		n++
		obj.SetName(fmt.Sprintf("object-%d", n))
		f.add(kind, obj)
		objects = append(objects, parityObject{Kind: kind, Source: kind + "/" + target, Obj: obj})
	}
	add("PortChannel", "PortChannel1", &api.SwitchPortChannel{Spec: api.SwitchPortChannelSpec{NetworkResourceSpec: manage, Name: "PortChannel1", Members: []string{"Ethernet8", "Ethernet4"},
		MinLinks: 2, LACPMode: "active", FastRate: true, MTU: 9216, AdminState: api.AdminStateDown}})
	add("PortChannel", "PortChannel2", &api.SwitchPortChannel{Spec: api.SwitchPortChannelSpec{NetworkResourceSpec: manage, Name: "PortChannel2", Members: []string{"Ethernet12"}}})
	add("VRF", "VrfBlue", &api.SwitchVRF{Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfBlue"}})
	add("L3Interface", "Ethernet0", &api.SwitchL3Interface{Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage, Name: "Ethernet0", Addresses: []api.NetworkInterfaceAddress{"198.51.100.1/31", "2001:db8:1::1/127"}}})
	add("L3Interface", "Loopback0", &api.SwitchL3Interface{Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage, Name: "Loopback0", VRF: "default", Addresses: []api.NetworkInterfaceAddress{"192.0.2.1/32"}}})
	add("L3Interface", "PortChannel1", &api.SwitchL3Interface{Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage, Name: "PortChannel1", VRF: "VrfBlue", Addresses: []api.NetworkInterfaceAddress{"203.0.113.1/24"}}})
	add("StaticRoute", "VrfBlue/10.0.0.0/8", &api.SwitchStaticRoute{Spec: api.SwitchStaticRouteSpec{NetworkResourceSpec: manage, VRF: "VrfBlue", Prefix: "10.0.0.0/8", NextHops: []api.StaticRouteNextHop{
		{Address: "203.0.113.3", Distance: 255}, {Address: "203.0.113.2", InterfaceName: "PortChannel1"}}}})
	add("StaticRoute", "default/2001:db8:2::/48", &api.SwitchStaticRoute{Spec: api.SwitchStaticRouteSpec{NetworkResourceSpec: manage, Prefix: "2001:db8:2::/48", NextHops: []api.StaticRouteNextHop{{Address: "2001:db8:1::"}}}})
	add("BGP", "VrfBlue", &api.SwitchBGP{Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage, VRF: "VrfBlue", LocalASN: 65001, RouterID: "192.0.2.1"}})
	add("BGP", "default", &api.SwitchBGP{Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage, Mode: "Unified", LocalASN: 4200000001, RouterID: "192.0.2.1", Prefixes: []api.NetworkPrefix{"2001:db8:3::/64", "192.0.2.1/32"}}})
	add("BGPPeer", "VrfBlue/203.0.113.2", &api.SwitchBGPPeer{Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, VRF: "VrfBlue", Address: "203.0.113.2", RemoteASN: 65100, AddressFamilies: []string{"ipv4Unicast"}}})
	add("BGPPeer", "default/198.51.100.0", &api.SwitchBGPPeer{Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, Address: "198.51.100.0", LocalAddress: "198.51.100.1", RemoteASN: 65101, AddressFamilies: []string{"ipv4Unicast"},
		AdminState: api.AdminStateUp, MaxPrefixes: 500, ImportPrefixes: []api.NetworkPrefix{"10.2.0.0/16", "10.1.0.0/16"}}})
	// An address that is not in its canonical form.
	add("BGPPeer", "default/2001:db8:1::", &api.SwitchBGPPeer{Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, VRF: "default", Address: "2001:DB8:1:0::", RemoteASN: 65102, AddressFamilies: []string{"ipv6Unicast", "ipv4Unicast"}, AdminState: api.AdminStateUp}})
	return f, objects
}
