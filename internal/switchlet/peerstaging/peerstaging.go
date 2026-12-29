// SPDX-License-Identifier: Apache-2.0

// Package peerstaging orders the writes of one SwitchConfig generation so
// that BGP and EVPN peers without a session are enabled last.
//
// The switchlet enables a peer only when FRR already runs its complete policy
// with the peer shut down (see internal/switchlet/sonic, planNetworkBGPPeer and
// planNetworkEVPNPolicyPeer), and initializes EVPN only while every peer is
// shut down. A generation that creates such peers as Up is therefore applied
// in steps, all inside one transaction:
//
//  1. every entry, with those peers Down,
//  2. a check that all of it is in effect,
//  3. the EVPN address families Up,
//  4. the BGP peers Up.
//
// A peer that is enabled on the switch is never staged: its entry is sent as
// it is, and the switchlet refuses what it cannot change on a running session.
package peerstaging

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	kindBGP      = "BGP"
	kindBGPPeer  = "BGPPeer"
	kindEVPN     = "EVPN"
	kindEVPNPeer = "EVPNPeer"

	adminUp    = "Up"
	adminDown  = "Down"
	statusUp   = "up"
	defaultVRF = "default"
)

// Step is one write: the entry with the given index, with Spec.
type Step struct {
	Index int
	Spec  json.RawMessage
}

// Plan is how a generation is written.
type Plan struct {
	// First has every entry, in order. A BGP instance that does not exist
	// yet is written twice, because SONiC drops the networks it is given
	// before the instance exists; the switchlet leaves them out of the first
	// write.
	First []Step
	// Staged has the entries that First writes with another spec.
	Staged map[int]json.RawMessage
	// InEffect are the entries that must be in effect at runtime before any
	// peer is enabled.
	InEffect []int
	// Enable are the runs that enable the peers. The entries of a run do
	// not depend on each other, only on the runs before.
	Enable [][]Step
}

// RefusedError says why a generation cannot be applied without shutting down
// a running session. Nothing was written.
type RefusedError struct {
	Index   int
	Message string
}

func (e *RefusedError) Error() string { return e.Message }

// Relevant reports whether a generation has entries that New may stage.
func Relevant(entries []*swtypes.NetworkRequest) bool {
	for _, r := range entries {
		if r != nil && (r.Kind == kindBGP || r.Kind == kindBGPPeer || r.Kind == kindEVPNPeer) {
			return true
		}
	}
	return false
}

type peer struct {
	VRF        string `json:"vrf"`
	Address    string `json:"address"`
	AdminState string `json:"adminState"`
}

// decodePeer returns the peer of r and its key in swtypes.BGPState.
func decodePeer(r *swtypes.NetworkRequest) (peer, string, error) {
	var p peer
	if err := json.Unmarshal(r.Spec, &p); err != nil {
		return p, "", err
	}
	a, err := netip.ParseAddr(p.Address)
	if err != nil {
		return p, "", err
	}
	if p.VRF == "" {
		p.VRF = defaultVRF
	}
	return p, p.VRF + "|" + a.String(), nil
}

// New returns the plan for a generation on a switch in state, or nil when
// the entries can be written as they are. An entry it cannot read is left
// as it is: the switchlet refuses it.
func New(entries []*swtypes.NetworkRequest, state *swtypes.BGPState) (*Plan, error) {
	p := &Plan{Staged: map[int]json.RawMessage{}}
	parentUp := map[string]bool{}
	for _, r := range entries {
		if r != nil && r.Kind == kindBGPPeer {
			if d, key, err := decodePeer(r); err == nil {
				parentUp[key] = d.AdminState == adminUp
			}
		}
	}
	var evpn, bgp []Step
	var global []int
	again := false
	for i, r := range entries {
		if r == nil {
			p.First = append(p.First, Step{Index: i})
			continue
		}
		step := Step{Index: i, Spec: r.Spec}
		switch r.Kind {
		case kindBGP:
			var s struct {
				VRF      string   `json:"vrf"`
				Prefixes []string `json:"prefixes"`
			}
			if json.Unmarshal(r.Spec, &s) != nil {
				break
			}
			if s.VRF == "" {
				s.VRF = defaultVRF
			}
			if len(s.Prefixes) > 0 && !state.Instances[s.VRF] {
				p.First, again = append(p.First, step), true
			}
		case kindEVPN:
			global = append(global, i)
		case kindBGPPeer, kindEVPNPeer:
			d, key, err := decodePeer(r)
			if err != nil || d.AdminState != adminUp {
				break
			}
			run, status := &bgp, state.Peers[key]
			if r.Kind == kindEVPNPeer {
				run, status = &evpn, state.EVPNPeers[key]
				if up, listed := parentUp[key]; status != statusUp && state.Peers[key] == statusUp && (up || !listed) {
					return nil, &RefusedError{Index: i, Message: fmt.Sprintf("the BGP session to %s is enabled, and EVPN can be added to it only while it is shut down. The switch does not shut down a running session by itself: set the BGP peer to Down, and once that generation is applied set it to Up together with the EVPN peer", d.Address)}
				}
			}
			if status == statusUp {
				break
			}
			if step.Spec, err = withAdminState(r.Spec, adminDown); err != nil {
				return nil, err
			}
			p.Staged[i] = step.Spec
			p.InEffect = append(p.InEffect, i)
			*run = append(*run, Step{Index: i, Spec: r.Spec})
		}
		p.First = append(p.First, step)
	}
	for _, run := range [][]Step{evpn, bgp} {
		if len(run) > 0 {
			p.Enable = append(p.Enable, run)
		}
	}
	if len(evpn) > 0 {
		// The L2VNIs of the peers, in FRR and in hardware.
		p.InEffect = append(p.InEffect, global...)
	}
	if len(p.Enable) == 0 && !again {
		return nil, nil
	}
	return p, nil
}

// withAdminState returns spec with its adminState replaced. Every other
// field keeps its bytes.
func withAdminState(spec json.RawMessage, state string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	d := json.NewDecoder(bytes.NewReader(spec))
	if err := d.Decode(&fields); err != nil {
		return nil, err
	}
	fields["adminState"], _ = json.Marshal(state)
	return json.Marshal(fields)
}
