// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

const (
	breakoutWhole = "1x100G[40G]"
	breakoutSplit = "4x25G[10G]"
)

// breakoutTestPlatform is a parent with four lanes whose alias changes with
// the mode, as on hardware (etp1, then etp1a to etp1d).
func breakoutTestPlatform() *breakoutPlatform {
	p := &breakoutPlatform{Port: "Ethernet0", Lanes: "49,50,51,52", DefaultMode: breakoutWhole, Modes: map[string]vlanChangeDB{
		breakoutWhole: {"Ethernet0": {"lanes": "49,50,51,52", "speed": "100000", "alias": "etp1", "index": "1", "subport": "0"}},
		breakoutSplit: {},
	}}
	for i := range 4 {
		p.Modes[breakoutSplit][fmt.Sprint("Ethernet", i)] = map[string]string{"lanes": fmt.Sprint(49 + i), "speed": "25000", "alias": fmt.Sprintf("etp1%c", 'a'+i), "index": "1", "subport": fmt.Sprint(i + 1)}
	}
	return p
}

// breakoutTestDB is a switch with the parent Ethernet0 and three other ports.
// SONiC rendered the same default rows for every port.
func breakoutTestDB() vlanChangeDB {
	db := vlanChangeDB{
		configDBInitialized:         {"__sonic_string__": "1"},
		"DEVICE_METADATA|localhost": {"platform": "test", "hwsku": "sku"},
		"BREAKOUT_CFG|Ethernet0":    {"brkout_mode": breakoutWhole},
		"CABLE_LENGTH|AZURE":        {},
		"INTERFACE|Ethernet4":       {"NULL": "NULL"},
	}
	for i, name := range []string{"Ethernet0", "Ethernet4", "Ethernet8", "Ethernet12"} {
		l := 49 + 4*i
		db["PORT|"+name] = map[string]string{"lanes": fmt.Sprintf("%d,%d,%d,%d", l, l+1, l+2, l+3), "speed": "100000", "alias": fmt.Sprint("etp", i+1), "index": fmt.Sprint(i + 1), "subport": "0", "admin_status": "up", "mtu": "9100"}
		db["PORT_QOS_MAP|"+name] = map[string]string{"tc_to_queue_map": "AZURE", "pfc_enable": "3,4"}
		db["BUFFER_PG|"+name+"|3-4"] = map[string]string{"profile": "pg_lossless_100000_5m_profile"}
		db["CABLE_LENGTH|AZURE"][name] = "5m"
	}
	db["PORT|Ethernet0"]["description"] = "uplink"
	return db
}

// savedJSON is db in the form of config_db.json.
func savedJSON(t *testing.T, db vlanChangeDB) []byte {
	t.Helper()
	tables := map[string]vlanChangeDB{}
	for key, fields := range db {
		table, row, ok := strings.Cut(key, "|")
		if !ok {
			continue
		}
		if tables[table] == nil {
			tables[table] = vlanChangeDB{}
		}
		tables[table][row] = fields
	}
	data, err := json.MarshalIndent(tables, "", "    ")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// readonlyBreakout is a backend on which every write fails the test.
func readonlyBreakout(t *testing.T, p *breakoutPlatform, db vlanChangeDB) *SonicBackend {
	t.Helper()
	saved := savedJSON(t, db)
	return &SonicBackend{
		resolveBreakout:     func(context.Context, string, map[string]string) (*breakoutPlatform, error) { return p, nil },
		breakoutSnapshot:    func(context.Context) (vlanChangeDB, string, error) { return cloneVLANChangeDB(db), "raw", nil },
		readSavedPortConfig: func() ([]byte, error) { return saved, nil },
		saveConfig: func(context.Context) *swtypes.Status {
			t.Error("the plan saved the configuration")
			return nil
		},
		breakoutOIDs: func(_ context.Context, names []string) (map[string]string, error) {
			out := map[string]string{}
			for _, n := range names {
				out[n] = "oid:0x" + strings.TrimPrefix(n, "Ethernet")
			}
			return out, nil
		},
		breakoutBusy:          func(context.Context, []string, map[string]string) ([]string, error) { return nil, nil },
		verifyBreakoutRuntime: func(context.Context, *breakoutPlatform, vlanChangeDB) error { return nil },
	}
}

// planBreakout plans requests on the CONFIG_DB m reads, as a snapshot does.
func planBreakout(t *testing.T, m *SonicBackend, requests []swtypes.PortBreakoutRequest, network *networkJournalState) (*breakoutChange, error) {
	t.Helper()
	db, _, err := m.readBreakoutDB(t.Context())
	if err != nil {
		return nil, err
	}
	return m.planPortBreakout(t.Context(), db, requests, network)
}

func splitEthernet0() []swtypes.PortBreakoutRequest {
	return []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: breakoutSplit, ChildAdminState: "down"}}
}

func TestPlanPortBreakoutSplit(t *testing.T) {
	db := breakoutTestDB()
	m := readonlyBreakout(t, breakoutTestPlatform(), db)
	got, err := planBreakout(t, m, splitEthernet0(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantAfter := vlanChangeDB{
		"BREAKOUT_CFG|Ethernet0": {"brkout_mode": breakoutSplit},
		// The name survives: it keeps its admin state and description, and
		// gets SONiC's alias, because the old one was SONiC's too.
		"PORT|Ethernet0": {"lanes": "49", "speed": "25000", "alias": "etp1a", "index": "1", "subport": "1", "admin_status": "up", "mtu": "9100", "description": "uplink"},
		"PORT|Ethernet1": {"lanes": "50", "speed": "25000", "alias": "etp1b", "index": "1", "subport": "2", "admin_status": "down", "mtu": "9100"},
		"PORT|Ethernet2": {"lanes": "51", "speed": "25000", "alias": "etp1c", "index": "1", "subport": "3", "admin_status": "down", "mtu": "9100"},
		"PORT|Ethernet3": {"lanes": "52", "speed": "25000", "alias": "etp1d", "index": "1", "subport": "4", "admin_status": "down", "mtu": "9100"},
	}
	if !reflect.DeepEqual(got.After, wantAfter) {
		t.Errorf("after:\n%v\nwant\n%v", got.After, wantAfter)
	}
	if want := (vlanChangeDB{"BREAKOUT_CFG|Ethernet0": db["BREAKOUT_CFG|Ethernet0"], "PORT|Ethernet0": db["PORT|Ethernet0"]}); !reflect.DeepEqual(got.Before, want) {
		t.Errorf("before: %v", got.Before)
	}
	if want := (vlanChangeDB{"PORT_QOS_MAP|Ethernet0": {"tc_to_queue_map": "AZURE", "pfc_enable": "3,4"}, "BUFFER_PG|Ethernet0|3-4": {"profile": "pg_lossless_100000_5m_profile"}, "CABLE_LENGTH|AZURE": {"Ethernet0": "5m"}}); !reflect.DeepEqual(got.Defaults.Remove, want) {
		t.Errorf("defaults to remove: %v", got.Defaults.Remove)
	}
	// buffermgrd writes the lossless priority group for the new speed.
	if got.Defaults.Create["PORT_QOS_MAP|Ethernet3"] == nil || got.Defaults.Create["CABLE_LENGTH|AZURE"]["Ethernet3"] != "5m" || got.Defaults.Create["BUFFER_PG|Ethernet3|3-4"] != nil {
		t.Errorf("defaults to create: %v", got.Defaults.Create)
	}
	if !maps.Equal(got.OIDs, map[string]string{"Ethernet0": "oid:0x0"}) {
		t.Errorf("OIDs: %v", got.OIDs)
	}
	if !reflect.DeepEqual(db, breakoutTestDB()) {
		t.Error("the plan changed its input")
	}
}

// splitDB is breakoutTestDB after the split.
func splitDB() vlanChangeDB {
	db := breakoutTestDB()
	p := breakoutTestPlatform()
	db["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] = breakoutSplit
	delete(db, "BUFFER_PG|Ethernet0|3-4")
	for name, fields := range p.Modes[breakoutSplit] {
		db["PORT|"+name] = maps.Clone(fields)
		db["PORT|"+name]["admin_status"] = "down"
		db["PORT|"+name]["mtu"] = "9100"
		db["PORT_QOS_MAP|"+name] = map[string]string{"tc_to_queue_map": "AZURE", "pfc_enable": "3,4"}
		db["BUFFER_PG|"+name+"|3-4"] = map[string]string{"profile": "pg_lossless_25000_5m_profile"}
		db["CABLE_LENGTH|AZURE"][name] = "5m"
	}
	return db
}

func TestPlanPortBreakoutMerge(t *testing.T) {
	for _, tc := range []struct{ alias, want string }{
		{"etp1a", "etp1"},      // SONiC's alias of the split gives way to the one of the whole port.
		{"my-port", "my-port"}, // One that somebody set is kept.
	} {
		db := splitDB()
		db["PORT|Ethernet0"]["alias"] = tc.alias
		m := readonlyBreakout(t, breakoutTestPlatform(), db)
		got, err := planBreakout(t, m, []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: breakoutWhole, ChildAdminState: "up"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := vlanChangeDB{
			"BREAKOUT_CFG|Ethernet0": {"brkout_mode": breakoutWhole},
			"PORT|Ethernet0":         {"lanes": "49,50,51,52", "speed": "100000", "alias": tc.want, "index": "1", "subport": "0", "admin_status": "down", "mtu": "9100"},
		}
		if !reflect.DeepEqual(got.After, want) || len(got.Before) != 5 || len(got.OIDs) != 4 {
			t.Errorf("merge: %+v", got)
		}
	}
}

// A row that refers to a port of the parent blocks the breakout, in every
// table of sonic-yang-models 202511 with a reference to a port, and in one
// without a model. The refusal names the row.
func TestPlanPortBreakoutForeignReferences(t *testing.T) {
	for _, row := range []struct {
		key    string
		fields map[string]string
	}{
		{"VLAN_MEMBER|Vlan100|Ethernet0", map[string]string{"tagging_mode": "tagged"}},
		{"PORTCHANNEL_MEMBER|PortChannel1|Ethernet0", map[string]string{"NULL": "NULL"}},
		{"INTERFACE|Ethernet0", map[string]string{"NULL": "NULL"}},
		{"INTERFACE|Ethernet0|10.0.0.0/31", map[string]string{"NULL": "NULL"}},
		{"VLAN_SUB_INTERFACE|Ethernet0.10", map[string]string{"admin_status": "up"}},
		{"VLAN_SUB_INTERFACE|Eth0.10", map[string]string{"admin_status": "up"}},
		{"ACL_TABLE|DATA", map[string]string{"type": "L3", "ports@": "Ethernet4,Ethernet0"}},
		{"BUFFER_PG|Ethernet0|0", map[string]string{"profile": "custom"}},
		{"BUFFER_QUEUE|Ethernet0|0-2", map[string]string{"profile": "custom"}},
		{"BUFFER_PORT_INGRESS_PROFILE_LIST|Ethernet0", map[string]string{"profile_list": "custom"}},
		{"BUFFER_PORT_EGRESS_PROFILE_LIST|Ethernet0", map[string]string{"profile_list": "custom"}},
		{"PORT_QOS_MAP|Ethernet0", map[string]string{"tc_to_queue_map": "CUSTOM"}},
		{"QUEUE|Ethernet0|3", map[string]string{"scheduler": "custom"}},
		{"PFC_WD|Ethernet0", map[string]string{"action": "drop"}},
		{"MIRROR_SESSION|m", map[string]string{"src_port": "Ethernet0"}},
		{"DHCP_SERVER_IPV4_PORT|Vlan100|Ethernet0", map[string]string{"ips": "10.0.0.2"}},
		{"DHCPV4_RELAY|Vlan100", map[string]string{"source_interface": "Ethernet0"}},
		{"LLDP_PORT|Ethernet0", map[string]string{"enabled": "false"}},
		{"MUX_CABLE|Ethernet0", map[string]string{"state": "auto"}},
		{"PORT_STORM_CONTROL|Ethernet0|broadcast", map[string]string{"kbps": "1000"}},
		{"PORT_PFC_ASYM|Ethernet0", map[string]string{"mode": "on"}},
		{"SFLOW_SESSION|Ethernet0", map[string]string{"sample_rate": "4000"}},
		{"NEIGH|Ethernet0|10.0.0.1", map[string]string{"neigh": "00:00:00:00:00:01"}},
		{"STP_PORT|Ethernet0", map[string]string{"enabled": "true"}},
		{"STATIC_ROUTE|default|10.1.0.0/16", map[string]string{"nexthop": "10.0.0.1", "ifname": "Ethernet0"}},
		{"SOMETHING_NEW|x", map[string]string{"y": "etp1"}},      // the alias
		{"SOMETHING_NEW|x", map[string]string{"y": "etp1c"}},     // an alias the split creates
		{"SOMETHING_NEW|x", map[string]string{"y": "Ethernet3"}}, // a port the split creates
		{"SOMETHING_NEW|x", map[string]string{"ports": "all"}},
	} {
		t.Run(row.key, func(t *testing.T) {
			db := breakoutTestDB()
			db[row.key] = row.fields
			got, err := planBreakout(t, readonlyBreakout(t, breakoutTestPlatform(), db), splitEthernet0(), nil)
			if err == nil || !strings.Contains(err.Error(), row.key) || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("plan %+v, error %v", got, err)
			}
			if errors.Is(err, txn.ErrNotReady) {
				t.Fatal("a foreign row is reported as a switch that is not ready")
			}
		})
	}
}

func TestPlanPortBreakoutRefusals(t *testing.T) {
	ethernet4 := &breakoutPlatform{Port: "Ethernet4", Lanes: "53,54,55,56", DefaultMode: breakoutWhole, Modes: map[string]vlanChangeDB{
		breakoutWhole: {"Ethernet4": {"lanes": "53,54,55,56", "speed": "100000", "alias": "etp2", "index": "2", "subport": "0"}},
		"2x50G":       {"Ethernet4": {"lanes": "53,54", "speed": "50000", "index": "2", "subport": "1"}, "Ethernet6": {"lanes": "55,56", "speed": "50000", "index": "2", "subport": "2"}},
	}}
	split := splitEthernet0()
	for _, tc := range []struct {
		name     string
		requests []swtypes.PortBreakoutRequest
		change   func(db vlanChangeDB, m *SonicBackend)
		network  *networkJournalState
		notReady bool
		want     []string
	}{
		{name: "abstract name", requests: []swtypes.PortBreakoutRequest{{Port: "eth0-0", Mode: breakoutSplit, ChildAdminState: "down"}}, want: []string{"invalid parent port"}},
		{name: "invalid mode", requests: []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: "4x25G;reboot", ChildAdminState: "down"}}, want: []string{"invalid breakout mode"}},
		{name: "admin state", requests: []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: breakoutSplit, ChildAdminState: "Up"}}, want: []string{"invalid child admin state"}},
		{name: "requested twice", requests: append(split, split...), want: []string{"requested twice"}},
		{name: "mode the platform does not have", requests: []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: "2x50G", ChildAdminState: "down"}}, want: []string{"does not offer the mode 2x50G, only " + breakoutWhole + ", " + breakoutSplit}},
		{name: "nothing to change", requests: []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: breakoutWhole, ChildAdminState: "down"}}, want: []string{"nothing to change"}},
		{name: "two parents", requests: append(split, swtypes.PortBreakoutRequest{Port: "Ethernet4", Mode: "2x50G", ChildAdminState: "down"}),
			change: func(db vlanChangeDB, _ *SonicBackend) {
				db["BREAKOUT_CFG|Ethernet4"] = map[string]string{"brkout_mode": breakoutWhole}
			}, want: []string{"Ethernet0, Ethernet4", "only one parent port"}},
		{name: "layout is no mode", change: func(db vlanChangeDB, _ *SonicBackend) { db["PORT|Ethernet0"]["lanes"] = "49,50" }, want: []string{"PORT|Ethernet0 has lanes"}},
		{name: "extra port of the parent", change: func(db vlanChangeDB, _ *SonicBackend) { db["PORT|Ethernet1"] = map[string]string{"lanes": "50"} }, want: []string{"PORT|Ethernet1 exists"}},
		{name: "foreign port on the lanes", change: func(db vlanChangeDB, _ *SonicBackend) { db["PORT|Ethernet99"] = map[string]string{"lanes": "49"} }, want: []string{"PORT|Ethernet99 uses lanes of Ethernet0"}},
		{name: "no BREAKOUT_CFG", change: func(db vlanChangeDB, _ *SonicBackend) { delete(db, "BREAKOUT_CFG|Ethernet0") }, want: []string{"BREAKOUT_CFG|Ethernet0"}},
		{name: "unknown port field", change: func(db vlanChangeDB, _ *SonicBackend) { db["PORT|Ethernet0"]["macsec"] = "x" }, want: []string{"PORT|Ethernet0 has the field macsec"}},
		{name: "unsaved change", change: func(db vlanChangeDB, m *SonicBackend) {
			saved := savedJSON(t, db)
			m.readSavedPortConfig = func() ([]byte, error) { return saved, nil }
			db["PORT|Ethernet0"]["mtu"] = "1500"
			db["CABLE_LENGTH|AZURE"]["Ethernet0"] = "5m"
		}, want: []string{"PORT|Ethernet0 differ", "config save"}},
		{name: "claimed port", network: &networkJournalState{Records: map[string]*networkRecord{"Port|Ethernet0": {Kind: "Port", OwnerID: "uid", Fields: vlanChangeDB{"PORT|Ethernet0": {"mtu": "9100"}}}}}, want: []string{"PORT|Ethernet0 (owned by Port Port|Ethernet0)"}},
		{name: "claimed port of another mode", network: &networkJournalState{Records: map[string]*networkRecord{"Port|Ethernet2": {Kind: "Port", OwnerID: "uid", Fields: vlanChangeDB{"PORT|Ethernet2": {"mtu": "9100"}}}}}, want: []string{"PORT|Ethernet2 (owned by"}},
		{name: "claimed default", network: &networkJournalState{Records: map[string]*networkRecord{"QoS|x": {Kind: "QoS", OwnerID: "uid", Fields: vlanChangeDB{"PORT_QOS_MAP|Ethernet0": {"tc_to_queue_map": "AZURE"}}}}}, want: []string{"PORT_QOS_MAP|Ethernet0 (owned by QoS QoS|x)"}},
		{name: "claimed cable length", network: &networkJournalState{Records: map[string]*networkRecord{"Buffer|x": {Kind: "Buffer", OwnerID: "uid", Fields: vlanChangeDB{"CABLE_LENGTH|AZURE": {"Ethernet0": "5m"}}}}}, want: []string{"CABLE_LENGTH|AZURE (owned by"}},

		{name: "CONFIG_DB not loaded", change: func(db vlanChangeDB, _ *SonicBackend) { delete(db, configDBInitialized) }, notReady: true, want: []string{configDBInitialized}},
		{name: "runtime differs", change: func(_ vlanChangeDB, m *SonicBackend) {
			m.verifyBreakoutRuntime = func(context.Context, *breakoutPlatform, vlanChangeDB) error {
				return errors.New("APPL_DB has no PORT_TABLE:Ethernet0")
			}
		}, notReady: true, want: []string{"APPL_DB has no PORT_TABLE:Ethernet0"}},
		{name: "no OID", change: func(_ vlanChangeDB, m *SonicBackend) {
			m.breakoutOIDs = func(context.Context, []string) (map[string]string, error) { return map[string]string{}, nil }
		}, notReady: true, want: []string{"no OID for Ethernet0"}},
		{name: "port in use", change: func(_ vlanChangeDB, m *SonicBackend) {
			m.breakoutBusy = func(context.Context, []string, map[string]string) ([]string, error) {
				return []string{"APPL_DB INTF_TABLE:Ethernet0"}, nil
			}
		}, notReady: true, want: []string{"orchagent still holds APPL_DB INTF_TABLE:Ethernet0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := breakoutTestDB()
			m := readonlyBreakout(t, breakoutTestPlatform(), db)
			m.resolveBreakout = func(_ context.Context, port string, _ map[string]string) (*breakoutPlatform, error) {
				if port == "Ethernet4" {
					return ethernet4, nil
				}
				return breakoutTestPlatform(), nil
			}
			m.readSavedPortConfig = func() ([]byte, error) { return savedJSON(t, db), nil }
			if tc.change != nil {
				tc.change(db, m)
			}
			requests := tc.requests
			if requests == nil {
				requests = split
			}
			got, err := planBreakout(t, m, requests, tc.network)
			if err == nil {
				t.Fatalf("accepted: %+v", got)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q lacks %q", err, want)
				}
			}
			if errors.Is(err, txn.ErrNotReady) != tc.notReady {
				t.Errorf("not ready = %v, want %v: %v", !tc.notReady, tc.notReady, err)
			}
		})
	}
}

// Old children with different MTUs leave the MTU of the new port open.
func TestPlanPortBreakoutDifferentMTUs(t *testing.T) {
	db := splitDB()
	db["PORT|Ethernet2"]["mtu"] = "1500"
	_, err := planBreakout(t, readonlyBreakout(t, breakoutTestPlatform(), db), []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: breakoutWhole, ChildAdminState: "up"}}, nil)
	if err == nil || !strings.Contains(err.Error(), `PORT|Ethernet2 mtu "1500"`) {
		t.Fatal(err)
	}
}

// Only a BUFFER_PG row of one of its keys whose only field is a profile it
// writes there is buffermgrd's.
func TestBreakoutLosslessRowIsNarrow(t *testing.T) {
	for _, tc := range []struct {
		key    string
		fields map[string]string
		want   bool
	}{
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, true},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_300m_profile"}, false},
		{"BUFFER_PG|Ethernet4|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, false},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile", "xoff": "1"}, false},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "ingress_lossy_profile"}, false},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"other": "pg_lossless_25000_5m_profile"}, false},
		{"BUFFER_QUEUE|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, false},
		{"BUFFER_PG|Ethernet0|6", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, false},
		{"BUFFER_PG|Ethernet0|3", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, false},
		{"BUFFER_PG|Ethernet0", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, false},
	} {
		if got := (breakoutLosslessRows{"BUFFER_PG|Ethernet0|3-4": {"pg_lossless_100000_5m_profile", "pg_lossless_25000_5m_profile"}}).row(tc.key, tc.fields); got != tc.want {
			t.Errorf("%s %v: %v, want %v", tc.key, tc.fields, got, tc.want)
		}
	}
}

func TestBreakoutSavedRows(t *testing.T) {
	got, err := breakoutSavedRows([]byte(`{"PORT":{"Ethernet0":{"lanes":"1,2","adv_speeds":["1","2"]}},"PFC_WD":{"GLOBAL":{}},"SNMP_COMMUNITY":{"secret":{"TYPE":7}}}`))
	want := vlanChangeDB{"PORT|Ethernet0": {"lanes": "1,2", "adv_speeds@": "1,2"}, "PFC_WD|GLOBAL": {"NULL": "NULL"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"", "null", "[]", `{"PORT":[]}`, `{"PORT":{"Ethernet0":{"mtu":9100}}}`} {
		if got, err := breakoutSavedRows([]byte(bad)); err == nil {
			t.Errorf("%q accepted: %v", bad, got)
		}
	}
}

func TestBreakoutPlatformValidation(t *testing.T) {
	for name, change := range map[string]func(p *breakoutPlatform){
		"overlap":         func(p *breakoutPlatform) { p.Modes[breakoutSplit]["Ethernet1"]["lanes"] = "49" },
		"missing lane":    func(p *breakoutPlatform) { delete(p.Modes[breakoutSplit], "Ethernet1") },
		"foreign lane":    func(p *breakoutPlatform) { p.Modes[breakoutSplit]["Ethernet1"]["lanes"] = "99" },
		"speed":           func(p *breakoutPlatform) { p.Modes[breakoutSplit]["Ethernet1"]["speed"] = "0" },
		"missing default": func(p *breakoutPlatform) { p.DefaultMode = "1x40G" },
		"child name": func(p *breakoutPlatform) {
			p.Modes[breakoutSplit]["eth1"] = p.Modes[breakoutSplit]["Ethernet1"]
			delete(p.Modes[breakoutSplit], "Ethernet1")
		},
	} {
		p := breakoutTestPlatform()
		if err := validateBreakoutPlatform(p); err != nil {
			t.Fatal(err)
		}
		change(p)
		if err := validateBreakoutPlatform(p); err == nil {
			t.Errorf("%s: unsafe platform capability accepted", name)
		}
	}
}

func TestBreakoutRuntimeEvidence(t *testing.T) {
	target := vlanChangeDB{"PORT|Ethernet0": {"lanes": "49,50", "speed": "50000", "admin_status": "up", "mtu": "9100"}}
	for _, tc := range []struct{ name, want string }{
		{"exact, carrier down", ""},
		{"wrong lanes", "has lanes"}, {"wrong speed", "has speed"},
		{"missing APPL", "APPL_DB has no PORT_TABLE:Ethernet0"}, {"stale APPL", "APPL_DB still has PORT_TABLE:Ethernet1"},
		{"foreign lanes", "PORT_TABLE:Ethernet99 uses lanes"}, {"missing STATE", "STATE_DB has no"},
		{"stale kernel", "kernel still has Ethernet1"}, {"missing kernel", "kernel has no Ethernet0"},
		{"unknown netlink error", "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, dbs, _ := newTestBackend(t)
			p := &breakoutPlatform{Port: "Ethernet0", Lanes: "49,50", DefaultMode: "1x50G", Modes: map[string]vlanChangeDB{
				"1x50G": {"Ethernet0": {"lanes": "49,50", "speed": "50000"}},
				"2x25G": {"Ethernet0": {"lanes": "49", "speed": "25000"}, "Ethernet1": {"lanes": "50", "speed": "25000"}},
			}}
			appl := dbs["APPL_DB"].hashes
			appl["PORT_TABLE:Ethernet0"] = maps.Clone(target["PORT|Ethernet0"])
			appl["PORT_TABLE:Ethernet0"]["oper_status"] = "down"
			if tc.name != "missing STATE" {
				dbs["STATE_DB"].hashes["PORT_TABLE|Ethernet0"] = map[string]string{"state": "ok"}
			}
			m.linkByName = func(name string) (netlink.Link, error) {
				if tc.name == "unknown netlink error" && name == "Ethernet1" {
					return nil, errors.New("permission denied")
				}
				if name == "Ethernet1" && tc.name != "stale kernel" || name == "Ethernet0" && tc.name == "missing kernel" {
					return nil, netlink.LinkNotFoundError{}
				}
				return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
			}
			switch tc.name {
			case "wrong lanes":
				appl["PORT_TABLE:Ethernet0"]["lanes"] = "50,49"
			case "wrong speed":
				appl["PORT_TABLE:Ethernet0"]["speed"] = "25000"
			case "missing APPL":
				delete(appl, "PORT_TABLE:Ethernet0")
			case "stale APPL":
				appl["PORT_TABLE:Ethernet1"] = map[string]string{"lanes": "50", "speed": "25000"}
			case "foreign lanes":
				appl["PORT_TABLE:Ethernet99"] = map[string]string{"lanes": "49", "speed": "25000"}
			}
			err := m.checkBreakoutRuntime(t.Context(), p, target)
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runtime check: %v, want %q", err, tc.want)
			}
		})
	}
}

// The signals portsyncd writes next to the ports are not ports: PortInitDone
// has lanes=0, and many switches have a port on lane 0.
func TestBreakoutRuntimeEvidenceLaneZero(t *testing.T) {
	m, dbs, _ := newTestBackend(t)
	p := &breakoutPlatform{Port: "Ethernet0", Lanes: "0,1", DefaultMode: "1x50G", Modes: map[string]vlanChangeDB{"1x50G": {"Ethernet0": {"lanes": "0,1", "speed": "50000"}}}}
	m.linkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
	}
	appl := dbs["APPL_DB"].hashes
	appl["PORT_TABLE:Ethernet0"] = map[string]string{"lanes": "0,1", "speed": "50000"}
	appl["PORT_TABLE:PortInitDone"] = map[string]string{"lanes": "0"}
	appl["PORT_TABLE:PortConfigDone"] = map[string]string{"count": "32"}
	dbs["STATE_DB"].hashes["PORT_TABLE|Ethernet0"] = map[string]string{"state": "ok"}
	target := vlanChangeDB{"PORT|Ethernet0": {"lanes": "0,1", "speed": "50000"}}
	if err := m.checkBreakoutRuntime(t.Context(), p, target); err != nil {
		t.Fatal(err)
	}
	appl["PORT_TABLE:Ethernet99"] = map[string]string{"lanes": "0"}
	if err := m.checkBreakoutRuntime(t.Context(), p, target); err == nil || !strings.Contains(err.Error(), "PORT_TABLE:Ethernet99 uses lanes") {
		t.Fatalf("a port on lane 0 is not seen: %v", err)
	}
}

// What orchagent holds on a port, also through a sub-interface by its long or
// short name, is listed; the same on another port is not.
func TestBreakoutRuntimeUsers(t *testing.T) {
	m, dbs, _ := newTestBackend(t)
	asic := &redisFixture{hashes: map[string]map[string]string{
		"ASIC_STATE:SAI_OBJECT_TYPE_ROUTER_INTERFACE:oid:0x6": {"SAI_ROUTER_INTERFACE_ATTR_PORT_ID": "oid:0x1"},
		"ASIC_STATE:SAI_OBJECT_TYPE_BRIDGE_PORT:oid:0x7":      {"SAI_BRIDGE_PORT_ATTR_PORT_ID": "oid:0x9"},
		"ASIC_STATE:SAI_OBJECT_TYPE_LAG_MEMBER:oid:0x8":       {"SAI_LAG_MEMBER_ATTR_PORT_ID": "oid:0x1"},
	}, fail: map[string]error{}}
	client := redis.NewClient(&redis.Options{MaxRetries: -1})
	client.AddHook(asic)
	t.Cleanup(func() { _ = client.Close() })
	m.clientPool["ASIC_DB"] = client
	for _, key := range []string{"INTF_TABLE:Ethernet0", "INTF_TABLE:Eth0.10", "INTF_TABLE:Ethernet0.20:203.0.113.190", "NEIGH_TABLE:Eth0.10:203.0.113.191", "INTF_TABLE:Ethernet4", "INTF_TABLE:Eth4.10", "INTF_TABLE:Ethernet01"} {
		dbs["APPL_DB"].hashes[key] = map[string]string{"NULL": "NULL"}
	}
	got, err := m.breakoutRuntimeUsers(t.Context(), []string{"Ethernet0"}, map[string]string{"Ethernet0": "oid:0x1"})
	want := []string{"APPL_DB INTF_TABLE:Eth0.10", "APPL_DB INTF_TABLE:Ethernet0", "APPL_DB INTF_TABLE:Ethernet0.20:203.0.113.190", "APPL_DB NEIGH_TABLE:Eth0.10:203.0.113.191", "ASIC_DB lag member on Ethernet0", "ASIC_DB router interface on Ethernet0"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%v\n%v, want\n%v", err, got, want)
	}
}

func TestBreakoutPFCGroups(t *testing.T) {
	for in, want := range map[string][]string{
		"": nil, "3,4": {"3-4"}, "4,3": {"3-4"}, "3": {"3"}, "3,4,6": {"3-4", "6"}, "0,2,3,x,7": {"0", "2-3", "7"},
	} {
		if got := breakoutPFCGroups(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}

// Rows of buffermgrd need not be saved; a lossless row of another group must.
func TestBreakoutSavedDiffersLossless(t *testing.T) {
	saved, running := breakoutTestDB(), breakoutTestDB()
	delete(saved, "BUFFER_PG|Ethernet0|3-4")
	running["BUFFER_PG|Ethernet0|6"] = map[string]string{"profile": "pg_lossless_100000_5m_profile"}
	got := breakoutSavedDiffers(running, saved, breakoutTestPlatform())
	if want := []string{"BUFFER_PG|Ethernet0|6"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}
