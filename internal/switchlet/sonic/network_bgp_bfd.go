// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// BFD of a BGP peer is the field bfd of BGP_NEIGHBOR. frrcfgd turns it into
// "neighbor X bfd" or "no neighbor X bfd", when it changes and when the bgp
// container starts (sonic-buildimage 202511 and 202611,
// src/sonic-frr-mgmt-framework: frrcfgd/frrcfgd.py, cmn_key_map, and
// templates/bgpd/bgpd.conf.db.nbr_or_peer.j2). bfdd runs only with
// frr_mgmt_framework_config=true (dockers/docker-fpm-frr, supervisord.conf.j2),
// and bgpcfgd does not read the field.
//
// FRR (10.4.1 and 10.7.1) uses BFD only to end an established session, once
// BFD goes from up to down (bgpd/bgp_bfd.c, bfd_session_status_update). So
// turning it on never ends a session, whichever side comes first. Turning it
// off does if BFD is up: bfdd tells the neighbor that BFD is down (bfdd/ptm_adapter.c,
// _ptm_bfd_session_del), not that it was shut down, and the neighbor
// ends the BGP session.
const (
	bgpBFDField = "bfd"
	bgpBFDOn    = "true"
	bgpBFDOff   = "false"
)

type routingPeerBFD struct {
	Enabled *bool `json:"enabled"`
}

// field returns the value of BGP_NEIGHBOR bfd, or "" if the peer does not
// manage it.
func (b *routingPeerBFD) field() string {
	switch {
	case b == nil || b.Enabled == nil:
		return ""
	case *b.Enabled:
		return bgpBFDOn
	}
	return bgpBFDOff
}

// bgpBFDChange reports whether a write changes the BFD of a peer from on to
// off or back: the only peer setting besides admin_status that an owned
// field may change, and that a running session may get.
func bgpBFDChange(kind, key, field, old, value string) bool {
	return kind == "BGPPeer" && strings.HasPrefix(key, bgpNeighborTable) && field == bgpBFDField &&
		(old == bgpBFDOn || old == bgpBFDOff) && (value == bgpBFDOn || value == bgpBFDOff)
}

// withRecordedBFD returns r with BFD explicitly off if r is a peer that no
// longer declares BFD, but whose record has it: omitting the field again
// means off for the operator's own setting. BFD that the record does not have
// was configured by somebody else, and stays out of the plan.
func withRecordedBFD(r *swtypes.NetworkRequest, record *networkRecord) (*swtypes.NetworkRequest, error) {
	if r.Kind != "BGPPeer" || record == nil {
		return r, nil
	}
	recorded := false
	for key, fields := range record.Fields {
		if _, ok := fields[bgpBFDField]; ok && strings.HasPrefix(key, bgpNeighborTable) {
			recorded = true
		}
	}
	var spec map[string]json.RawMessage
	if !recorded || json.Unmarshal(r.Spec, &spec) != nil || spec == nil {
		return r, nil // the planner refuses a spec that is no object
	}
	if _, ok := spec["bfd"]; ok {
		return r, nil
	}
	spec["bfd"] = json.RawMessage(`{"enabled":false}`)
	out := *r
	var err error
	out.Spec, err = json.Marshal(spec)
	return &out, err
}

// bfdPreflight checks that the BFD of a peer can change from current to
// desired. up says that the peer is enabled and stays so.
func bfdPreflight(ctx context.Context, run routingRead, vrf, address, current, desired string, up bool) error {
	if desired == bgpBFDOn && current != bgpBFDOn {
		daemons, err := run(ctx, routingBGPDaemons)
		if err != nil {
			return err
		}
		if !supervisorRunning(daemons)["bfdd"] {
			return fmt.Errorf("BFD for %s needs bfdd, which does not run in the bgp container. SONiC starts it with the container in unified FRR mode: check 'docker exec bgp supervisorctl status', or remove bfd from the peer", address)
		}
	}
	if up && current == bgpBFDOn && desired == bgpBFDOff {
		state, err := peerBFDState(ctx, run, vrf, address)
		if err != nil {
			return fmt.Errorf("BFD for %s cannot be turned off while the peer is Up: whether its BFD session is up cannot be read: %w", address, err)
		}
		if state != "down" && state != "shutdown" && state != bfdNoSession {
			return fmt.Errorf("BFD for %s cannot be turned off while the peer is Up, because its BFD session is %s: FRR would report BFD down to the neighbor, which then ends the BGP session. Set the peer to Down, and once that generation is applied turn BFD off and set it to Up again", address, state)
		}
	}
	return nil
}

const bfdNoSession = "none"

// peerBFDState returns the state of FRR's BFD session to a BGP peer: up,
// init, down, shutdown, or bfdNoSession.
func peerBFDState(ctx context.Context, run routingRead, vrf, address string) (string, error) {
	raw, err := run(ctx, routingBFDPeers)
	if err != nil {
		return "", err
	}
	var sessions []struct {
		Peer   string `json:"peer"`
		VRF    string `json:"vrf"`
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &sessions) != nil || sessions == nil {
		return "", fmt.Errorf("invalid FRR BFD JSON")
	}
	state := bfdNoSession
	for _, s := range sessions {
		if s.VRF == "" {
			s.VRF = "default"
		}
		if s.VRF != vrf || s.Peer != address {
			continue
		}
		switch s.Status {
		case "up", "init", "down", "shutdown":
		default:
			s.Status = "unknown"
		}
		// More than one session to an address: the one that is not down counts.
		if state == bfdNoSession || state == "down" || state == "shutdown" {
			state = s.Status
		}
	}
	return state, nil
}

func supervisorRunning(status []byte) map[string]bool {
	running := map[string]bool{}
	for line := range strings.SplitSeq(string(status), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == "RUNNING" {
			running[f[0]] = true
		}
	}
	return running
}
