// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"os"
	"strings"
	"testing"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// firstBootBreakoutHost is breakoutHost while SONiC's ZTP runs the script:
// nothing is saved, and the running configuration is the one ZTP made, without
// breakout modes and subports.
func firstBootBreakoutHost(t *testing.T) *ztpHost {
	h := breakoutHost(t)
	h.remove(savedConfigDB)
	h.write("hardware.json", breakoutConfig, 0o644)
	live := strings.Replace(breakoutConfig, `"hostname":"sonic"`, `"hostname":"sonic","hwsku":"SKU","platform":"x86_64-test","mac":"aa:bb:cc:00:00:01","type":"not-provisioned"`, 1)
	live = strings.Replace(live, `"BREAKOUT_CFG":{"Ethernet0":{"brkout_mode":"1x100G"},"Ethernet4":{"brkout_mode":"1x100G"}}`, `"ZTP":{"mode":{"profile":"active"}}`, 1)
	h.write("live.json", strings.ReplaceAll(live, `"subport":"0",`, ""), 0o644)
	return h
}

// Ports are broken out at the first boot, and saved with the rest of the
// configuration at its end. A run that fails before or after the breakout
// saves nothing, and the next one completes it without a second breakout.
func TestFirstBootBreaksOutPorts(t *testing.T) {
	h := firstBootBreakoutHost(t)
	fails := func(want string, calls int) {
		t.Helper()
		if out, err := h.run(); err == nil || !strings.Contains(out, want) {
			t.Fatalf("got %v, want a failure with %q: %s", err, want, out)
		}
		h.noSavedConfiguration()
		if got := h.breakoutCalls(); got != calls {
			t.Fatalf("%d breakouts, want %d: %s", got, calls, h.calls())
		}
	}
	h.write("no-oid", "", 0o644)
	fails("orchagent has not created", 0)
	h.remove("no-oid")

	h.write("cli", "no netdev", 0o644)
	fails("do not work after", 1)
	for _, port := range []string{"Ethernet0", "Ethernet1", "Ethernet2", "Ethernet3"} {
		if err := os.MkdirAll(h.path("net/"+port), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// The switchlet's download fails after the breakout.
	h.sw.Spec.ConfigDelivery = networkingv1alpha1.ConfigDeliverySwitchlet
	delete(h.served, "/watchdog")
	fails("HTTP status 404", 1)
	h.served["/watchdog"] = h.watchdog

	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	h.wantSplit(savedConfigDB)
	if db := h.config(savedConfigDB); db["ZTP"] != nil || db["DEVICE_METADATA"]["localhost"]["hostname"] != "leaf-1" {
		t.Errorf("saved configuration %v", db)
	}
	saved := h.read(savedConfigDB)
	if out, err := h.run(); err != nil {
		t.Fatalf("second run: %v: %s", err, out)
	}
	if h.breakoutCalls() != 1 || h.read(savedConfigDB) != saved {
		t.Errorf("the run after the first boot changed something: %s", h.calls())
	}
}

// What the running configuration says about the ports still refuses.
func TestFirstBootBreakoutRefusesConfiguredPorts(t *testing.T) {
	h := firstBootBreakoutHost(t)
	h.write("live.json", strings.Replace(h.read("live.json"), `"ZTP":`, `"VLAN_MEMBER":{"Vlan10|Ethernet0":{"tagging_mode":"untagged"}},"ZTP":`, 1), 0o644)
	out, err := h.run()
	if err == nil || !strings.Contains(out, "running configuration already configures") || !strings.Contains(out, "VLAN_MEMBER|Vlan10|Ethernet0") {
		t.Fatalf("got %v: %s", err, out)
	}
	h.noSavedConfiguration()
	if h.breakoutCalls() != 0 {
		t.Error(h.calls())
	}
}
