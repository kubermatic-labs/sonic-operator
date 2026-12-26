// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// lagL3BufferDB is the CONFIG_DB of issue 255: Ethernet0 is routed and only
// Ethernet11 has a buffer setting.
func lagL3BufferDB() vlanChangeDB {
	return vlanChangeDB{
		"PORT|Ethernet0":                   {"speed": "100000", "mtu": "9100"},
		"PORT|Ethernet4":                   {"speed": "100000", "mtu": "9100"},
		"PORT|Ethernet8":                   {"speed": "100000", "mtu": "9100"},
		"PORT|Ethernet11":                  {"speed": "25000", "mtu": "9100"},
		"INTERFACE|Ethernet0":              {"NULL": "NULL"},
		"INTERFACE|Ethernet0|192.0.2.1/31": {"NULL": "NULL"},
		"BUFFER_POOL|EXAMPLE_POOL":         {"type": "ingress", "mode": "dynamic", "size": "10875072", "xoff": "4194112"},
		"BUFFER_PROFILE|EXAMPLE_PROFILE":   {"pool": "EXAMPLE_POOL", "size": "0", "dynamic_th": "3"},
		"BUFFER_PG|Ethernet11|7":           {"profile": "EXAMPLE_PROFILE"},
	}
}

func lagL3BufferRequest() *agent.NetworkRequest {
	return &agent.NetworkRequest{Kind: "L3Interface", OwnerID: "l3-owner", Spec: json.RawMessage(`{"name":"Ethernet0","addresses":["192.0.2.1/31"]}`)}
}

func TestNetworkL3ForeignBufferRows(t *testing.T) {
	t.Parallel()
	egress := vlanChangeDB{
		"BUFFER_POOL|OUT_POOL":       {"type": "egress", "mode": "static", "size": "15982720"},
		"BUFFER_PROFILE|OUT_PROFILE": {"pool": "OUT_POOL", "size": "1518", "static_th": "15982720"},
	}
	for _, tc := range []struct {
		name string
		rows vlanChangeDB
	}{
		{"issue 255", nil},
		{"port list", vlanChangeDB{"BUFFER_PG|Ethernet4,Ethernet8|3-4": {"profile": "EXAMPLE_PROFILE"}}},
		{"queue", vlanChangeDB{"BUFFER_QUEUE|Ethernet11|0-2": {"profile": "OUT_PROFILE"}}},
		{"headroom profile", vlanChangeDB{
			"BUFFER_PROFILE|LOSSLESS": {"pool": "EXAMPLE_POOL", "size": "1248", "dynamic_th": "-3", "xon": "2288", "xoff": "35776", "xon_offset": "2288"},
			"BUFFER_PG|Ethernet8|3-4": {"profile": "LOSSLESS"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := lagL3BufferDB()
			maps.Copy(db, egress)
			maps.Copy(db, tc.rows)
			before, _ := json.Marshal(db)
			plan, err := planNetworkResource(db, lagL3BufferRequest())
			if err != nil {
				t.Fatal(err)
			}
			want := vlanChangeDB{"INTERFACE|Ethernet0": {"NULL": "NULL"}, "INTERFACE|Ethernet0|192.0.2.1/31": {"NULL": "NULL"}}
			if !reflect.DeepEqual(plan.Desired, want) {
				t.Fatalf("plan claims more than the interface: %v", plan.Desired)
			}
			if after, _ := json.Marshal(db); string(after) != string(before) {
				t.Fatal("planning changed the snapshot")
			}
		})
	}
}

// The buffer rows are the output of the operator's own buffer planners.
func TestNetworkL3OperatorBuffers(t *testing.T) {
	t.Parallel()
	db := lagL3BufferDB()
	maps.DeleteFunc(db, func(key string, _ map[string]string) bool { return strings.HasPrefix(key, "BUFFER_") })
	for _, r := range lagL3OperatorBufferRequests() {
		plan, err := planNetworkResource(db, r)
		if err != nil {
			t.Fatalf("%s: %v", r.Kind, err)
		}
		maps.Copy(db, plan.Desired)
	}
	if len(db["BUFFER_PG|Ethernet11|3-4"]) == 0 {
		t.Fatalf("buffer fixture incomplete: %v", db)
	}
	if _, err := planNetworkResource(db, lagL3BufferRequest()); err != nil {
		t.Fatal(err)
	}
}

func lagL3OperatorBufferRequests() []*agent.NetworkRequest {
	requests := []*agent.NetworkRequest{}
	for _, r := range [][2]string{
		{"BufferPool", `{"name":"lossless","type":"ingress","mode":"dynamic","size":10875072,"xoff":4194112}`},
		{"BufferProfile", `{"name":"headroom","pool":"lossless","size":1248,"dynamicThreshold":-3,"xon":2288,"xoff":35776,"xonOffset":2288}`},
		{"BufferPG", `{"interfaceName":"Ethernet11","range":"3-4","profile":"headroom"}`},
	} {
		requests = append(requests, &agent.NetworkRequest{Kind: r[0], OwnerID: "owner-" + r[0], Spec: json.RawMessage(r[1])})
	}
	return requests
}

func TestNetworkL3PortChannelForeignBufferRows(t *testing.T) {
	t.Parallel()
	db := lagL3BufferDB()
	delete(db, "INTERFACE|Ethernet0")
	delete(db, "INTERFACE|Ethernet0|192.0.2.1/31")
	db["PORTCHANNEL|PortChannel10"] = map[string]string{"admin_status": "up", "mtu": "9100", "min_links": "1", "fast_rate": "false"}
	db["PORTCHANNEL_MEMBER|PortChannel10|Ethernet0"] = map[string]string{"NULL": "NULL"}
	requests := []*agent.NetworkRequest{
		{Kind: "PortChannel", Spec: json.RawMessage(`{"name":"PortChannel10","members":["Ethernet0"]}`)},
		{Kind: "L3Interface", Spec: json.RawMessage(`{"name":"PortChannel10","addresses":["192.0.2.1/31"]}`)},
	}
	for _, r := range requests {
		if _, err := planNetworkResource(db, r); err != nil {
			t.Errorf("%s: %v", r.Kind, err)
		}
	}
	if err := vlanLAGMemberSafe(db, "PortChannel10"); err != nil {
		t.Errorf("VLAN member: %v", err)
	}
	// A row on a member port concerns the port channel.
	db["BUFFER_PG|Ethernet0-4|7"] = map[string]string{"profile": "EXAMPLE_PROFILE"}
	for _, r := range requests {
		if _, err := planNetworkResource(db, r); err == nil || !strings.Contains(err.Error(), "Ethernet0 dependency in BUFFER_PG|Ethernet0-4|7") {
			t.Errorf("%s with a buffer row on its member: %v", r.Kind, err)
		}
	}
	if err := vlanLAGMemberSafe(db, "PortChannel10"); err == nil {
		t.Error("VLAN member with a buffer row on its LAG member accepted")
	}
}

func TestNetworkL3OwnBufferRows(t *testing.T) {
	t.Parallel()
	for _, key := range []string{
		"BUFFER_PG|Ethernet0|7",
		"BUFFER_PG|Ethernet0,Ethernet4|3",
		"BUFFER_PG|Ethernet4,Ethernet0|3",
		"BUFFER_PG|Ethernet0-11|7",
		"BUFFER_PG|Ethernet4,Ethernet0-3|7",
		"BUFFER_PG|Ethernet11-0|7",
		"BUFFER_QUEUE|Ethernet0-Ethernet11|3",
		"BUFFER_QUEUE|host|asic0|Ethernet0|0",
		"BUFFER_PORT_INGRESS_PROFILE_LIST|Ethernet0",
	} {
		t.Run(key, func(t *testing.T) {
			db := lagL3BufferDB()
			db[key] = map[string]string{"profile": "EXAMPLE_PROFILE"}
			_, err := planNetworkResource(db, lagL3BufferRequest())
			if err == nil || !strings.Contains(err.Error(), "interface Ethernet0 dependency in "+key) {
				t.Fatalf("own buffer row: %v", err)
			}
		})
	}
	// The range includes Ethernet4 without spelling it out.
	db := lagL3BufferDB()
	db["BUFFER_PG|Ethernet0-11|7"] = map[string]string{"profile": "EXAMPLE_PROFILE"}
	if err := lagL3PortFree(db, "Ethernet8", ""); err == nil || !strings.Contains(err.Error(), "interface Ethernet8 dependency in BUFFER_PG|Ethernet0-11|7") {
		t.Fatalf("port inside a range: %v", err)
	}
}

func TestNetworkL3MalformedBufferRows(t *testing.T) {
	t.Parallel()
	pg := map[string]string{"profile": "EXAMPLE_PROFILE"}
	for _, tc := range []struct {
		name, key string
		fields    map[string]string
	}{
		{"port range", "BUFFER_PG|Ethernet4-11|7", pg},
		{"unknown port", "BUFFER_PG|Ethernet12|7", pg},
		{"list with unknown port", "BUFFER_PG|Ethernet4,Ethernet12|7", pg},
		{"list with empty port", "BUFFER_PG|Ethernet4,|7", pg},
		{"noncanonical port", "BUFFER_PG|Ethernet011|7", pg},
		{"alias", "BUFFER_PG|etp1|7", pg},
		{"all ports", "BUFFER_PG|all|7", pg},
		{"missing index", "BUFFER_PG|Ethernet11", pg},
		{"index too high", "BUFFER_PG|Ethernet11|8", pg},
		{"unknown field", "BUFFER_PG|Ethernet11|7", map[string]string{"profile": "EXAMPLE_PROFILE", "future": "x"}},
		{"missing profile", "BUFFER_PG|Ethernet11|7", map[string]string{"profile": "absent"}},
		{"wrong direction", "BUFFER_QUEUE|Ethernet11|7", pg},
		{"unused pool with unknown field", "BUFFER_POOL|UNUSED", map[string]string{"type": "ingress", "mode": "dynamic", "size": "1", "ports": "all"}},
		{"unused pool without size", "BUFFER_POOL|UNUSED", map[string]string{"type": "ingress", "mode": "dynamic"}},
		{"unused pool without type", "BUFFER_POOL|UNUSED", map[string]string{"mode": "dynamic", "size": "1"}},
		{"pool name with separator", "BUFFER_POOL|UNUSED|x", map[string]string{"type": "ingress", "mode": "dynamic", "size": "1"}},
		{"unused profile without pool", "BUFFER_PROFILE|UNUSED", map[string]string{"pool": "absent", "size": "0", "dynamic_th": "3"}},
		{"unused profile with unknown field", "BUFFER_PROFILE|UNUSED", map[string]string{"pool": "EXAMPLE_POOL", "size": "0", "dynamic_th": "3", "future": "x"}},
		{"unused profile with invalid headroom", "BUFFER_PROFILE|UNUSED", map[string]string{"pool": "EXAMPLE_POOL", "size": "0", "dynamic_th": "3", "xon": "-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := lagL3BufferDB()
			db[tc.key] = tc.fields
			_, err := planNetworkResource(db, lagL3BufferRequest())
			if err == nil || !strings.Contains(err.Error(), "CONFIG_DB row "+tc.key+" ") {
				t.Fatalf("malformed row must be refused by name: %v", err)
			}
		})
	}
	for _, table := range []string{"BUFFER_PORT_INGRESS_PROFILE_LIST", "BUFFER_PORT_EGRESS_PROFILE_LIST", "BUFFER_FUTURE"} {
		t.Run(table, func(t *testing.T) {
			db := lagL3BufferDB()
			db[table+"|Ethernet11"] = map[string]string{"profile_list": "EXAMPLE_PROFILE"}
			if _, err := planNetworkResource(db, lagL3BufferRequest()); err == nil || !strings.Contains(err.Error(), "unsupported table "+table+" elsewhere in CONFIG_DB") {
				t.Fatalf("unsupported table: %v", err)
			}
		})
	}
}

func TestNetworkL3RefusalIsDeterministic(t *testing.T) {
	t.Parallel()
	const want = "unsupported table MYSTERY_00 elsewhere in CONFIG_DB, not a problem with Ethernet0 itself"
	for range 50 {
		db := lagL3BufferDB()
		for i := range 10 {
			db[fmt.Sprintf("MYSTERY_%02d|row", i)] = map[string]string{"field": "value"}
		}
		if _, err := planNetworkResource(db, lagL3BufferRequest()); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("refusal = %v, want %q", err, want)
		}
	}
}
