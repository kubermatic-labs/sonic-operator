// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"maps"
	"strings"
	"testing"
)

// overlayRows are the rows the VXLANTunnel, VLANVNI, EVPN, EVPNPeer and MLAG
// planners write. MLAG and EVPN do not run on one switch; for this check
// they are independent.
func overlayRows() vlanChangeDB {
	const in, out = "SOEV_0123456789abcdef0123_I", "SOEV_0123456789abcdef0123_O"
	db := vlanChangeDB{
		"VXLAN_TUNNEL|vtep1":                                       {"src_ip": "192.0.2.1"},
		"VXLAN_EVPN_NVO|nvo1":                                      {"source_vtep": "vtep1"},
		"VXLAN_TUNNEL_MAP|vtep1|map_100_Vlan10":                    {"vlan": "Vlan10", "vni": "100"},
		"BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|100":              {"route-distinguisher": "65001:100"},
		"BGP_GLOBALS_EVPN_VNI_RT|default|l2vpn_evpn|100|65001:100": {"route-target-type": "both"},
		"BGP_GLOBALS_AF|default|l2vpn_evpn":                        evpnGlobalFields(true),
		"BGP_NEIGHBOR_AF|default|198.51.100.2|l2vpn_evpn":          {"admin_status": "down", "route_map_in@": in, "route_map_out@": out, "send_community": "extended"},
		"MCLAG_DOMAIN|1":                                           {"source_ip": "192.0.2.1", "peer_ip": "192.0.2.2", "peer_link": "PortChannel1", "keepalive_interval": "1", "session_timeout": "30"},
		"MCLAG_INTERFACE|1|PortChannel2":                           {"if_type": "PortChannel"},
	}
	for _, name := range []string{in, out} {
		db["EXTENDED_COMMUNITY_SET|"+name] = map[string]string{"set_type": "STANDARD", "match_action": "ANY", "community_member@": "route-target:65001:100"}
		db["ROUTE_MAP|"+name+"|10"] = map[string]string{"route_operation": "permit", "match_ext_community": name}
		db["ROUTE_MAP|"+name+"|65535"] = map[string]string{"route_operation": "deny"}
	}
	return db
}

// Overlay and MLAG rows that do not concern the port do not block a routed
// port or LAG member (#279). Rows that name it, and rows the switchlet does not
// understand, still do.
func TestLAGL3PortFreeNextToOverlayAndMLAG(t *testing.T) {
	free := func(rows vlanChangeDB) error {
		db := lagL3CoexistDB()
		maps.Copy(db, rows)
		return lagL3PortFree(db, "Ethernet8", "")
	}
	for key, fields := range overlayRows() {
		if err := free(vlanChangeDB{key: fields}); err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
	if err := free(overlayRows()); err != nil {
		t.Errorf("all rows: %v", err)
	}

	for _, tc := range []struct {
		key    string
		fields map[string]string
	}{
		{"MCLAG_INTERFACE|1|Ethernet8", map[string]string{"if_type": "PortChannel"}},
		{"MCLAG_DOMAIN|1", map[string]string{"source_ip": "192.0.2.1", "peer_ip": "192.0.2.2", "peer_link": "Ethernet8"}},
		{"ROUTE_MAP|FOREIGN|10", map[string]string{"route_operation": "permit", "match_interface": "Ethernet8"}},
		{"VXLAN_TUNNEL|vtep1", map[string]string{"src_ip": "192.0.2.1", "src_intf": "Ethernet8"}},
	} {
		if err := free(vlanChangeDB{tc.key: tc.fields}); err == nil || !strings.Contains(err.Error(), "interface Ethernet8 dependency in "+tc.key) {
			t.Errorf("%s names the port: %v", tc.key, err)
		}
	}
	for _, tc := range []struct {
		key    string
		fields map[string]string
	}{
		{"VXLAN_TUNNEL|vtep1", map[string]string{"src_ip": "192.0.2.1", "ports": "all"}},
		{"VXLAN_TUNNEL|vtep1", map[string]string{}},
		{"VXLAN_EVPN_NVO|nvo1", map[string]string{"source_vtep": "vtep1", "x": "y"}},
		{"VXLAN_TUNNEL_MAP|vtep1", map[string]string{"vlan": "Vlan10", "vni": "100"}},
		{"VXLAN_TUNNEL_MAP|vtep1|map_100_Vlan10", map[string]string{"vlan": "all", "vni": "100"}},
		{"BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|100", map[string]string{"advertise": "all"}},
		{"BGP_GLOBALS_EVPN_VNI_RT|default|l2vpn_evpn|100|65001:100", map[string]string{"route-target-type": "all"}},
		{"ROUTE_MAP|FOREIGN|10", map[string]string{"route_operation": "permit"}},
		{"ROUTE_MAP|SOEV_0123456789abcdef0123_I|10", map[string]string{"route_operation": "permit", "match_interface": "all"}},
		{"EXTENDED_COMMUNITY_SET|FOREIGN", map[string]string{"set_type": "STANDARD"}},
		{"MCLAG_DOMAIN|1", map[string]string{"source_ip": "192.0.2.1", "peer_ip": "192.0.2.2", "peer_link": "all"}},
		{"MCLAG_DOMAIN|1", map[string]string{"source_ip": "192.0.2.1", "unknown": "x"}},
		{"MCLAG_INTERFACE|1|all", map[string]string{"if_type": "PortChannel"}},
	} {
		if err := free(vlanChangeDB{tc.key: tc.fields}); err == nil || !strings.Contains(err.Error(), "cannot rule out that CONFIG_DB row "+tc.key+" concerns interface Ethernet8") {
			t.Errorf("%s %v is not understood: %v", tc.key, tc.fields, err)
		}
	}
	for _, table := range []string{"VXLAN_VRF_MAP", "MCLAG_UNIQUE_IP", "EVPN_ETHERNET_SEGMENT", "MYSTERY"} {
		if err := free(vlanChangeDB{table + "|x": {"a": "b"}}); err == nil || !strings.Contains(err.Error(), "unsupported table "+table) {
			t.Errorf("%s: %v", table, err)
		}
	}
}
