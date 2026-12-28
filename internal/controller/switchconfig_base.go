// SPDX-License-Identifier: Apache-2.0

package controller

import (
	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// compileKindBase is the source kind of a Switch whose base configuration the
// compiler reads. It has no outcome: nothing of it is written to the switch.
const compileKindBase = "BaseConfiguration"

// baseConfigurationSource returns the Switch itself as a compile source, when
// its base configuration names the FRR mode of a switch delivered by its
// switchlet. Only a switchlet compares the mode, so a push-managed switch gets
// no new generation when the base configuration is set to prepare its
// reinstallation. The compiler and the staged rollout both add it, so that the
// compile inputs digest of both covers it.
func baseConfigurationSource(sw *api.Switch) []compileSource {
	if sw.Spec.BaseConfiguration == nil || sw.Spec.BaseConfiguration.FRRMode == "" || !switchutil.DeliveredBySwitchlet(sw) {
		return nil
	}
	return []compileSource{{Kind: compileKindBase, Obj: sw}}
}

// baseFRRMode returns the FRR mode ZTP set at first boot
// (spec.baseConfiguration.frrMode of the Switch), for a SwitchConfig without a
// mode of its own, or "".
//
// A managed SwitchFRRMigration decides alone, approved or not: it is about to
// change the mode the switch booted with. The mode is named only with BGP: only
// BGP and EVPN need it, and a switch without them must not lose every other
// change to a mode that does not matter to it.
func (c *compiler) baseFRRMode() string {
	for _, s := range c.sources["FRRMigration"] {
		if s.Obj.(*api.SwitchFRRMigration).Spec.ManagementPolicy == api.NetworkManagementPolicyManage {
			return ""
		}
	}
	if len(c.bgp) == 0 && len(c.bgpPeers) == 0 {
		return ""
	}
	for _, s := range c.sources[compileKindBase] {
		return string(s.Obj.(*api.Switch).Spec.BaseConfiguration.FRRMode)
	}
	return ""
}
