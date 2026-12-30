// SPDX-License-Identifier: Apache-2.0

package host

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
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
