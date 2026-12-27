// SPDX-License-Identifier: Apache-2.0

package devicefacts

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestInterfaceBoundsAndChecksWhatASwitchReports(t *testing.T) {
	for _, name := range []string{"", "Ethernet", "Ethernet01", "Ethernet-1", "Ethernet1.100", "eth0", "../x", "Ethernet1\n", "Ethernet12345678"} {
		if _, ok := Interface(api.SwitchConfigInterfaceStatus{Name: name}); ok {
			t.Errorf("%q accepted as a port name", name)
		}
	}
	long := strings.Repeat("ü", 500)
	got, ok := Interface(api.SwitchConfigInterfaceStatus{Name: "Ethernet4", AdminState: "Up", OperationalState: "Sideways", AliasName: "Eth2\x1b[31m", MACAddress: "nonsense",
		Neighbor: &api.Neighbor{MacAddress: "AA:BB:CC:00:00:01", SystemName: long, InterfaceHandle: "a\nb\xff"}})
	if !ok || got.AdminState != api.AdminStateUp || got.OperationalState != api.OperationStateUnknown || got.AliasName != "Eth2[31m" || got.MACAddress != "" {
		t.Fatalf("%+v", got)
	}
	if n := got.Neighbor; n == nil || len(n.SystemName) != maxNeighborText || !strings.HasPrefix(long, n.SystemName) || n.InterfaceHandle != "ab" {
		t.Fatalf("%+v", got.Neighbor)
	}
	if d := Device(api.SwitchConfigDeviceStatus{MACAddress: "AA-BB-CC-00-00-01", SKU: long, FirmwareVersion: " 202411 "}); d.MACAddress != "aa:bb:cc:00:00:01" || len(d.SKU) > maxDeviceText || d.FirmwareVersion != "202411" {
		t.Fatalf("%+v", d)
	}
}

func TestOnlyChange(t *testing.T) {
	base := func() *api.SwitchConfig {
		return &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "u", Generation: 2, ResourceVersion: "1"}, Status: api.SwitchConfigStatus{AppliedGeneration: 1}}
	}
	for name, tc := range map[string]struct {
		change func(*api.SwitchConfig)
		want   bool
	}{
		"resync": {func(*api.SwitchConfig) {}, false},
		"facts": {func(sc *api.SwitchConfig) {
			sc.Status.Interfaces = []api.SwitchConfigInterfaceStatus{{Name: "Ethernet0"}}
		}, true},
		"device": {func(sc *api.SwitchConfig) { sc.Status.Device = &api.SwitchConfigDeviceStatus{SKU: "x"} }, true},
		"and applied": {func(sc *api.SwitchConfig) {
			sc.Status.Device = &api.SwitchConfigDeviceStatus{}
			sc.Status.AppliedGeneration = 2
		}, false},
		"and a new gen": {func(sc *api.SwitchConfig) { sc.Status.Device = &api.SwitchConfigDeviceStatus{}; sc.Generation = 3 }, false},
		"and confirmation": {func(sc *api.SwitchConfig) {
			sc.Status.Device = &api.SwitchConfigDeviceStatus{}
			sc.Annotations = map[string]string{"sonic.k8c.io/confirm-ownership": "2"}
		}, false},
	} {
		after := base()
		after.ResourceVersion = "2"
		tc.change(after)
		if got := OnlyChange(base(), after); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
