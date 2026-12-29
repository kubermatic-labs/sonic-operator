// SPDX-License-Identifier: Apache-2.0

package peerstaging

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func entry(kind, spec string) *swtypes.NetworkRequest {
	return &swtypes.NetworkRequest{Kind: kind, OwnerID: "uid", Spec: json.RawMessage(spec)}
}

func order(steps []Step) string {
	out := make([]string, len(steps))
	for i, s := range steps {
		var f struct {
			AdminState string `json:"adminState"`
		}
		_ = json.Unmarshal(s.Spec, &f)
		out[i] = fmt.Sprintf("%d%s", s.Index, f.AdminState)
	}
	return strings.Join(out, " ")
}

func TestNew(t *testing.T) {
	bgp := entry("BGP", `{"prefixes":["192.0.2.1/32"]}`)
	peer := entry("BGPPeer", `{"address":"2001:0db8::2","maxPrefixes":4294967295,"adminState":"Up"}`)
	down := entry("BGPPeer", `{"address":"2001:db8::2","adminState":"Down"}`)
	evpn := entry("EVPN", `{"adminState":"Up"}`)
	evpnPeer := entry("EVPNPeer", `{"address":"2001:db8::2","adminState":"Up"}`)
	const key = "default|2001:db8::2"
	for _, tc := range []struct {
		name          string
		entries       []*swtypes.NetworkRequest
		instance      bool
		peer, evpn    string
		first, enable string
		inEffect      []int
		refused       bool
	}{
		{name: "new switch", entries: []*swtypes.NetworkRequest{bgp, peer, evpn, evpnPeer}, first: "0 0 1Down 2Up 3Down", enable: "3Up|1Up", inEffect: []int{1, 3, 2}},
		{name: "instance only", entries: []*swtypes.NetworkRequest{bgp, down}, first: "0 0 1Down"},
		{name: "disabled peers", entries: []*swtypes.NetworkRequest{bgp, peer, evpn, evpnPeer}, instance: true, peer: "down", evpn: "down", first: "0 1Down 2Up 3Down", enable: "3Up|1Up", inEffect: []int{1, 3, 2}},
		{name: "address family enabled before", entries: []*swtypes.NetworkRequest{bgp, peer, evpn, evpnPeer}, instance: true, peer: "down", evpn: "up", first: "0 1Down 2Up 3Up", enable: "1Up", inEffect: []int{1}},
		{name: "running", entries: []*swtypes.NetworkRequest{bgp, peer, evpn, evpnPeer}, instance: true, peer: "up", evpn: "up"},
		{name: "asked to stay down", entries: []*swtypes.NetworkRequest{bgp, down}, instance: true},
		{name: "EVPN on a running session", entries: []*swtypes.NetworkRequest{bgp, peer, evpn, evpnPeer}, instance: true, peer: "up", refused: true},
		{name: "EVPN on a session that this generation shuts down", entries: []*swtypes.NetworkRequest{bgp, down, evpn, evpnPeer}, instance: true, peer: "up", first: "0 1Down 2Up 3Down", enable: "3Up", inEffect: []int{3, 2}},
		{name: "unreadable", entries: []*swtypes.NetworkRequest{entry("BGPPeer", `{"address":"x","adminState":"Up"}`), entry("BGP", `[]`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &swtypes.BGPState{Instances: map[string]bool{"default": tc.instance}, Peers: map[string]string{}, EVPNPeers: map[string]string{}}
			if tc.peer != "" {
				state.Peers[key] = tc.peer
			}
			if tc.evpn != "" {
				state.EVPNPeers[key] = tc.evpn
			}
			p, err := New(tc.entries, state)
			if refused := (*RefusedError)(nil); errors.As(err, &refused) != tc.refused || (err != nil) != tc.refused {
				t.Fatal(err)
			}
			if (p != nil) != (tc.first != "") {
				t.Fatalf("plan %+v", p)
			}
			if p == nil {
				return
			}
			runs := make([]string, len(p.Enable))
			for i, run := range p.Enable {
				runs[i] = order(run)
			}
			if got := order(p.First); got != tc.first || strings.Join(runs, "|") != tc.enable || !slices.Equal(p.InEffect, tc.inEffect) {
				t.Fatalf("first %q, enable %q, in effect %v", got, runs, p.InEffect)
			}
			if spec, ok := p.Staged[1]; ok && len(tc.entries) > 2 && !strings.Contains(string(spec), `"maxPrefixes":4294967295`) {
				t.Fatalf("staging changed the policy: %s", spec)
			}
		})
	}
	if Relevant([]*swtypes.NetworkRequest{nil, entry("VRF", `{}`)}) || !Relevant([]*swtypes.NetworkRequest{evpnPeer}) {
		t.Fatal("relevant kinds")
	}
}
