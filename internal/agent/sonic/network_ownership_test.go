// SPDX-License-Identifier: Apache-2.0

package sonic

import "testing"

func TestKeyReferences(t *testing.T) {
	db := vlanChangeDB{
		"PORT|Ethernet0":                            {"mtu": "9100"},
		"BUFFER_PG|Ethernet0|3-4":                   {"profile": "pg_lossless"},
		"INTERFACE|Ethernet0|10.0.0.1/31":           {"NULL": "NULL"},
		"PORTCHANNEL_MEMBER|PortChannel1|Ethernet8": {"NULL": "NULL"},
		"ACL_TABLE|DATAACL":                         {"ports@": "PortChannel2,Ethernet4"},
		"PORT_QOS_MAP|Ethernet4":                    {"dscp_to_tc_map": "[DSCP_TO_TC_MAP|AZURE]"},
		"BGP_NEIGHBOR|default|10.0.0.2":             {"asn": "65001"},
		"INTERFACE|Ethernet12":                      {"vrf_name": "VrfBlue"},
	}
	for removed, want := range map[string]string{
		"INTERFACE|Ethernet0":       "INTERFACE|Ethernet0|10.0.0.1/31",
		"INTERFACE|Ethernet4":       "",
		"PORTCHANNEL|PortChannel1":  "PORTCHANNEL_MEMBER|PortChannel1|Ethernet8",
		"PORTCHANNEL|PortChannel2":  "ACL_TABLE|DATAACL",
		"DSCP_TO_TC_MAP|AZURE":      "PORT_QOS_MAP|Ethernet4",
		"BGP_GLOBALS|default":       "BGP_NEIGHBOR|default|10.0.0.2",
		"VRF|VrfBlue":               "INTERFACE|Ethernet12",
		"VRF|VrfUnused":             "",
		"PORTCHANNEL|PortChannel10": "",
	} {
		if got := keyReferences(db, removed); got != want {
			t.Errorf("keyReferences(%s) = %q, want %q", removed, got, want)
		}
	}
}

func TestNetworkDeleteRankDeletesDependentsFirst(t *testing.T) {
	for _, pair := range [][2]string{{"ACLBinding", "ACLPolicy"}, {"QoSBinding", "QoSMap"}, {"QoSBinding", "Scheduler"}, {"VLANVNI", "VXLANTunnel"}, {"L3Interface", "PortChannel"}, {"L3Interface", "VRF"}, {"StaticRoute", "VRF"}, {"BGPPeer", "VRF"}, {"VRF", "BGP"}} {
		if NetworkDeleteRank(pair[0]) >= NetworkDeleteRank(pair[1]) {
			t.Errorf("%s must be deleted before %s", pair[0], pair[1])
		}
	}
}
