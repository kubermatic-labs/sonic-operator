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
