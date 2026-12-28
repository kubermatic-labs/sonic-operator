// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The supervisor does not guess: it neither continues nor replaces a journal
// that it does not fully understand, and that includes the ones earlier
// supervisors wrote for a push agent or for site files.
func TestUnknownJournalsStayBlocked(t *testing.T) {
	f := newFakeSwitch(t)
	f.stage()
	p := filepath.Join(f.root, "host/artifacts/journal.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	replace := func(old, with string) []byte {
		t.Helper()
		if !bytes.Contains(raw, []byte(old)) {
			t.Fatalf("no %s in %s", old, raw)
		}
		return bytes.Replace(raw, []byte(old), []byte(with), 1)
	}
	policy := f.e.Policy
	for name, bad := range map[string][]byte{
		"phase":               replace(`"phase":"Staged"`, `"phase":"unknown"`),
		"version":             replace(`"version":1`, `"version":99`),
		"duplicate key":       append([]byte(`{"phase":"Confirmed",`), raw[1:]...),
		"push agent":          replace(`"switchlet":true,`, ``),
		"not requested":       replace(`"provisioned":true,`, ``),
		"site file":           replace(`"slot":"SwitchletUnit"`, `"slot":"PlatformJSON"`),
		"certificate":         replace(`"slot":"SwitchletBinary"`, `"slot":"SwitchletCertificate"`),
		"platform package":    replace(`"packagesPrepared":false`, `"packagesPrepared":true,"launcherManifest":"`+strings.Repeat("a", 64)+`"`),
		"platform activation": replace(`"packagesPrepared":false`, `"packagesPrepared":false,"activation":"PlatformNextBoot"`),
	} {
		if err := os.WriteFile(p, bad, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.e.load(); err == nil || SafeReason(err) != err.Error() {
			t.Errorf("%s: %v", name, err)
		}
		if err := f.e.Tick(time.Now()); err == nil {
			t.Errorf("%s: continued", name)
		}
		f.e.Close()
		if e, err := Open(f.root, "/host/artifacts", policy, func() error { return nil }, func() error { return nil }); err == nil {
			e.Close()
			t.Errorf("%s: opened", name)
		}
		if left, _ := os.ReadFile(p); !bytes.Equal(left, bad) {
			t.Errorf("%s: the journal was changed", name)
		}
		if err := os.WriteFile(p, raw, 0600); err != nil {
			t.Fatal(err)
		}
		f.reopen()
	}
}
