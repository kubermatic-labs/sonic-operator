// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// BFD goes into the SwitchConfig unless the switchlet reports that it does
// not apply it. Then the peer stays, without BFD, and its object says so.
func TestSwitchConfigCompileBGPPeerBFD(t *testing.T) {
	for name, tc := range map[string]struct {
		current  *api.SwitchConfig
		included bool
	}{
		"no SwitchConfig":  {nil, true},
		"not reported yet": {&api.SwitchConfig{}, true},
		"capable":          {capableConfig(api.SwitchConfigCapabilityBGPPeerBFD), true},
		"older switchlet":  {capableConfig(api.SwitchConfigCapabilityPause), false},
	} {
		t.Run(name, func(t *testing.T) {
			compile := func(bfd *api.BGPPeerBFD) (compileResult, []compileSource) {
				f := &compileFixture{switchName: "leaf1"}
				manage := f.common(api.NetworkManagementPolicyManage)
				f.add("BGP", &api.SwitchBGP{ObjectMeta: om("bgp"), Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage, VRF: "default", LocalASN: 65001, RouterID: "192.0.2.1"}})
				f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om("peer"), Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage, Address: "2001:DB8:0::1", RemoteASN: 65000,
					AddressFamilies: []string{"ipv6Unicast"}, AdminState: api.AdminStateUp, BFD: bfd}})
				markPeerBFD(f.sources, tc.current)
				return compileSwitchConfig(1, f.sources, nil), f.sources
			}
			r, sources := compile(&api.BGPPeerBFD{Enabled: true})
			o := r.Outcomes["BGPPeer/peer"]
			if !o.Compiled || len(r.Spec.BGPPeers) != 1 {
				t.Fatalf("the peer is not in the SwitchConfig: %+v", o)
			}
			if got := r.Spec.BGPPeers[0].BFD; (got != nil && got.Enabled) != tc.included {
				t.Fatalf("bfd %+v", got)
			}
			objects := &switchletObjects{sw: &api.Switch{}}
			ready := objects.ready(sources[1], o, &metav1.Condition{Status: metav1.ConditionTrue})
			if refused := ready.Reason == compiledReasonBFDNotSupported; refused == tc.included || (refused && (ready.Status != metav1.ConditionFalse || !strings.Contains(ready.Message, "Upgrade the switchlet"))) {
				t.Fatalf("Ready: %+v", ready)
			}
			if (o.Reason == compiledReasonCompiled) != tc.included {
				t.Fatalf("Compiled: %+v", o)
			}

			// The rollout sees that an upgraded switchlet changes the result.
			marked := compileInputs(1, sources)
			for i := range sources {
				sources[i].NoPeerBFD = false
			}
			if (marked == compileInputs(1, sources)) != tc.included {
				t.Fatal("the inputs digest does not follow the switchlet")
			}

			// A peer without BFD does not depend on the switchlet.
			if r, _ := compile(nil); r.Outcomes["BGPPeer/peer"].Reason != compiledReasonCompiled || r.Spec.BGPPeers[0].BFD != nil {
				t.Fatalf("%+v", r.Outcomes)
			}
		})
	}
}
