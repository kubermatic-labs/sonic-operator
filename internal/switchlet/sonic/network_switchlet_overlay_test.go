// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"maps"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The planners accept, in its order, every entry the switchlet derives for a
// leaf with an L2VNI, a relay and a routed port: on an empty switch, and
// again on the result, as when the switchlet sends the next generation. The
// second pass is the routed port next to VXLAN and EVPN rows (#279). It does
// not cover the runtime checks.
func TestSwitchletOverlayGenerationIsPlannable(t *testing.T) {
	rt := []api.RouteIdentifier{"65001:10"}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: api.SwitchConfigSpec{
		SchemaVersion: 1,
		VLANs: []api.SwitchConfigVLAN{
			{ID: 10, L2VNI: &api.SwitchConfigL2VNI{VNI: 100, RouteDistinguisher: "65001:10", ImportRouteTargets: rt, ExportRouteTargets: rt, Advertise: true}},
			{ID: 200, DHCPRelay: &api.SwitchConfigDHCPRelay{IPv4Servers: []string{"203.0.113.10"}}},
		},
		L3Interfaces: []api.SwitchConfigL3Interface{
			{Name: "Ethernet0", Addresses: []api.NetworkInterfaceAddress{"198.51.100.1/30"}},
			{Name: "Loopback0", Addresses: []api.NetworkInterfaceAddress{"192.0.2.1/32"}},
			{Name: "Vlan200", Addresses: []api.NetworkInterfaceAddress{"10.0.0.1/24"}},
		},
		BGP:      []api.SwitchConfigBGP{{LocalASN: 65001, RouterID: "192.0.2.1"}},
		BGPPeers: []api.SwitchConfigBGPPeer{{Address: "192.0.2.2", LocalAddress: "192.0.2.1", RemoteASN: 65002, AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateDown}},
		VXLAN:    &api.SwitchConfigVXLAN{TunnelName: "vtep1", SourceAddress: "192.0.2.1", EVPNNVO: "nvo1", EVPNAdminState: api.AdminStateUp},
		EVPNPeers: []api.SwitchConfigEVPNPeer{{Address: "192.0.2.2", LocalAddress: "192.0.2.1", Role: "Leaf", AdminState: api.AdminStateDown,
			ImportRouteTargets: rt, ExportRouteTargets: rt}},
	}}
	d, err := switchlet.Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	db := vlanChangeDB{
		"DEVICE_METADATA|localhost": {"frr_mgmt_framework_config": "true", "has_sonic_dhcpv4_relay": "True"},
		"PORT|Ethernet0":            {"speed": "100000", "mtu": "9100", "admin_status": "up"},
	}
	planned := 0
	for _, pass := range []string{"first", "second"} {
		for _, e := range d.Entries {
			if e.Network.Kind == networkKindVLAN {
				// VLANs do not go through planNetworkResource.
				id := e.Source[len("VLAN/"):]
				db["VLAN|Vlan"+id] = map[string]string{"vlanid": id}
				continue
			}
			p, err := planNetworkResource(db, e.Network)
			if err != nil {
				t.Fatalf("%s pass, %s: %v", pass, e.Source, err)
			}
			planned++
			for key, fields := range p.Desired {
				if db[key] == nil {
					db[key] = map[string]string{}
				}
				maps.Copy(db[key], fields)
			}
		}
	}
	if planned != 2*(len(d.Entries)-2) {
		t.Fatalf("%d of %d entries planned", planned, len(d.Entries))
	}
}
