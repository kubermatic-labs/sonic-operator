// SPDX-License-Identifier: Apache-2.0

package main

const (
	writeCeilingReplaces = "remove it; what the switchlet may write is set where it is installed (--switchlet-write-ceiling of the manager, --write-ceiling of the switchlet)"
	switchletAlways      = "remove it; the switchlet always works this way"
)

// removedFlags are the manager flags that went away with push delivery, and
// what to do instead.
var removedFlags = map[string]string{
	"allow-network-config":            writeCeilingReplaces,
	"allow-traffic-policy":            writeCeilingReplaces,
	"allow-redundancy":                writeCeilingReplaces,
	"allow-host-config":               writeCeilingReplaces,
	"allow-authoritative-vlans":       "remove it; use reconcilePolicy Owned on the SwitchVLAN",
	"allow-artifacts":                 "remove it; a SwitchArtifact declares only switchlet versions, see --allow-switchlet-upgrades; site files change with a new installation of the switch",
	"allow-breakout":                  "remove it; a breakout layout changes only with a new installation of the switch",
	"allow-frr-migration":             "remove it; the FRR mode is part of the base configuration a switch is installed with",
	"deliver-switchconfig":            "remove it; every switch fetches its SwitchConfig, set --enable-switchconfig-compiler",
	"switchconfig-recovery-on-switch": switchletAlways,
	"switchconfig-ownership":          switchletAlways,
	"enable-switchlet-delivery":       switchletAlways,
}
