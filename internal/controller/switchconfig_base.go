// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// compileKindBase is the source kind of a Switch whose base configuration the
// compiler reads. It has no outcome: nothing of it is written to the switch.
const compileKindBase = "BaseConfiguration"

// baseConfigurationSource returns the Switch itself as a compile source, when
// the compiler reads its base configuration: the FRR mode, and the port
// breakouts if the switchlet that reports into current applies them. The
// compiler and the staged rollout both add it, so that the compile inputs
// digest of both covers it. current may be nil.
func baseConfigurationSource(sw *api.Switch, current *api.SwitchConfig) []compileSource {
	base := sw.Spec.BaseConfiguration
	if base == nil {
		return nil
	}
	breakouts := len(base.Breakouts) > 0 && switchletCapable(current, api.SwitchConfigCapabilityBreakout)
	if base.FRRMode == "" && !breakouts {
		return nil
	}
	return []compileSource{{Kind: compileKindBase, Obj: sw, Breakouts: breakouts}}
}

// baseEvidence is what of the base configuration the compiler reads, for the
// digest of the compile inputs. Without breakouts it is the FRR mode alone, so
// that the digest of such a switch stays the one of earlier releases.
func baseEvidence(sw *api.Switch, breakouts bool) string {
	out := string(sw.Spec.BaseConfiguration.FRRMode)
	if breakouts {
		for _, b := range baseBreakouts(sw) {
			out += "\n" + b.Port + "=" + b.Mode
		}
	}
	return out
}

// baseBreakouts returns the breakouts of the base configuration for
// spec.breakouts. The ports they create stay down until a SwitchInterface
// says otherwise, as at the first boot.
func baseBreakouts(sw *api.Switch) []api.SwitchConfigBreakout {
	base := sw.Spec.BaseConfiguration.Breakouts
	out := make([]api.SwitchConfigBreakout, 0, len(base))
	for _, b := range base {
		out = append(out, api.SwitchConfigBreakout{Port: b.Port, Mode: b.Mode, ChildAdminState: api.AdminStateDown})
	}
	slices.SortFunc(out, func(a, b api.SwitchConfigBreakout) int { return strings.Compare(a.Port, b.Port) })
	return out
}

func (c *compiler) breakouts() []api.SwitchConfigBreakout {
	for _, s := range c.sources[compileKindBase] {
		if s.Breakouts {
			return baseBreakouts(s.Obj.(*api.Switch))
		}
	}
	return nil
}

// baseFRRMode returns the FRR mode ZTP set at first boot
// (spec.baseConfiguration.frrMode of the Switch), for a SwitchConfig without a
// mode of its own, or "".
//
// The mode is named only with BGP: only BGP and EVPN need it, and a switch without them must not lose every other
// change to a mode that does not matter to it.
func (c *compiler) baseFRRMode() string {
	if len(c.bgp) == 0 && len(c.bgpPeers) == 0 {
		return ""
	}
	for _, s := range c.sources[compileKindBase] {
		return string(s.Obj.(*api.Switch).Spec.BaseConfiguration.FRRMode)
	}
	return ""
}
