// SPDX-License-Identifier: Apache-2.0

package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// Accepts refuses what Validate refuses because of the host profile, says
// so, and writes nothing.
func TestAcceptsAsksTheHostProfile(t *testing.T) {
	f := newSystemFixture(t)
	f.n.CAS = func(context.Context, Database, Database) error { t.Error("CONFIG_DB written"); return nil }
	f.n.WriteFile = func(name string, _ []byte, _ os.FileMode) error { t.Errorf("%s written", name); return nil }
	q := f.request(SNMP{Location: "public", Community: "example-community-1"})
	if err := f.n.Accepts(t.Context(), q); err != nil {
		t.Fatalf("a covered setting: %v", err)
	}

	covered := f.files[profileFile]
	var p NativeProfile
	if err := json.Unmarshal(covered, &p); err != nil {
		t.Fatal(err)
	}
	p.SNMPSHA256 = ""
	f.files[profileFile], _ = json.Marshal(p)
	refused := func(what, want string) {
		t.Helper()
		if f.n.Validate(t.Context(), q) == nil {
			t.Errorf("%s: Validate accepts it", what)
		}
		err := f.n.Accepts(t.Context(), q)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "example-community-1") {
			t.Errorf("%s: %v", what, err)
		}
	}
	refused("a profile without SNMP", "does not cover these settings")
	delete(f.files, profileFile)
	refused("no profile", "has no host profile")
	if f.restarts != 0 {
		t.Error("a daemon was restarted")
	}
}

// What would change is named without values, and the SNMP tables, whose keys
// and fields are credentials, without those too.
func TestUnchangedNamesNoCredential(t *testing.T) {
	db := Database{
		"NTP_SERVER":     {"192.0.2.1": {"NULL": "NULL"}},
		"SNMP":           {"LOCATION": {"Location": "planted-location"}, "CONTACT": {"planted-name": "planted-rest"}},
		"SNMP_COMMUNITY": {"planted-community": {"TYPE": "RO"}},
		"SNMP_USER":      {"planted-user": {"SNMP_USER_TYPE": "noAuthNoPriv", "SNMP_USER_PERMISSION": "RO"}},
	}
	err := SystemUnchanged(db, System{NTP: &NTP{Servers: []string{"192.0.2.2"}}, SNMP: &SNMP{Location: "other", Community: "planted-new"}})
	if err == nil || strings.Contains(err.Error(), "planted") {
		t.Fatalf("%v", err)
	}
	for _, want := range []string{"NTP_SERVER|192.0.2.1 (NULL)", "NTP_SERVER|192.0.2.2 (NULL)", ", SNMP,", "SNMP_COMMUNITY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q is not in %v", want, err)
		}
	}
}

// What the import may report of the host settings is accepted as a first claim,
// and changes nothing. What somebody adds after the import, or another community
// than the switch has, is refused and stays.
func TestImportedSystemIsAFirstClaim(t *testing.T) {
	ro := map[string]string{"TYPE": "RO"}
	imported := SNMP{Location: "public", Community: "example-community-1"}
	for name, tc := range map[string]struct {
		snmp    SNMP
		change  func(Database)
		refused bool
	}{
		"as imported":       {imported, func(Database) {}, false},
		"another community": {SNMP{Location: "public", Community: "example-typo"}, func(Database) {}, true},
		"changed after the import": {imported, func(db Database) {
			db["SNMP_COMMUNITY"]["example-late"] = ro
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSystemTransaction(t)
			s.f.db["SNMP_COMMUNITY"] = map[string]map[string]string{"example-community-1": ro}
			if err := SystemUnchanged(s.f.db, System{SNMP: &imported}); err != nil {
				t.Fatalf("the import would not report it: %v", err)
			}
			tc.change(s.f.db)
			s.f.settle(imported)
			before := cloneDB(s.f.db)
			r := s.applySystem(t, 1, s.f.request(tc.snmp))
			if refused := r.Outcome == txn.OutcomeRolledBack && strings.Contains(r.Reason, "ForeignConflict"); refused != tc.refused || (!refused && r.Outcome != txn.OutcomeApplied) {
				t.Errorf("%+v", r)
			}
			if !scopedEqual(before, s.f.db, HostTables...) {
				t.Errorf("the rows changed: %v", s.f.db)
			}
		})
	}
}

// An imported NTP request passes the first claim with the rows it was made from,
// and an imported SwitchManagement keeps every address and gateway.
func TestImportedNTPAndManagementAreFirstClaims(t *testing.T) {
	f := newChronyFixture(t)
	q := ntpRequest("1", nil)
	f.db["NTP_SERVER"] = map[string]map[string]string{}
	for _, server := range q.System.NTP.Servers {
		f.db["NTP_SERVER"][server] = map[string]string{"NULL": "NULL"}
	}
	f.db["NTP"] = map[string]map[string]string{"global": {"admin_state": "enabled", "dhcp": "enabled", "server_role": "disabled", "src_intf": "eth0", "vrf": "default", "authentication": "disabled"}}
	if err := SystemUnchanged(f.db, *q.System); err != nil {
		t.Fatalf("the import would not report it: %v", err)
	}
	before := cloneDB(f.db)
	if _, err := f.engine.EnsureWithin(txn.Within(t.Context()), q); err != nil {
		t.Fatal(err)
	}
	if !scopedEqual(before, f.db, HostTables...) {
		t.Fatalf("the rows changed: %v", f.db)
	}

	db := Database{"MGMT_INTERFACE": {"eth0|192.0.2.10/24": {"gwaddr": "192.0.2.1"}, "eth0|2001:db8::1/64": {"NULL": "NULL"}}}
	m := ImportManagement(db)
	if err := ManagementUnchanged(db, m); err != nil {
		t.Fatal(err)
	}
	ctx := withFirstClaim(t.Context(), managementTables)
	after, err := managementDatabase(db, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := refuseForeign(ctx, "Management", db, after); err != nil {
		t.Fatal(err)
	}
	db["MGMT_INTERFACE"]["eth0|192.0.2.11/24"] = map[string]string{"NULL": "NULL"}
	if after, err = managementDatabase(db, m); err != nil {
		t.Fatal(err)
	}
	if err := refuseForeign(ctx, "Management", db, after); !errors.Is(err, ErrForeign) {
		t.Fatalf("an address added after the import: %v", err)
	}
}
