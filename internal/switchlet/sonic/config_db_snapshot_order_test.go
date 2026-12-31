// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"slices"
	"testing"
)

// frrcfgd handles the rows of one change in their order. It ignores the rows
// of a BGP instance or prefix set that it does not have, and does not configure
// them later.
func TestSortConfigDBDeltas(t *testing.T) {
	t.Parallel()
	create := []string{
		"BGP_GLOBALS|default", "BGP_GLOBALS_AF|default|l2vpn_evpn", "PREFIX_SET|P", "VLAN|Vlan10",
		"BGP_GLOBALS_EVPN_VNI_RT|default|l2vpn_evpn|10|65000:10", "BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|10",
		"BGP_NEIGHBOR|default|192.0.2.2", "PREFIX|P|1|10.0.1.0/24|exact", "VLAN_MEMBER|Vlan10|Ethernet0",
	}
	remove := []string{
		"BGP_GLOBALS_EVPN_VNI_RT|default|l2vpn_evpn|10|65000:10", "BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|10",
		"BGP_NEIGHBOR|default|192.0.2.2", "PREFIX|P|1|10.0.1.0/24|exact", "VLAN_MEMBER|Vlan10|Ethernet0", "VLAN|Vlan10",
		"BGP_GLOBALS_AF|default|l2vpn_evpn", "PREFIX_SET|P", "BGP_GLOBALS|default",
	}
	for _, tc := range []struct {
		name    string
		removal bool
		want    []string
	}{{"create", false, create}, {"remove", true, remove}} {
		var changes []configDBDelta
		for _, key := range slices.Sorted(slices.Values(tc.want)) {
			d := configDBDelta{Key: key}
			if tc.removal {
				d.Remove = []string{"a"}
			} else {
				d.Set = map[string]string{"a": "b"}
			}
			changes = append(changes, d)
		}
		sortConfigDBDeltas(changes, tc.removal)
		var got []string
		for _, d := range changes {
			got = append(got, d.Key)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}

	// Turning EVPN off is a removal too.
	off := []configDBDelta{
		{Key: "BGP_GLOBALS_AF|default|l2vpn_evpn", Set: map[string]string{"advertise-all-vni": "false"}},
		{Key: "BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|10", Remove: []string{"route-distinguisher"}},
	}
	sortConfigDBDeltas(off, false)
	if off[1].Key != "BGP_GLOBALS_AF|default|l2vpn_evpn" {
		t.Error("EVPN is turned off before its L2VNI is removed")
	}

	// A restore that puts other rows back still removes the instance last.
	changes := []configDBDelta{
		{Key: "BGP_GLOBALS|default", Remove: []string{"local_asn"}},
		{Key: "BGP_NEIGHBOR|default|192.0.2.2", Remove: []string{"asn"}},
		{Key: "PORT|Ethernet0", Set: map[string]string{"mtu": "9100"}},
	}
	sortConfigDBDeltas(changes, false)
	if changes[2].Key != "BGP_GLOBALS|default" {
		t.Errorf("the instance is removed before %s", changes[2].Key)
	}
}

// A rollback that enables a neighbor again puts back its filters and L2VNIs
// first, also when it removes an L2VNI.
func TestSortConfigDBDeltasEnablesNeighborLast(t *testing.T) {
	enable := configDBDelta{Key: "BGP_NEIGHBOR|default|192.0.2.2", Set: map[string]string{"admin_status": "up"}}
	changes := []configDBDelta{
		enable,
		{Key: "BGP_GLOBALS|VrfOld", Remove: []string{"local_asn"}},
		{Key: "EXTENDED_COMMUNITY_SET|SOEV_x_O", Set: map[string]string{"community_member@": "route-target:65001:100"}},
		{Key: "VXLAN_TUNNEL_MAP|vtep1|map_200_Vlan20", Remove: []string{"vlan", "vni"}},
		{Key: "VXLAN_TUNNEL_MAP|vtep1|map_100_Vlan10", Set: map[string]string{"vlan": "Vlan10", "vni": "100"}},
	}
	sortConfigDBDeltas(changes, false)
	if got := changes[len(changes)-1].Key; got != enable.Key {
		t.Fatalf("%s comes last", got)
	}
}
