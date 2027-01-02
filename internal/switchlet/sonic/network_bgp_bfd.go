// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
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

// SONiC's own firewall drops packets to some addresses of the switch: caclmgrd
// (sonic-host-services 202511 and 202611, scripts/caclmgrd,
// generate_block_ip2me_traffic_iptables_commands) adds "-A INPUT -d ADDRESS -j
// DROP", in every VRF, for the network address of each address of an
// INTERFACE, PORTCHANNEL_INTERFACE and LOOPBACK_INTERFACE, and for the first
// host address of each subnet of a VLAN_INTERFACE. BGP is accepted before
// that, BFD is not: caclmgrd accepts it once BFD_SESSION_TABLE of STATE_DB has
// a session, and those of bfdd are not there.
//
// In a /31 or /127 the network address belongs to one of the two switches, in a
// /32 or /128 it is the address itself.

// firewalledAddress returns the address that caclmgrd drops packets to because
// of an interface row with prefix in table.
func firewalledAddress(table string, prefix netip.Prefix) netip.Addr {
	first := prefix.Masked().Addr()
	if table == "VLAN_INTERFACE" && prefix.Bits() < prefix.Addr().BitLen()-1 {
		return first.Next()
	}
	return first
}

// bfdFirewalled refuses BFD for a peer whose packets the firewall of this
// switch drops. Without a local address, those of the most specific subnets
// with the neighbor count. If there is none, the local address is not known
// and nothing is refused.
func bfdFirewalled(db vlanChangeDB, vrf, local, address string) error {
	neighbor, err := netip.ParseAddr(address)
	if err != nil {
		return err
	}
	blocked := map[netip.Addr]string{}
	locals, bits := []netip.Addr{}, -1
	for _, key := range slices.Sorted(maps.Keys(db)) {
		parts := strings.Split(key, "|")
		if len(parts) != 3 {
			continue
		}
		switch parts[0] {
		case "INTERFACE", "PORTCHANNEL_INTERFACE", "VLAN_INTERFACE", "LOOPBACK_INTERFACE":
		default:
			continue
		}
		prefix, err := netip.ParsePrefix(parts[2])
		if err != nil {
			continue
		}
		blocked[firewalledAddress(parts[0], prefix)] = key
		rowVRF := db[parts[0]+"|"+parts[1]]["vrf_name"]
		if rowVRF == "" {
			rowVRF = "default"
		}
		if rowVRF != vrf || !prefix.Contains(neighbor) || prefix.Bits() < bits {
			continue
		}
		if prefix.Bits() > bits {
			locals, bits = nil, prefix.Bits()
		}
		locals = append(locals, prefix.Addr())
	}
	if local != "" {
		a, err := netip.ParseAddr(local)
		if err != nil {
			return err
		}
		locals = []netip.Addr{a}
	}
	for _, a := range locals {
		if key := blocked[a]; key != "" {
			return fmt.Errorf("BFD for %s cannot come up: the firewall of SONiC (caclmgrd) drops all BFD packets to the local address %s, because of %s. It does so for the network address of a subnet, such as the lower address of a /31, for a loopback address with /32 or /128, and for the first host address of a VLAN subnet. Use another local address for the session, or remove bfd from the peer", address, a, key)
		}
	}
	return nil
}

// The hold time of a peer with BFD.
//
// FRR 10.4.1 (SONiC 202511) tests the hold time that is configured for the
// peer itself, not the one in effect: if there is none, it takes the peer for
// one without a hold timer and ends the session only 30 s after BFD went down
// (bfd_session_status_update in bgpd/bgp_bfd.c, BFD_DEF_STRICT_HOLD_TIME). FRR
// 10.7.1 (202611) waits only if the peer or the instance has the hold time 0.
//
// So a switchlet that turns BFD on also writes the timers that are in effect
// anyway as the peer's own. That changes nothing for the session: FRR sets
// them without a reset (peer_timers_set, and PEER_FLAG_TIMER is
// peer_change_none) and reads them when a session starts. frrcfgd handles
// the two fields as one, before bfd, and ignores a field without the other
// (frrcfgd.py, bgp_neighbor_handler and __add_op_to_data).
const (
	bgpKeepaliveField = "keepalive"
	bgpHoldtimeField  = "holdtime"
	bgpGlobalsTable   = "BGP_GLOBALS|"
	// FRR's defaults (bgpd/bgp_vty.c, profile traditional).
	bgpDefaultKeepalive, bgpDefaultHoldtime = 60, 180
)

type bgpTimers struct{ keepalive, holdtime uint64 }

func (t bgpTimers) fields() map[string]string {
	return map[string]string{bgpKeepaliveField: strconv.FormatUint(t.keepalive, 10), bgpHoldtimeField: strconv.FormatUint(t.holdtime, 10)}
}

// parseBGPTimers returns the timers as FRR stores them. ok is false if FRR
// refuses them.
func parseBGPTimers(keepalive, holdtime string) (t bgpTimers, ok bool) {
	var err1, err2 error
	t.keepalive, err1 = strconv.ParseUint(keepalive, 10, 16)
	t.holdtime, err2 = strconv.ParseUint(holdtime, 10, 16)
	t.keepalive = min(t.keepalive, t.holdtime/3)
	return t, err1 == nil && err2 == nil && (t.holdtime == 0 || t.holdtime >= 3)
}

// timerFields returns the two fields of row, or nil if it has neither.
func timerFields(row map[string]string) map[string]string {
	out := map[string]string{}
	for _, field := range []string{bgpKeepaliveField, bgpHoldtimeField} {
		if value, ok := row[field]; ok {
			out[field] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// bfdPeerRow returns the row of the BGP peer that p plans, if p manages BFD.
func bfdPeerRow(p *networkPlan) (key, vrf, address string, ok bool) {
	if p == nil {
		return "", "", "", false
	}
	peer, ok := strings.CutPrefix(p.Identity, "BGPPeer|")
	if !ok || p.Desired[bgpNeighborTable+peer][bgpBFDField] == "" {
		return "", "", "", false
	}
	vrf, address, _ = strings.Cut(peer, "|")
	return bgpNeighborTable + peer, vrf, address, true
}

// attachBFDTimers adds the timers to the plan p of a peer with BFD on. Which
// timers are the switchlet's only the record tells, so the planner cannot. A
// pending write is finished as it was planned.
//
// Timers of somebody else are never touched. With a hold time of their own
// they already do what BFD needs. With the hold time 0, or with one field
// alone, which FRR does not get, BFD would act late, and it cannot be fixed
// without overwriting or completing them: that is refused.
func attachBFDTimers(p *networkPlan, db vlanChangeDB, record *networkRecord) error {
	key, vrf, address, ok := bfdPeerRow(p)
	if !ok || p.Desired[key][bgpBFDField] != bgpBFDOn {
		return nil
	}
	recorded := vlanChangeDB(nil)
	pending := record != nil && record.Pending != nil
	switch {
	case pending:
		recorded = record.Pending.After
	case record != nil:
		recorded = record.Fields
	}
	if fields := timerFields(recorded[key]); fields != nil {
		attachTimers(p, key, vrf, address, fields, timerFields(db[key]) == nil)
		return nil
	}
	if pending {
		return nil
	}
	timers := bgpTimers{bgpDefaultKeepalive, bgpDefaultHoldtime}
	if global := timerFields(db[bgpGlobalsTable+vrf]); len(global) == 2 {
		if timers, ok = parseBGPTimers(global[bgpKeepaliveField], global[bgpHoldtimeField]); !ok || timers.holdtime == 0 {
			return fmt.Errorf("BFD for %s needs a BGP hold time, and %s has %s=%q: FRR would act on BFD 30 s late. Set a hold time of at least 3 there, or remove %s and %s", address, bgpGlobalsTable+vrf, bgpHoldtimeField, global[bgpHoldtimeField], bgpKeepaliveField, bgpHoldtimeField)
		}
	}
	if foreign := timerFields(db[key]); foreign != nil {
		if len(foreign) == 1 {
			return fmt.Errorf("BFD for %s needs a BGP hold time of the peer, and %s has only one of %s and %s, which the operator did not write: SONiC ignores it, and the FRR of SONiC 202511 would act on BFD 30 s late. Set both on the switch, or remove the one that is there", address, key, bgpKeepaliveField, bgpHoldtimeField)
		}
		if t, ok := parseBGPTimers(foreign[bgpKeepaliveField], foreign[bgpHoldtimeField]); !ok || t.holdtime == 0 {
			return fmt.Errorf("BFD for %s needs a BGP hold time of the peer, and %s has %s=%q, which the operator did not write: FRR would act on BFD 30 s late. Set a hold time of at least 3 on the switch, or remove %s and %s there", address, key, bgpHoldtimeField, foreign[bgpHoldtimeField], bgpKeepaliveField, bgpHoldtimeField)
		}
		return nil
	}
	attachTimers(p, key, vrf, address, timers.fields(), true)
	return nil
}

// attachTimers adds fields to the peer's row in p, and their line to its
// runtime check. add: they are not in CONFIG_DB yet, and must be the timers
// that FRR uses for the peer now.
func attachTimers(p *networkPlan, key, vrf, address string, fields map[string]string, add bool) {
	p.Desired[key] = maps.Clone(p.Desired[key])
	maps.Copy(p.Desired[key], fields)
	if runtime := p.Runtime; runtime != nil {
		line := fmt.Sprintf("neighbor %s timers %s %s", address, fields[bgpKeepaliveField], fields[bgpHoldtimeField])
		p.Runtime = func(ctx context.Context, m *SonicBackend) (bool, json.RawMessage, error) {
			verified, observed, err := runtime(ctx, m)
			if err != nil || !verified {
				return verified, observed, err
			}
			config, err := runRoutingRead(ctx, routingBGPConfig)
			if err != nil {
				return false, observed, err
			}
			_, instance := bgpInstanceLines(config, vrf)
			return instance[line], observed, nil
		}
	}
	if !add {
		return
	}
	preflight := p.Preflight
	p.Preflight = func(ctx context.Context, m *SonicBackend) error {
		if err := bfdTimersPreflight(ctx, runRoutingRead, vrf, address, fields); err != nil {
			return err
		}
		if preflight == nil {
			return nil
		}
		return preflight(ctx, m)
	}
}

// bfdTimersPreflight checks that fields are the timers FRR uses for the peer
// now, so that writing them for the peer changes none.
func bfdTimersPreflight(ctx context.Context, run routingRead, vrf, address string, fields map[string]string) error {
	config, err := run(ctx, routingBGPConfig)
	if err != nil {
		return err
	}
	global, instance := bgpInstanceLines(config, vrf)
	want := fields[bgpKeepaliveField] + " " + fields[bgpHoldtimeField]
	inEffect := fmt.Sprintf("%d %d", bgpDefaultKeepalive, bgpDefaultHoldtime)
	if !global["frr defaults traditional"] {
		inEffect = "" // another profile has other defaults, and prints no line for them
	}
	for line := range instance {
		if value, ok := strings.CutPrefix(line, "timers bgp "); ok {
			if f := strings.Fields(value); len(f) >= 2 {
				inEffect = strings.Join(f[:2], " ")
			}
		}
	}
	if keepalive, holdtime, _ := strings.Cut(inEffect, " "); inEffect != "" {
		if t, ok := parseBGPTimers(keepalive, holdtime); ok {
			inEffect = fmt.Sprintf("%d %d", t.keepalive, t.holdtime)
		}
	}
	if inEffect == want {
		return nil
	}
	if inEffect == "" {
		inEffect = "unknown, because FRR does not use its traditional defaults"
	}
	return fmt.Errorf("BFD for %s needs a BGP hold time of the peer, and the operator would write the timers %s, but those of the BGP instance %s in FRR are %s. Set %s and %s of %s on the switch, so that the peer keeps the timers you want", address, want, vrf, inEffect, bgpKeepaliveField, bgpHoldtimeField, bgpNeighborTable+vrf+"|"+address)
}

// bgpInstanceLines returns the lines of FRR's configuration that are in no
// block, and those of the BGP instance of vrf outside an address family.
func bgpInstanceLines(config []byte, vrf string) (global, instance map[string]bool) {
	global, instance = map[string]bool{}, map[string]bool{}
	inside, af := false, false
	for line := range strings.SplitSeq(string(config), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
		case line[0] != ' ' && line[0] != '\t':
			af = false
			f := strings.Fields(trimmed)
			inside = len(f) >= 3 && f[0] == "router" && f[1] == "bgp" &&
				((len(f) == 3 && vrf == "default") || (len(f) == 5 && f[3] == "vrf" && f[4] == vrf))
			global[trimmed] = true
		case !inside:
		case strings.HasPrefix(trimmed, "address-family "):
			af = true
		case trimmed == "exit-address-family":
			af = false
		case !af:
			instance[trimmed] = true
		}
	}
	return global, instance
}

// planBFDTimersCleanup returns the cleanup that takes the timers out of the
// row of a peer whose BFD p turns off, or nil. Only timers that the record
// says a switchlet wrote are removed. FRR then uses those of the instance from
// the next session on (peer_timers_unset), which resets none.
func planBFDTimersCleanup(p *networkPlan, db vlanChangeDB, record *networkRecord) (*networkCleanup, error) {
	key, _, address, ok := bfdPeerRow(p)
	if !ok || record == nil || p.Desired[key][bgpBFDField] != bgpBFDOff {
		return nil, nil
	}
	written := timerFields(record.Owned[key])
	if written == nil {
		return nil, nil
	}
	c := &networkCleanup{Key: key, Fields: written}
	switch current := timerFields(db[key]); {
	case maps.Equal(current, written):
		c.Remove = true
	case current != nil:
		return nil, fmt.Errorf("BFD for %s cannot be turned off: somebody changed %s or %s of %s, which the operator wrote as %s and %s. Set them back on the switch, or remove both", address, bgpKeepaliveField, bgpHoldtimeField, key, written[bgpKeepaliveField], written[bgpHoldtimeField])
	}
	return c, nil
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
