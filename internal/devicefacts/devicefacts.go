// SPDX-License-Identifier: Apache-2.0

// Package devicefacts bounds and checks the device facts a switchlet reports
// in status.device and status.interfaces of its SwitchConfig. The switchlet
// uses it to write only what the CRD accepts; the manager uses it again on
// what it reads, because the report is input from a switch, and part of it
// (the LLDP neighbors) is input from whatever is connected to the switch.
package devicefacts

import (
	"net"
	"reflect"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Longest values, in bytes. The CRD has the same limits, except for the
// neighbor, whose type SwitchInterface shares.
const (
	maxDeviceText   = 128
	maxAlias        = 64
	maxNeighborID   = 64
	maxNeighborText = 128
	maxPortName     = 15
)

var portName = regexp.MustCompile(`^Ethernet(0|[1-9][0-9]*)$`)

// PortName reports whether name is a canonical front-panel port name.
func PortName(name string) bool {
	return len(name) <= maxPortName && portName.MatchString(name)
}

// MAC returns s as a canonical 48-bit MAC address, or "".
func MAC(s string) string {
	mac, err := net.ParseMAC(strings.TrimSpace(s))
	if err != nil || len(mac) != 6 {
		return ""
	}
	return mac.String()
}

// text drops what cannot be printed from s and cuts it to limit bytes.
func text(s string, limit int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s))
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return strings.TrimSpace(s[:limit])
}

// Device returns d with bounded values.
func Device(d api.SwitchConfigDeviceStatus) api.SwitchConfigDeviceStatus {
	return api.SwitchConfigDeviceStatus{MACAddress: MAC(d.MACAddress), SKU: text(d.SKU, maxDeviceText), FirmwareVersion: text(d.FirmwareVersion, maxDeviceText)}
}

// Interface returns i with bounded values and known states; anything else
// than Up and Down is Unknown. ok is false when its name is no port name.
func Interface(i api.SwitchConfigInterfaceStatus) (out api.SwitchConfigInterfaceStatus, ok bool) {
	if !PortName(i.Name) {
		return out, false
	}
	out = api.SwitchConfigInterfaceStatus{Name: i.Name, AdminState: api.AdminStateUnknown, OperationalState: api.OperationStateUnknown,
		AliasName: text(i.AliasName, maxAlias), MACAddress: MAC(i.MACAddress), PhysicalPort: i.PhysicalPort}
	if i.AdminState == api.AdminStateUp || i.AdminState == api.AdminStateDown {
		out.AdminState = i.AdminState
	}
	if i.OperationalState == api.OperationStateUp || i.OperationalState == api.OperationStateDown {
		out.OperationalState = i.OperationalState
	}
	if n := i.Neighbor; n != nil {
		// The chassis ID of a neighbor need not be a MAC address.
		nb := api.Neighbor{MacAddress: text(n.MacAddress, maxNeighborID), SystemName: text(n.SystemName, maxNeighborText), InterfaceHandle: text(n.InterfaceHandle, maxNeighborText)}
		if nb != (api.Neighbor{}) {
			out.Neighbor = &nb
		}
	}
	return out, true
}

// Changed reports whether the facts of two versions of a SwitchConfig differ.
func Changed(before, after *api.SwitchConfig) bool {
	return !reflect.DeepEqual(before.Status.Device, after.Status.Device) || !reflect.DeepEqual(before.Status.Interfaces, after.Status.Interfaces)
}

// OnlyChange reports whether the facts are all that differs between two
// versions of a SwitchConfig. Whoever acts on the configuration, the
// generations or the conditions has nothing to do then.
func OnlyChange(before, after *api.SwitchConfig) bool {
	if before.UID != after.UID || before.Generation != after.Generation || !Changed(before, after) {
		return false
	}
	return reflect.DeepEqual(withoutFacts(before), withoutFacts(after))
}

// withoutFacts returns sc without its facts, its version bookkeeping and its
// spec, which the generation stands for.
func withoutFacts(sc *api.SwitchConfig) *api.SwitchConfig {
	out := *sc
	out.Spec = api.SwitchConfigSpec{}
	out.ResourceVersion, out.ManagedFields = "", nil
	out.Status.Device, out.Status.Interfaces = nil, nil
	return &out
}
