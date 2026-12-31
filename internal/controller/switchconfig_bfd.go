// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// markPeerBFD sets NoPeerBFD on the peers of one switch that declare BFD, if
// the switchlet reports into current that it does not apply it. As long as
// no switchlet has reported, BFD stays in: a switch whose SwitchConfig was
// created again would otherwise be told to turn it off. The compiler and the
// staged rollout both call this, so that the compile inputs digest of both
// covers it. current may be nil.
func markPeerBFD(sources []compileSource, current *api.SwitchConfig) {
	if current == nil || current.Status.Driver == nil || switchletCapable(current, api.SwitchConfigCapabilityBGPPeerBFD) {
		return
	}
	for i := range sources {
		p, ok := sources[i].Obj.(*api.SwitchBGPPeer)
		sources[i].NoPeerBFD = ok && p.Spec.BFD != nil
	}
}

// withoutUnsupportedBFD leaves bfd out of the compiled peer if the switchlet
// reports that it does not apply it, and says so in the outcome. An older
// switchlet would ignore the field and still report the generation as
// applied. The peer itself stays in the SwitchConfig: leaving it out would
// remove it from the switch.
func (c *compiler) withoutUnsupportedBFD(s compileSource, o compileOutcome) compileOutcome {
	p, ok := s.Obj.(*api.SwitchBGPPeer)
	if !ok || !s.NoPeerBFD {
		return o
	}
	vrf := p.Spec.VRF
	if vrf == "" {
		vrf = "default"
	}
	if peer := c.bgpPeers[string(vrf)+"|"+canonicalIP(string(p.Spec.Address))]; peer != nil {
		peer.BFD = nil
	}
	o.Reason = compiledReasonBFDNotSupported
	o.Message = fmt.Sprintf("Included in the switch's SwitchConfig without spec.bfd, which is not in effect: the switchlet does not report the capability %s. "+
		"Upgrade the switchlet", api.SwitchConfigCapabilityBGPPeerBFD)
	return o
}
