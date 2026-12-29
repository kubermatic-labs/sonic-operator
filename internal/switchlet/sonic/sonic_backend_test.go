// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"maps"
	"net"
	"path"
	"reflect"
	"sort"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

// Intercept commands before go-redis opens a connection. Unexpected commands fail
// rather than accidentally reaching a real Redis instance.
type redisFixture struct {
	hashes map[string]map[string]string
	writes []string
	fail   map[string]error
	before func(context.Context, redis.Cmder)
}

func (f *redisFixture) DialHook(_ redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, fmt.Errorf("unexpected Redis connection")
	}
}

func (f *redisFixture) ProcessPipelineHook(_ redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error {
		return fmt.Errorf("unexpected Redis pipeline")
	}
}

func (f *redisFixture) ProcessHook(_ redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if f.before != nil {
			f.before(ctx, cmd)
		}
		if err := ctx.Err(); err != nil {
			cmd.SetErr(err)
			return err
		}
		if err := f.fail[cmd.Name()]; err != nil {
			cmd.SetErr(err)
			return err
		}
		args := cmd.Args()
		var key string
		if len(args) > 1 {
			key = fmt.Sprint(args[1])
		}
		switch cmd.Name() {
		case "ping":
			cmd.(*redis.StatusCmd).SetVal("PONG")
		case "keys":
			var keys []string
			for k := range f.hashes {
				if match, _ := path.Match(key, k); match {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			cmd.(*redis.StringSliceCmd).SetVal(keys)
		case "exists":
			if len(f.hashes[key]) > 0 {
				cmd.(*redis.IntCmd).SetVal(1)
			}
		case "hgetall":
			cmd.(*redis.MapStringStringCmd).SetVal(maps.Clone(f.hashes[key]))
		case "hget":
			value, ok := f.hashes[key][fmt.Sprint(args[2])]
			if !ok {
				cmd.SetErr(redis.Nil)
				return redis.Nil
			}
			cmd.(*redis.StringCmd).SetVal(value)
		case "hset":
			f.writes = append(f.writes, fmt.Sprint(args))
			if f.hashes[key] == nil {
				f.hashes[key] = map[string]string{}
			}
			for i := 2; i < len(args); i += 2 {
				f.hashes[key][fmt.Sprint(args[i])] = fmt.Sprint(args[i+1])
			}
			cmd.(*redis.IntCmd).SetVal(1)
		case "hdel":
			f.writes = append(f.writes, fmt.Sprint(args))
			delete(f.hashes[key], fmt.Sprint(args[2]))
			cmd.(*redis.IntCmd).SetVal(1)
		default:
			err := fmt.Errorf("unexpected Redis command %s", cmd.Name())
			cmd.SetErr(err)
			return err
		}
		return nil
	}
}

func newTestBackend(t *testing.T) (*SonicBackend, map[string]*redisFixture, *int) {
	t.Helper()
	m := &SonicBackend{clientPool: map[string]*redis.Client{}}
	dbs := map[string]*redisFixture{}
	for _, name := range []string{"CONFIG_DB", "STATE_DB", "APPL_DB"} {
		fixture := &redisFixture{hashes: map[string]map[string]string{}, fail: map[string]error{}}
		client := redis.NewClient(&redis.Options{MaxRetries: -1})
		client.AddHook(fixture)
		t.Cleanup(func() { _ = client.Close() })
		m.clientPool[name] = client
		dbs[name] = fixture
	}
	saves := 0
	m.saveConfig = func(context.Context) *swtypes.Status { saves++; return nil }
	m.linkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{
			Name: name, HardwareAddr: net.HardwareAddr{2, 0, 0, 0, 0, 1},
		}}, nil
	}
	m.versionInfo = func() (map[string]string, error) { return nil, fmt.Errorf("no version file") }
	return m, dbs, &saves
}

func TestInterfaceStatusSources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, configured, state, oper string
		wantAdmin, wantOper           swtypes.DeviceStatus
	}{
		{"configured up, link down", "up", "down", "down", swtypes.StatusUp, swtypes.StatusDown},
		{"configured down, link up", "down", "up", "up", swtypes.StatusDown, swtypes.StatusUp},
		{"missing admin", "", "up", "up", swtypes.StatusUnknown, swtypes.StatusUp},
		{"invalid admin", "invalid", "up", "down", swtypes.StatusUnknown, swtypes.StatusDown},
		{"unknown operation", "up", "down", "", swtypes.StatusUp, swtypes.StatusUnknown},
		{"invalid operation", "up", "down", "invalid", swtypes.StatusUp, swtypes.StatusUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, dbs, saves := newTestBackend(t)
			fields := map[string]string{"alias": "Ethernet1/1"}
			if tc.configured != "" {
				fields["admin_status"] = tc.configured
			}
			dbs["CONFIG_DB"].hashes["PORT|Ethernet0"] = fields
			dbs["STATE_DB"].hashes["PORT_TABLE|Ethernet0"] = map[string]string{"admin_status": tc.state}
			dbs["APPL_DB"].hashes["PORT_TABLE:Ethernet0"] = map[string]string{"oper_status": tc.oper}
			got, status := m.GetInterface(t.Context(), &swtypes.Interface{Name: "eth0-0"})
			if status != nil {
				t.Fatalf("GetInterface: %v", status)
			}
			list, status := m.ListInterfaces(t.Context())
			if status != nil || list == nil || len(list.Items) != 1 {
				t.Fatalf("ListInterfaces: list=%+v status=%v", list, status)
			}
			for _, iface := range []swtypes.Interface{*got, list.Items[0]} {
				if iface.AdminStatus != tc.wantAdmin || iface.OperationStatus != tc.wantOper {
					t.Errorf("statuses=(%q, %q), want (%q, %q)", iface.AdminStatus, iface.OperationStatus, tc.wantAdmin, tc.wantOper)
				}
				if iface.AliasName != fields["alias"] || iface.NativeName != "Ethernet0" || iface.Name != "eth0-0" {
					t.Errorf("interface identity changed: %+v", iface)
				}
			}
			if len(dbs["CONFIG_DB"].writes) != 0 || *saves != 0 {
				t.Fatal("reads must not mutate config")
			}
		})
	}
}

func TestGetDeviceInfoVersionFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, redisVersion, yamlVersion, buildVersion, want string
	}{
		{"build version", "", "", "202505.1", "202505.1"},
		{"legacy yaml version", "", "legacy", "build", "legacy"},
		{"redis wins", "redis", "yaml", "build", "redis"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, dbs, _ := newTestBackend(t)
			dbs["CONFIG_DB"].hashes["DEVICE_METADATA|localhost"] = map[string]string{
				"mac": "02:00:00:00:00:01", "sonic_os_version": tc.redisVersion,
			}
			m.versionInfo = func() (map[string]string, error) {
				return map[string]string{"sonic_os_version": tc.yamlVersion, "build_version": tc.buildVersion, "hwsku": "sku", "asic_type": "asic"}, nil
			}
			got, status := m.GetDeviceInfo(t.Context())
			if status != nil || got == nil || got.SonicOSVersion != tc.want || got.Hwsku != "sku" || got.AsicType != "asic" {
				t.Fatalf("device=%+v status=%v, want version=%q", got, status, tc.want)
			}
		})
	}
}

func TestListPortsIndexInventory(t *testing.T) {
	t.Parallel()
	m, dbs, _ := newTestBackend(t)
	config := dbs["CONFIG_DB"]
	add := func(n, index int) {
		name := fmt.Sprintf("Ethernet%d", n)
		config.hashes["PORT|"+name] = map[string]string{"index": fmt.Sprint(index), "alias": fmt.Sprintf("port%d", index)}
		dbs["APPL_DB"].hashes["PORT_TABLE:"+name] = map[string]string{"oper_status": "up"}
	}
	for n := range 4 {
		add(n, 1)
	}
	for n := 4; n <= 124; n += 4 {
		add(n, n/4+1)
	}
	add(129, 33)
	add(131, 34)
	if len(config.hashes) != 37 {
		t.Fatalf("fixture has %d logical interfaces, want 37", len(config.hashes))
	}
	got, status := m.ListPorts(t.Context())
	if status != nil || got == nil || len(got.Items) != 34 {
		t.Fatalf("ports=%+v status=%v, want 34 physical parents", got, status)
	}
	seen := map[string]bool{}
	for _, port := range got.Items {
		if seen[port.Name] || config.hashes["PORT|"+port.Name] == nil {
			t.Errorf("duplicate or fabricated port: %+v", port)
		}
		seen[port.Name] = true
		if port.Alias != config.hashes["PORT|"+port.Name]["alias"] {
			t.Errorf("incorrect alias: %+v", port)
		}
	}
	for _, name := range []string{"Ethernet0", "Ethernet129", "Ethernet131"} {
		if !seen[name] {
			t.Errorf("missing parent %s", name)
		}
	}
	for _, name := range []string{"Ethernet1", "Ethernet2", "Ethernet3", "Ethernet128"} {
		if seen[name] {
			t.Errorf("fabricated or duplicate parent %s", name)
		}
	}
}

func TestListPortsLegacyAndConservativeFallback(t *testing.T) {
	t.Parallel()
	m, dbs, _ := newTestBackend(t)
	dbs["CONFIG_DB"].hashes = map[string]map[string]string{
		"PORT|Ethernet0":    {"index": "1", "alias": "configured"},
		"PORT|Ethernet1":    {"index": "1"},
		"PORT|Ethernet8":    {"index": "invalid"},
		"PORT|Ethernet9":    {"index": ""},
		"PORT|Ethernet10.1": {"index": "4"},
		"PORT|PortChannel1": {"index": "5"},
	}
	dbs["APPL_DB"].hashes = map[string]map[string]string{
		"PORT_TABLE:Ethernet0":  {"parent_port": "Ethernet0", "alias": "stale"},
		"PORT_TABLE:Ethernet1":  {"parent_port": "Ethernet1"},
		"PORT_TABLE:Ethernet4":  {"parent_port": "Ethernet4", "alias": "legacy"},
		"PORT_TABLE:Ethernet5":  {"parent_port": "Ethernet4"},
		"PORT_TABLE:Ethernet12": {"parent_port": "Ethernet12"},
	}
	got, status := m.ListPorts(t.Context())
	if status != nil || got == nil {
		t.Fatalf("ListPorts: %v", status)
	}
	want := map[string]string{"Ethernet0": "configured", "Ethernet4": "legacy", "Ethernet12": "Ethernet12"}
	actual := map[string]string{}
	for _, port := range got.Items {
		actual[port.Name] = port.Alias
	}
	if !reflect.DeepEqual(actual, want) || len(got.Items) != len(want) {
		t.Errorf("ports=%v, want=%v", got.Items, want)
	}
}

func TestInterfaceWithoutAlias(t *testing.T) {
	t.Parallel()
	m, dbs, _ := newTestBackend(t)
	dbs["CONFIG_DB"].hashes["PORT|Ethernet0"] = map[string]string{"admin_status": "up"}
	got, status := m.GetInterface(t.Context(), &swtypes.Interface{Name: "Ethernet0"})
	if status != nil || got == nil || got.AliasName != "" {
		t.Fatalf("GetInterface: got=%+v status=%v", got, status)
	}
	list, status := m.ListInterfaces(t.Context())
	if status != nil || list == nil || len(list.Items) != 1 || list.Items[0].AliasName != "" {
		t.Fatalf("ListInterfaces: list=%+v status=%v", list, status)
	}
}

func TestListPortsChoosesLowestNumericMember(t *testing.T) {
	t.Parallel()
	m, dbs, _ := newTestBackend(t)
	dbs["CONFIG_DB"].hashes = map[string]map[string]string{
		"PORT|Ethernet8":  {"index": "0", "alias": "parent"},
		"PORT|Ethernet10": {"index": "0"},
	}
	got, status := m.ListPorts(t.Context())
	if status != nil || got == nil || len(got.Items) != 1 || got.Items[0].Name != "Ethernet8" {
		t.Fatalf("ports=%+v status=%v, want only Ethernet8", got, status)
	}
}

func TestGetInterfaceNeighborRemoteDescription(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, description, portID, want string }{
		{"SONiC", "Ethernet16", "unused", "eth4-0"},
		{"Linux", "ens1f0", "unused", "ens1f0"},
		{"description", "uplink to rack 1", "unused", "uplink to rack 1"},
		{"suffix", "Ethernet16 uplink", "unused", "Ethernet16 uplink"},
		{"subinterface", "Ethernet16.1", "unused", "Ethernet16.1"},
		{"invalid SONiC", "Ethernet-1", "unused", "Ethernet-1"},
		{"fallback", "", "Eth5(Port5)", "Eth5(Port5)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, dbs, saves := newTestBackend(t)
			dbs["APPL_DB"].hashes["LLDP_ENTRY_TABLE:Ethernet0"] = map[string]string{
				"lldp_rem_chassis_id": "02:00:00:00:00:02", "lldp_rem_sys_name": "neighbor",
				"lldp_rem_port_desc": tc.description, "lldp_rem_port_id": tc.portID,
			}
			got, status := m.GetInterfaceNeighbor(t.Context(), &swtypes.Interface{Name: "eth0-0"})
			if status != nil || got == nil || got.Handle != tc.want {
				t.Fatalf("neighbor=%+v status=%v, want handle=%q", got, status, tc.want)
			}
			if *saves != 0 || len(dbs["CONFIG_DB"].writes) != 0 {
				t.Fatal("LLDP read mutated config")
			}
		})
	}
}
