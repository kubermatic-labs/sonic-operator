// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"os"
	"strings"
	"testing"
)

func TestDestinationsAreFixed(t *testing.T) {
	for _, slot := range []string{"", "../../etc/passwd", "/usr/local/sbin/sonic-operator-switchlet", "SupervisorBinary", "SwitchletKey", "PlatformJSON", "LegacySiteHook"} {
		if _, _, err := destination(slot); err == nil {
			t.Fatalf("accepted destination %q", slot)
		}
	}
}

func TestBundleValidation(t *testing.T) {
	b := recordedRelease()
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Bundle){
		"not requested by a switch": func(b *Bundle) { b.Provisioned = false },
		"no switchlet":              func(b *Bundle) { b.Unit = nil },
		"not a switchlet":           func(b *Bundle) { b.Unit.Switchlet = nil },
		"no owner":                  func(b *Bundle) { b.Owner = "" },
		"no generation":             func(b *Bundle) { b.Generation = 0 },
		"tampered":                  func(b *Bundle) { b.Files[0].Data = []byte("tampered") },
		"no content":                func(b *Bundle) { b.Files[0].Data = nil },
		"site file":                 func(b *Bundle) { b.Files[0].Slot = "PlatformJSON" },
		"certificate":               func(b *Bundle) { b.Files = append(b.Files, File{Slot: "SwitchletCertificate"}) },
		"duplicate slot":            func(b *Bundle) { b.Files = append(b.Files, b.Files[0]) },
	} {
		b := recordedRelease()
		change(&b)
		if b.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPublishedSupervisorUnitMatchesGeneratedBaseline(t *testing.T) {
	raw, err := os.ReadFile("../../config/switchlet/sonic-operator-artifact-supervisor.service")
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != SupervisorUnit {
		t.Fatal("published supervisor unit differs from immutable protocol generator")
	}
}

// The policy of a switchlet or of site files is refused as a whole.
func TestPolicyOfAnEarlierReleaseIsRefused(t *testing.T) {
	good, err := ProvisionedPolicy(strings.Repeat("a", 64), strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	var p Policy
	if err := Decode(good, &p); err != nil || p.SwitchletUpgrades.validate() != nil {
		t.Fatalf("policy of ZTP: %v", err)
	}
	for _, field := range []string{`"switchletBuilds":{}`, `"platform":{}`, `"consumerSHA256":{}`, `"runtime":{}`} {
		if Decode([]byte(`{"baseline":"site",`+field+`}`), &Policy{}) == nil {
			t.Errorf("accepted %s", field)
		}
	}
}
