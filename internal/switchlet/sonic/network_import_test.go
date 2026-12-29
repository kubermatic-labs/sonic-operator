// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic/importtest"
)

func importObjects(r *switchcommand.ImportReport, kind string) []string {
	var out []string
	for _, o := range r.Objects {
		if o.Kind == kind {
			out = append(out, string(o.Spec))
		}
	}
	return out
}

// importGap returns the reasons for which a field of a row is a gap.
func importGap(r *switchcommand.ImportReport, key, field string) []string {
	table, row, _ := strings.Cut(key, "|")
	var out []string
	for _, g := range r.Gaps {
		if g.Table == table && slices.Contains(g.Keys, row) && (field == "" && len(g.Fields) == 0 || slices.Contains(g.Fields, field)) {
			out = append(out, g.Reason)
		}
	}
	return out
}

// The fixtures together have at least one object of every kind.
func TestImportFixturesHoldEveryKind(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range importtest.Fixtures {
		for _, o := range ImportSnapshot(importtest.Load(f), ImportHost{}).Objects {
			seen[o.Kind] = true
		}
	}
	for _, kind := range ImportedKinds() {
		if !seen[kind] {
			t.Errorf("no fixture has a %s that is imported", kind)
		}
	}
}

// Every field of every row is in an object or in a gap, and not in both.
func TestImportAccountsForEveryField(t *testing.T) {
	for _, f := range importtest.Fixtures {
		db := importtest.Load(f)
		db["UNKNOWN_TABLE|row"] = map[string]string{"field": "value"}
		db["UNKNOWN_TABLE|empty"] = map[string]string{"NULL": "NULL"}
		db["SINGLE_KEY"] = map[string]string{"field": "value"}
		r := ImportSnapshot(db, ImportHost{})
		covered, withheld := map[string][]string{}, map[string]int{}
		for _, o := range r.Objects {
			for _, row := range o.Rows {
				covered[row.Key] = append(covered[row.Key], row.Fields...)
			}
		}
		for _, g := range r.Gaps {
			withheld[g.Table] += g.Withheld
			if g.Reason == "" {
				t.Errorf("%s: a gap in %s without a reason", f, g.Table)
			}
		}
		for key, row := range db {
			table, _, _ := strings.Cut(key, "|")
			if withheld[table] > 0 {
				continue
			}
			if strings.HasPrefix(key, "SNMP_COMMUNITY|") {
				if len(covered["SNMP_COMMUNITY|(withheld)"]) == 0 {
					t.Errorf("%s: the community is in no object and no gap", f)
				}
				continue
			}
			if key == "SNMP|CONTACT" {
				continue
			}
			if len(row) == 1 && row["NULL"] != "" {
				if (len(covered[key]) > 0) == (len(importGap(r, key, "")) > 0) {
					t.Errorf("%s: %s is not in exactly one object or gap", f, key)
				}
				continue
			}
			for field := range row {
				if field == "NULL" {
					continue
				}
				in, gaps := slices.Contains(covered[key], field), importGap(r, key, strings.TrimSuffix(field, "@"))
				if in == (len(gaps) > 0) || len(gaps) > 1 {
					t.Errorf("%s: %s %s: in an object %t, gaps %q", f, key, field, in, gaps)
				}
			}
		}
	}
}

// No report holds a secret, nor anything a secret was planted in: values and
// keys of the credential tables, fields named like one, and reasons.
func TestImportReportsNoSecret(t *testing.T) {
	db := importtest.Load("leaf")
	mlag := importtest.Load("mlag")
	secrets := []string{"example-community-1", "example-bgp-password", "example-tacacs-key", "example-user", "example-auth-pass", "example-priv-pass"}
	for key, field := range map[string]string{"NTP_KEY|7": "value", "RADIUS_SERVER|192.0.2.70": "passkey", "BGP_PEER_GROUP|default|PG": "auth_password",
		"MACSEC_PROFILE|p": "primary_cak", "PORT|Ethernet0": "secret_thing", "VLAN|Vlan10": "api_token"} {
		if db[key] == nil {
			db[key] = map[string]string{}
		}
		value := "planted-" + field
		db[key][field] = value
		secrets = append(secrets, value)
	}
	db["SOME_USER_TABLE|planted-user"] = map[string]string{"role": "admin"}
	secrets = append(secrets, "planted-user")
	two := importtest.Load("leaf")
	two["SNMP_COMMUNITY|planted-community-2"] = map[string]string{"TYPE": "RO"}
	readWrite := importtest.Load("leaf")
	readWrite["SNMP_COMMUNITY|example-community-1"]["TYPE"] = "RW"
	odd := importtest.Load("leaf")
	odd["SNMP_COMMUNITY|example community/with $odd characters"] = odd["SNMP_COMMUNITY|example-community-1"]
	delete(odd, "SNMP_COMMUNITY|example-community-1")
	secrets = append(secrets, "planted-community-2", "$odd")
	for name, snapshot := range map[string]vlanChangeDB{"leaf": db, "mlag": mlag, "two": two, "read-write": readWrite, "odd": odd} {
		raw, err := json.Marshal(ImportSnapshot(snapshot, ImportHost{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range secrets {
			if strings.Contains(string(raw), s) {
				t.Errorf("%s: the report holds %q", name, s)
			}
		}
	}
	// The rows are counted.
	for _, g := range ImportSnapshot(mlag, ImportHost{}).Gaps {
		if g.Table == "SNMP_USER" && (g.Withheld != 1 || len(g.Keys) > 0) {
			t.Fatalf("%+v", g)
		}
	}
	// A reason that names a secret is withheld, one that does not is kept.
	if importNames("it would write NTP|global (authentication)", importSecrets(vlanChangeDB{"NTP|global": {"authentication": "disabled"}})) {
		t.Fatal("a reason without a secret is withheld")
	}
	if !importNames("the row X|public contradicts", importSecrets(vlanChangeDB{"SNMP_COMMUNITY|public": {"TYPE": "RO"}})) {
		t.Fatal("a reason with a community is not withheld")
	}
}

// The report does not depend on the order of a map.
func TestImportIsDeterministic(t *testing.T) {
	for _, f := range importtest.Fixtures {
		want := ImportSnapshot(importtest.Load(f), ImportHost{})
		for range 10 {
			if got := ImportSnapshot(importtest.Load(f), ImportHost{}); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: two imports differ", f)
			}
		}
	}
}

// An import does not change the snapshot it reads.
func TestImportLeavesTheSnapshot(t *testing.T) {
	for _, f := range importtest.Fixtures {
		db := importtest.Load(f)
		ImportSnapshot(db, ImportHost{})
		if !reflect.DeepEqual(db, importtest.Load(f)) {
			t.Fatalf("%s: the snapshot changed", f)
		}
	}
}

// What the switch has and an object would add or change is a gap with a
// reason that names it, and the rest of the switch is still imported.
func TestImportRefusesWhatItCannotExpress(t *testing.T) {
	leaf := func(change func(db vlanChangeDB)) *switchcommand.ImportReport {
		db := vlanChangeDB(importtest.Load("leaf"))
		change(db)
		return ImportSnapshot(db, ImportHost{})
	}
	for _, tc := range []struct {
		name       string
		change     func(db vlanChangeDB)
		key, field string
		reason     string
		// absent is a text that no object of the kind holds.
		kind, absent string
	}{
		{"a LAG without defaults", func(vlanChangeDB) {}, "PORTCHANNEL|PortChannel2", "mtu", "has no min_links, fast_rate", "PortChannel", "PortChannel2"},
		{"a member of a LAG that is not imported", func(vlanChangeDB) {}, "VLAN_MEMBER|Vlan10|PortChannel2", "tagging_mode", "not in a SwitchPortChannel", "VLAN", "PortChannel2"},
		{"a route without a VRF in its key", func(vlanChangeDB) {}, "STATIC_ROUTE|10.50.0.0/16", "nexthop", "the key has no VRF", "StaticRoute", "10.50.0.0"},
		{"a blackhole route", func(vlanChangeDB) {}, "STATIC_ROUTE|default|10.60.0.0/16", "blackhole", "", "StaticRoute", "10.60.0.0"},
		{"a peer without an address family", func(vlanChangeDB) {}, "BGP_NEIGHBOR|VrfBlue|203.0.113.9", "asn", "no unicast address family", "BGPPeer", "203.0.113.9"},
		{"a speed that no SwitchInterface has", func(vlanChangeDB) {}, "PORT|Ethernet16", "speed", "speed", "Port", "40000"},
		{"the admin state", func(vlanChangeDB) {}, "PORT|Ethernet28", "admin_status", "manage-admin-state", "Port", "adminState"},
		{"a peer without the operator's prefix lists", func(db vlanChangeDB) {
			for key := range db {
				if strings.HasPrefix(key, "PREFIX") {
					delete(db, key)
				}
			}
		}, "BGP_NEIGHBOR|default|198.51.100.0", "asn", "SwitchBGP", "BGPPeer", "198.51.100.0"},
		{"an NTP setting of another value", func(db vlanChangeDB) { db["NTP|global"]["src_intf"] = "Loopback0" }, "NTP|global", "src_intf", "SwitchSystem (ntp)", "System", "ntp"},
		{"an SNMP location without a value", func(db vlanChangeDB) { db["SNMP|LOCATION"]["Extra"] = "x" }, "SNMP|LOCATION", "Location", "SwitchSystem (snmp)", "System", "location"},
		{"a management route", func(db vlanChangeDB) {
			db["MGMT_INTERFACE|eth0|192.0.2.200/24"]["forced_mgmt_routes@"] = "192.0.2.0/24"
		}, "MGMT_INTERFACE|eth0|192.0.2.200/24", "forced_mgmt_routes", "SwitchManagement", "Management", ""},
	} {
		r := leaf(tc.change)
		gaps := importGap(r, tc.key, tc.field)
		if len(gaps) != 1 || !strings.Contains(gaps[0], tc.reason) {
			t.Errorf("%s: gaps %q", tc.name, gaps)
		}
		for _, spec := range importObjects(r, tc.kind) {
			if strings.Contains(spec, tc.absent) {
				t.Errorf("%s: reported %s", tc.name, spec)
			}
		}
		if len(importObjects(r, "VRF")) != 2 {
			t.Errorf("%s: the VRFs are not imported", tc.name)
		}
	}
}

// The chrony clock step is a file, not CONFIG_DB: it is imported with NTP,
// and NTP is not imported while the file cannot be read, because the object
// would remove it.
func TestImportNTPMakeStep(t *testing.T) {
	r := ImportSnapshot(importtest.Load("leaf"), ImportHost{MakeStep: &host.NTPMakeStep{ThresholdSeconds: 1, Limit: 3}})
	if got := importObjects(r, "System"); len(got) != 1 || !strings.Contains(got[0], `"makeStep":{"thresholdSeconds":1,"limit":3}`) {
		t.Fatalf("%q", got)
	}
	r = ImportSnapshot(importtest.Load("leaf"), ImportHost{MakeStepErr: errors.New("not as the switchlet writes it")})
	if got := importObjects(r, "System"); len(got) != 1 || strings.Contains(got[0], "ntp") || !strings.Contains(got[0], "snmp") {
		t.Fatalf("%q", got)
	}
	if got := importGap(r, "NTP_SERVER|192.0.2.123", ""); len(got) != 1 || !strings.Contains(got[0], "chronyd") {
		t.Fatalf("%q", got)
	}
}

// Host settings that the switch would refuse are listed with its reason: in
// Manage they would roll back the generation with every other object.
func TestImportListsHostSettingsTheSwitchRefuses(t *testing.T) {
	accepts := func(refuse func(host.Request) bool) ImportHost {
		return ImportHost{Accepts: func(q host.Request) error {
			if refuse(q) {
				return errors.New("the switch would refuse it")
			}
			return nil
		}}
	}
	r := ImportSnapshot(importtest.Load("leaf"), accepts(func(q host.Request) bool { return q.System != nil && q.System.SNMP != nil }))
	if got := importObjects(r, "System"); len(got) != 1 || !strings.Contains(got[0], "ntp") || strings.Contains(got[0], "snmp") {
		t.Errorf("without SNMP: %q", got)
	}
	if got := importGap(r, "SNMP|LOCATION", "Location"); len(got) != 1 || !strings.Contains(got[0], "the switch would refuse it") {
		t.Errorf("SNMP: %q", got)
	}
	if len(importObjects(r, "Management")) != 1 {
		t.Error("the management interface is not imported")
	}
	r = ImportSnapshot(importtest.Load("leaf"), accepts(func(host.Request) bool { return true }))
	if got := append(importObjects(r, "System"), importObjects(r, "Management")...); len(got) != 0 {
		t.Errorf("refused, but imported: %q", got)
	}
	if got := importGap(r, "NTP_SERVER|192.0.2.123", ""); len(got) != 1 || !strings.Contains(got[0], "the switch would refuse it") {
		t.Errorf("NTP: %q", got)
	}
	if len(importObjects(r, "VLAN")) == 0 {
		t.Error("the network configuration is not imported")
	}
}

// An empty switch and one with only unknown tables give no object.
func TestImportWithoutConfiguration(t *testing.T) {
	if r := ImportSnapshot(nil, ImportHost{}); len(r.Objects)+len(r.Gaps) != 0 {
		t.Fatalf("%+v", r)
	}
	r := ImportSnapshot(vlanChangeDB{"X|a": {"f": "v"}, "X|b": {"f": "v"}}, ImportHost{})
	if len(r.Objects) != 0 || len(r.Gaps) != 1 || !slices.Equal(r.Gaps[0].Keys, []string{"a", "b"}) || r.Gaps[0].Reason != importNoTable {
		t.Fatalf("%+v", r)
	}
}

func TestImportCompare(t *testing.T) {
	want := []string{"Ethernet4", "Ethernet16", "Ethernet16|a", "Ethernet100", "PortChannel2", "PortChannel10"}
	got := slices.SortedFunc(maps.Keys(map[string]bool{"PortChannel10": true, "Ethernet100": true, "Ethernet16|a": true, "Ethernet4": true, "PortChannel2": true, "Ethernet16": true}), importCompare)
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}
