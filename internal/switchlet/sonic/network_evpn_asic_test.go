// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"maps"
	"testing"
)

func evpnASICFixture() *qosFakeRead {
	return &qosFakeRead{db: map[string]vlanChangeDB{
		"COUNTERS_DB": {"COUNTERS_TUNNEL_NAME_MAP": {"vtep1": "oid:0x1"}},
		"ASIC_DB": {
			"VIDTORID":                                         {"oid:0x1": "oid:0xa1", "oid:0x2": "oid:0xa2", "oid:0x3": "oid:0xa3", "oid:0x4": "oid:0xa4", "oid:0x5": "oid:0xa5"},
			evpnASICPrefix + "TUNNEL:oid:0x1":                  {"SAI_TUNNEL_ATTR_TYPE": "SAI_TUNNEL_TYPE_VXLAN", "SAI_TUNNEL_ATTR_ENCAP_SRC_IP": "192.0.2.1", "SAI_TUNNEL_ATTR_UNDERLAY_INTERFACE": "oid:0x2", "SAI_TUNNEL_ATTR_DECAP_MAPPERS": "1:oid:0x4"},
			evpnASICPrefix + "ROUTER_INTERFACE:oid:0x2":        {"SAI_ROUTER_INTERFACE_ATTR_VIRTUAL_ROUTER_ID": "oid:0x6"},
			evpnASICPrefix + "TUNNEL_TERM_TABLE_ENTRY:oid:0x3": {"SAI_TUNNEL_TERM_TABLE_ENTRY_ATTR_ACTION_TUNNEL_ID": "oid:0x1", "SAI_TUNNEL_TERM_TABLE_ENTRY_ATTR_TYPE": "SAI_TUNNEL_TERM_TABLE_ENTRY_TYPE_P2MP", "SAI_TUNNEL_TERM_TABLE_ENTRY_ATTR_TUNNEL_TYPE": "SAI_TUNNEL_TYPE_VXLAN", "SAI_TUNNEL_TERM_TABLE_ENTRY_ATTR_DST_IP": "192.0.2.1", "SAI_TUNNEL_TERM_TABLE_ENTRY_ATTR_VR_ID": "oid:0x6"},
			evpnASICPrefix + "TUNNEL_MAP:oid:0x4":              {"SAI_TUNNEL_MAP_ATTR_TYPE": "SAI_TUNNEL_MAP_TYPE_VNI_TO_VLAN_ID"},
			evpnASICPrefix + "TUNNEL_MAP_ENTRY:oid:0x5":        {"SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP": "oid:0x4", "SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP_TYPE": "SAI_TUNNEL_MAP_TYPE_VNI_TO_VLAN_ID", "SAI_TUNNEL_MAP_ENTRY_ATTR_VNI_ID_KEY": "100", "SAI_TUNNEL_MAP_ENTRY_ATTR_VLAN_ID_VALUE": "10"},
		},
	}}
}

func TestEVPNASICCorrelation(t *testing.T) {
	t.Parallel()
	if ok, err := evpnMapASIC(t.Context(), evpnASICFixture(), "vtep1", "192.0.2.1", 10, 100); err != nil || !ok {
		t.Fatalf("correlated mapping: %v %v", ok, err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*qosFakeRead)
	}{
		{"CONFIG_DB alone", func(r *qosFakeRead) { r.db["ASIC_DB"] = vlanChangeDB{} }},
		{"matching content but wrong name", func(r *qosFakeRead) {
			r.db["COUNTERS_DB"]["COUNTERS_TUNNEL_NAME_MAP"] = map[string]string{"other": "oid:0x1"}
		}},
		{"ambiguous name", func(r *qosFakeRead) { r.db["COUNTERS_DB"]["COUNTERS_TUNNEL_NAME_MAP"]["other"] = "oid:0x1" }},
		{"no RID", func(r *qosFakeRead) { delete(r.db["ASIC_DB"]["VIDTORID"], "oid:0x1") }},
		{"wrong source", func(r *qosFakeRead) {
			r.db["ASIC_DB"][evpnASICPrefix+"TUNNEL:oid:0x1"]["SAI_TUNNEL_ATTR_ENCAP_SRC_IP"] = "192.0.2.3"
		}},
		{"term points elsewhere", func(r *qosFakeRead) {
			r.db["ASIC_DB"][evpnASICPrefix+"TUNNEL_TERM_TABLE_ENTRY:oid:0x3"]["SAI_TUNNEL_TERM_TABLE_ENTRY_ATTR_ACTION_TUNNEL_ID"] = "oid:0x8"
		}},
		{"wrong term VR", func(r *qosFakeRead) {
			r.db["ASIC_DB"][evpnASICPrefix+"TUNNEL_TERM_TABLE_ENTRY:oid:0x3"]["SAI_TUNNEL_TERM_TABLE_ENTRY_ATTR_VR_ID"] = "oid:0x8"
		}},
		{"mapper belongs elsewhere", func(r *qosFakeRead) {
			r.db["ASIC_DB"][evpnASICPrefix+"TUNNEL:oid:0x1"]["SAI_TUNNEL_ATTR_DECAP_MAPPERS"] = "1:oid:0x8"
		}},
		{"wrong VLAN", func(r *qosFakeRead) {
			r.db["ASIC_DB"][evpnASICPrefix+"TUNNEL_MAP_ENTRY:oid:0x5"]["SAI_TUNNEL_MAP_ENTRY_ATTR_VLAN_ID_VALUE"] = "20"
		}},
		{"L3 mapper", func(r *qosFakeRead) {
			r.db["ASIC_DB"][evpnASICPrefix+"TUNNEL_MAP:oid:0x4"]["SAI_TUNNEL_MAP_ATTR_TYPE"] = "SAI_TUNNEL_MAP_TYPE_VNI_TO_VIRTUAL_ROUTER_ID"
		}},
		{"map not translated", func(r *qosFakeRead) { delete(r.db["ASIC_DB"]["VIDTORID"], "oid:0x5") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := evpnASICFixture()
			tc.mutate(r)
			if ok, err := evpnMapASIC(t.Context(), r, "vtep1", "192.0.2.1", 10, 100); err != nil || ok {
				t.Fatalf("uncorrelated mapping accepted: %v %v", ok, err)
			}
		})
	}
	for _, db := range []string{"ASIC_DB", "COUNTERS_DB"} {
		r := evpnASICFixture()
		r.errDB = db
		if _, err := evpnMapASIC(t.Context(), r, "vtep1", "192.0.2.1", 10, 100); err == nil {
			t.Fatalf("read error of %s swallowed", db)
		}
	}
}

// Without tunnel counters ("counterpoll tunnel enable") SONiC names no tunnel
// in COUNTERS_TUNNEL_NAME_MAP (#342): the tunnel is then the only one from the
// configured source, and every other check still applies to it.
func TestEVPNTunnelWithoutCounterNames(t *testing.T) {
	t.Parallel()
	const tunnel = evpnASICPrefix + "TUNNEL:"
	local := func(r *qosFakeRead) map[string]string { return r.db["ASIC_DB"][tunnel+"oid:0x1"] }
	for _, tc := range []struct {
		name   string
		mutate func(*qosFakeRead)
		want   bool
	}{
		{"one tunnel", func(*qosFakeRead) {}, true},
		{"tunnel to a remote VTEP next to it", func(r *qosFakeRead) {
			p2p := maps.Clone(local(r))
			p2p["SAI_TUNNEL_ATTR_PEER_MODE"] = "SAI_TUNNEL_PEER_MODE_P2P"
			p2p["SAI_TUNNEL_ATTR_ENCAP_DST_IP"] = "192.0.2.2"
			r.db["ASIC_DB"][tunnel+"oid:0x7"] = p2p
		}, true},
		{"no tunnel", func(r *qosFakeRead) { delete(r.db["ASIC_DB"], tunnel+"oid:0x1") }, false},
		{"tunnel from another source", func(r *qosFakeRead) { local(r)["SAI_TUNNEL_ATTR_ENCAP_SRC_IP"] = "192.0.2.3" }, false},
		{"tunnel of another type", func(r *qosFakeRead) { local(r)["SAI_TUNNEL_ATTR_TYPE"] = "SAI_TUNNEL_TYPE_IPINIP" }, false},
		{"only a tunnel to a remote VTEP", func(r *qosFakeRead) { local(r)["SAI_TUNNEL_ATTR_ENCAP_DST_IP"] = "192.0.2.2" }, false},
		{"two tunnels", func(r *qosFakeRead) { r.db["ASIC_DB"][tunnel+"oid:0x7"] = maps.Clone(local(r)) }, false},
		{"only another tunnel has a name", func(r *qosFakeRead) {
			r.db["COUNTERS_DB"]["COUNTERS_TUNNEL_NAME_MAP"] = map[string]string{"other": "oid:0x7"}
		}, false},
		{"name of a deleted tunnel", func(r *qosFakeRead) {
			r.db["COUNTERS_DB"]["COUNTERS_TUNNEL_NAME_MAP"] = map[string]string{"vtep1": "oid:0x7"}
		}, false},
		{"no RID", func(r *qosFakeRead) { delete(r.db["ASIC_DB"]["VIDTORID"], "oid:0x1") }, false},
		{"no termination", func(r *qosFakeRead) {
			delete(r.db["ASIC_DB"], evpnASICPrefix+"TUNNEL_TERM_TABLE_ENTRY:oid:0x3")
		}, false},
		{"wrong VLAN", func(r *qosFakeRead) {
			r.db["ASIC_DB"][evpnASICPrefix+"TUNNEL_MAP_ENTRY:oid:0x5"]["SAI_TUNNEL_MAP_ENTRY_ATTR_VLAN_ID_VALUE"] = "20"
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := evpnASICFixture()
			delete(r.db["COUNTERS_DB"], "COUNTERS_TUNNEL_NAME_MAP")
			tc.mutate(r)
			if ok, err := evpnMapASIC(t.Context(), r, "vtep1", "192.0.2.1", 10, 100); err != nil || ok != tc.want {
				t.Fatalf("mapping accepted = %v, want %v: %v", ok, tc.want, err)
			}
		})
	}
	r := evpnASICFixture()
	delete(r.db["COUNTERS_DB"], "COUNTERS_TUNNEL_NAME_MAP")
	r.errDB = "ASIC_DB"
	if _, err := evpnMapASIC(t.Context(), r, "vtep1", "192.0.2.1", 10, 100); err == nil {
		t.Fatal("read error swallowed")
	}
}
