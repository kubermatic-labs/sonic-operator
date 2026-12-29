// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// lagL3TrafficDB has ACL, QoS and buffer list rows of Ethernet11, written by
// the operator's own planners, and rows of other writers.
func lagL3TrafficDB(t *testing.T) vlanChangeDB {
	t.Helper()
	db := lagL3BufferDB()
	db["PORTCHANNEL|PortChannel20"] = map[string]string{"admin_status": "up", "mtu": "9100", "min_links": "1", "fast_rate": "false"}
	for _, r := range [][2]string{
		{"ACLPolicy", aclTestSpec},
		{"ACLBinding", `{"policy":"EDGE","interfaces":["Ethernet11","PortChannel20"]}`},
		{"QoSMap", `{"name":"dscp","type":"DSCPToTC","entries":[{"from":46,"to":5}]}`},
		{"QoSMap", `{"name":"dot1p","type":"Dot1pToTC","entries":[{"from":7,"to":5}]}`},
		{"QoSMap", `{"name":"queue","type":"TCToQueue","entries":[{"from":5,"to":5}]}`},
		{"QoSMap", `{"name":"pg","type":"TCToPriorityGroup","entries":[{"from":5,"to":7}]}`},
		{"Scheduler", `{"name":"weighted","algorithm":"DWRR","weight":20}`},
		{"QoSBinding", `{"interfaceName":"Ethernet11","dscpToTC":"dscp","dot1pToTC":"dot1p","tcToQueue":"queue","tcToPriorityGroup":"pg","queues":[{"index":5,"scheduler":"weighted"}]}`},
	} {
		plan, err := planNetworkResource(db, &swtypes.NetworkRequest{Kind: r[0], OwnerID: "owner", Spec: json.RawMessage(r[1])})
		if err != nil {
			t.Fatalf("%s: %v", r[0], err)
		}
		for key, fields := range plan.Desired {
			if db[key] == nil {
				db[key] = map[string]string{}
			}
			maps.Copy(db[key], fields)
		}
	}
	maps.Copy(db, vlanChangeDB{
		"SCHEDULER|foreign":                           {"type": "DWRR", "weight": "14"},
		"QUEUE|Ethernet4,Ethernet8|0-2":               {"scheduler": "foreign"},
		"PORT_QOS_MAP|Ethernet4,Ethernet8":            {"dscp_to_tc_map": "dscp"},
		"ACL_TABLE|SSH_ONLY":                          {"type": "CTRLPLANE", "stage": "ingress", "policy_desc": "SSH", "services@": "SSH"},
		"ACL_RULE|SSH_ONLY|RULE_1":                    {"PRIORITY": "9999", "PACKET_ACTION": "ACCEPT", "SRC_IP": "192.0.2.0/24"},
		"ACL_TABLE|INGRESS_PORTS":                     {"type": "L3", "stage": "INGRESS", "ports@": ""},
		"ACL_RULE|INGRESS_PORTS|RULE_1":               {"PRIORITY": "10", "PACKET_ACTION": "DROP", "IN_PORTS": "Ethernet4,Ethernet8"},
		"BUFFER_PORT_INGRESS_PROFILE_LIST|Ethernet11": {"profile_list": "EXAMPLE_PROFILE"},
		"BUFFER_PORT_EGRESS_PROFILE_LIST|Ethernet4":   {"profile_list@": "OUT_PROFILE"},
		"BUFFER_POOL|OUT_POOL":                        {"type": "egress", "mode": "static", "size": "15982720"},
		"BUFFER_PROFILE|OUT_PROFILE":                  {"pool": "OUT_POOL", "size": "1518", "static_th": "15982720"},
	})
	return db
}

func TestNetworkL3ForeignTrafficRows(t *testing.T) {
	t.Parallel()
	db := lagL3TrafficDB(t)
	before, _ := json.Marshal(db)
	if _, err := planNetworkResource(db, lagL3BufferRequest()); err != nil {
		t.Errorf("routed port: %v", err)
	}
	if after, _ := json.Marshal(db); string(after) != string(before) {
		t.Error("planning changed the snapshot")
	}
	delete(db, "INTERFACE|Ethernet0")
	delete(db, "INTERFACE|Ethernet0|192.0.2.1/31")
	db["PORTCHANNEL|PortChannel10"] = map[string]string{"admin_status": "up", "mtu": "9100", "min_links": "1", "fast_rate": "false"}
	db["PORTCHANNEL_MEMBER|PortChannel10|Ethernet0"] = map[string]string{"NULL": "NULL"}
	for _, r := range []*swtypes.NetworkRequest{
		{Kind: "PortChannel", Spec: json.RawMessage(`{"name":"PortChannel10","members":["Ethernet0"]}`)},
		{Kind: "L3Interface", Spec: json.RawMessage(`{"name":"PortChannel10","addresses":["192.0.2.1/31"]}`)},
	} {
		if _, err := planNetworkResource(db, r); err != nil {
			t.Errorf("%s: %v", r.Kind, err)
		}
	}
	if err := vlanLAGMemberSafe(db, "PortChannel10"); err != nil {
		t.Errorf("VLAN member: %v", err)
	}
}

func TestNetworkL3OwnTrafficRows(t *testing.T) {
	t.Parallel()
	for key, fields := range (vlanChangeDB{
		"PORT_QOS_MAP|Ethernet0":                              {"dscp_to_tc_map": "dscp"},
		"PORT_QOS_MAP|Ethernet4,Ethernet0":                    {"dscp_to_tc_map": "dscp"},
		"QUEUE|Ethernet0|5":                                   {"scheduler": "weighted"},
		"BUFFER_PORT_INGRESS_PROFILE_LIST|Ethernet0":          {"profile_list": "EXAMPLE_PROFILE"},
		"BUFFER_PORT_EGRESS_PROFILE_LIST|Ethernet4,Ethernet0": {"profile_list": "OUT_PROFILE"},
		"ACL_TABLE|OWN":                                       {"type": "L3", "stage": "INGRESS", "ports@": "Ethernet4,Ethernet0"},
		"ACL_RULE|EDGE|OWN":                                   {"PRIORITY": "10", "PACKET_ACTION": "DROP", "IN_PORTS": "Ethernet0"},
		"ACL_RULE|EDGE|REDIRECT":                              {"PRIORITY": "10", "REDIRECT_ACTION": "192.0.2.9@Ethernet0"},
	}) {
		t.Run(key, func(t *testing.T) {
			db := lagL3TrafficDB(t)
			db[key] = fields
			if _, err := planNetworkResource(db, lagL3BufferRequest()); err == nil || !strings.Contains(err.Error(), "interface Ethernet0 dependency in "+key) {
				t.Fatalf("own row: %v", err)
			}
		})
	}
}

func TestNetworkL3MalformedTrafficRows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, key string
		fields    map[string]string
	}{
		{"switch-wide map", "PORT_QOS_MAP|global", map[string]string{"dscp_to_tc_map": "dscp"}},
		{"port range", "PORT_QOS_MAP|Ethernet4-11", map[string]string{"dscp_to_tc_map": "dscp"}},
		{"unknown port", "PORT_QOS_MAP|Ethernet12", map[string]string{"dscp_to_tc_map": "dscp"}},
		{"unknown binding field", "PORT_QOS_MAP|Ethernet4", map[string]string{"pfc_enable": "3,4"}},
		{"missing map", "PORT_QOS_MAP|Ethernet4", map[string]string{"dscp_to_tc_map": "absent"}},
		{"map value", "DSCP_TO_TC_MAP|bad", map[string]string{"64": "0"}},
		{"map name", "TC_TO_QUEUE_MAP|a|b", map[string]string{"0": "0"}},
		{"scheduler field", "SCHEDULER|bad", map[string]string{"type": "STRICT", "ports": "all"}},
		{"VOQ queue", "QUEUE|host|asic0|Ethernet4|0", map[string]string{"scheduler": "weighted"}},
		{"queue index", "QUEUE|Ethernet4|all", map[string]string{"scheduler": "weighted"}},
		{"queue range", "QUEUE|Ethernet4|3-1", map[string]string{"scheduler": "weighted"}},
		{"queue field", "QUEUE|Ethernet4|1", map[string]string{"scheduler": "weighted", "wred_profile": "x"}},
		{"queue scheduler", "QUEUE|Ethernet4|1", map[string]string{"scheduler": "absent"}},
		{"ACL alias", "ACL_TABLE|BAD", map[string]string{"type": "L3", "ports@": "etp1"}},
		{"ACL on a VLAN", "ACL_TABLE|BAD", map[string]string{"type": "L3", "ports@": "Vlan10"}},
		{"ACL field", "ACL_TABLE|BAD", map[string]string{"type": "L3", "ports": "all"}},
		{"orphan rule", "ACL_RULE|ABSENT|R", map[string]string{"PRIORITY": "1", "PACKET_ACTION": "DROP"}},
		{"redirect", "ACL_RULE|EDGE|R", map[string]string{"PRIORITY": "1", "REDIRECT_ACTION": "192.0.2.1"}},
		{"redirect as packet action", "ACL_RULE|EDGE|R", map[string]string{"PRIORITY": "1", "PACKET_ACTION": "REDIRECT:etp1"}},
		{"rule alias", "ACL_RULE|EDGE|R", map[string]string{"PRIORITY": "1", "IN_PORTS": "etp1"}},
		{"buffer list port", "BUFFER_PORT_INGRESS_PROFILE_LIST|all", map[string]string{"profile_list": "EXAMPLE_PROFILE"}},
		{"buffer list direction", "BUFFER_PORT_EGRESS_PROFILE_LIST|Ethernet11", map[string]string{"profile_list": "EXAMPLE_PROFILE"}},
		{"buffer list profile", "BUFFER_PORT_INGRESS_PROFILE_LIST|Ethernet11", map[string]string{"profile_list": "EXAMPLE_PROFILE,absent"}},
		{"buffer list field", "BUFFER_PORT_INGRESS_PROFILE_LIST|Ethernet11", map[string]string{"profile_list": "EXAMPLE_PROFILE", "future": "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := lagL3TrafficDB(t)
			db[tc.key] = tc.fields
			if _, err := planNetworkResource(db, lagL3BufferRequest()); err == nil || !strings.Contains(err.Error(), "CONFIG_DB row "+tc.key+" ") {
				t.Fatalf("malformed row must be refused by name: %v", err)
			}
		})
	}
	for _, table := range []string{"WRED_PROFILE", "MIRROR_SESSION", "ACL_TABLE_TYPE", "PFC_WD"} {
		db := lagL3TrafficDB(t)
		db[table+"|x"] = map[string]string{"field": "value"}
		if _, err := planNetworkResource(db, lagL3BufferRequest()); err == nil || !strings.Contains(err.Error(), "unsupported table "+table+" elsewhere in CONFIG_DB") {
			t.Errorf("%s: %v", table, err)
		}
	}
}
