// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The L2VNI mappings that the EVPN record declares are an allowlist: once
// advertise-all-vni is on, FRR advertises every VNI of the switch, so a
// mapping is created, and a session enabled, only for a declared set whose
// owners are known. The set changes only while every BGP and EVPN session is
// shut down, because SONiC 202511 does not change it atomically for FRR:
//   - frrcfgd replaces an extended community list by "no bgp extcommunity-list"
//     and one command per route target (hdl_com_set in frrcfgd.py). Until the
//     last one, the peer's route maps deny routes of every tenant.
//   - an L2VNI that loses its RD and route targets before its VXLAN interface,
//     or gets the interface first, is advertised with FRR's automatic ones
//     (evpn_unconfigure_rd in FRR 10.4.1, bgpd/bgp_evpn_vty.c).
const (
	evpnRecordIdentity    = "EVPN|default"
	evpnCommunityListRows = "EXTENDED_COMMUNITY_SET|"
	evpnCommunityMembers  = "community_member@"
	evpnPeersDownFirst    = "the L2VNI mappings of an applied EVPN advertisement change only while every BGP and EVPN peer of the switch is down"
)

// evpnMappingsChange reports whether r declares other mappings than record,
// and returns the spec of r. A legacy record without mappings has none to
// compare with.
func evpnMappingsChange(record *networkRecord, r *swtypes.NetworkRequest) (bool, *evpnGlobalSpec, error) {
	if r == nil || r.Kind != "EVPN" || record == nil || len(record.EVPNMappings) == 0 {
		return false, nil, nil
	}
	var spec evpnGlobalSpec
	if err := mlagJSON(r.Spec, &spec, false); err != nil {
		return false, nil, err
	}
	return !reflect.DeepEqual(record.EVPNMappings, spec.Mappings), &spec, nil
}

// evpnLiveRows returns the BGP neighbors, and the EVPN address families, that
// CONFIG_DB does not have shut down.
func evpnLiveRows(db vlanChangeDB) []string {
	var out []string
	for key, row := range db {
		if (strings.HasPrefix(key, bgpNeighborTable) || strings.HasPrefix(key, bgpNeighborAFTable) && strings.HasSuffix(key, "|"+evpnAF)) && row[bgpAdminStatus] != bgpAdminDown {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// evpnMappingRecord returns the VLANVNI record that covers a row, or nil.
func evpnMappingRecord(state *networkJournalState, key string) *networkRecord {
	for _, r := range state.Records {
		if r.Kind == networkKindVLANVNI && r.Fields[key] != nil {
			return r
		}
	}
	return nil
}

// evpnForeignMapping refuses if the switch has a row of an L2VNI that no
// SwitchVLANVNI wrote or adopted.
func evpnForeignMapping(db vlanChangeDB, state *networkJournalState) error {
	for _, key := range slices.Sorted(maps.Keys(db)) {
		if (strings.HasPrefix(key, "VXLAN_TUNNEL_MAP|") || strings.HasPrefix(key, "BGP_GLOBALS_EVPN_")) && evpnMappingRecord(state, key) == nil {
			return fmt.Errorf("the L2VNI mappings cannot change: %s is on the switch and the operator did not create it; it was not touched. Remove it on the switch if nothing needs it", key)
		}
	}
	return nil
}

// evpnMappingsReplaceable checks a changed set of mappings against CONFIG_DB
// and the journal: no session, no L2VNI of somebody else, no L2VNI left that
// the set does not declare, and no mapping that changes its owner.
func evpnMappingsReplaceable(db vlanChangeDB, state *networkJournalState, before, after []swtypes.EVPNMappingSnapshot) error {
	if live := evpnLiveRows(db); len(live) > 0 {
		return evpnPeersUp(live)
	}
	if err := evpnForeignMapping(db, state); err != nil {
		return err
	}
	declared := map[string]bool{}
	for _, ref := range after {
		declared[ref.UID] = true
		for _, old := range before {
			if old.Tunnel == ref.Tunnel && old.VLANID == ref.VLANID && old.UID != ref.UID {
				return fmt.Errorf("the L2VNI mapping of Vlan%d is declared for another owner; ownership cannot transfer", ref.VLANID)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(db)) {
		if r := evpnMappingRecord(state, key); r != nil && !declared[r.OwnerID] {
			return fmt.Errorf("the L2VNI mappings cannot change: %s is still on the switch, but the new set does not have its L2VNI", key)
		}
	}
	return nil
}

func evpnPeersUp(live []string) error {
	return fmt.Errorf("%s, and these are up: %s. Set adminState Down on every SwitchEVPNPeer and SwitchBGPPeer of the switch; the same generation may change the mappings. Set them Up again once it is applied", evpnPeersDownFirst, strings.Join(live, ", "))
}

// evpnReplacePreflight adds to the plan of a changed set that FRR, too, has
// every session shut down and no L2VNI that CONFIG_DB does not have.
func evpnReplacePreflight(p *networkPlan) {
	next := p.Preflight
	p.Preflight = func(ctx context.Context, m *SonicBackend) error {
		db, _, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			return err
		}
		config, err := runRoutingRead(ctx, routingBGPConfig)
		if err != nil {
			return err
		}
		if err := evpnInitializationShutdown(config, db); err != nil {
			return err
		}
		return next(ctx, m)
	}
}

// PrepareEVPNMappings is the first step of a generation that changes the
// L2VNI mappings of an applied EVPN advertisement. It runs before the mappings
// that the generation drops are deleted. If the generation sets every peer
// that is up on the switch to Down, it shuts them down and waits for FRR;
// otherwise it refuses, and nothing was written.
//
// It must run inside a transaction: the journal is updated before CONFIG_DB,
// so that a rollback enables the peers again.
func (m *SonicBackend) PrepareEVPNMappings(ctx context.Context, requests []*swtypes.NetworkRequest) error {
	err := m.prepareEVPNMappings(ctx, requests)
	if err != nil && !errors.Is(err, txn.ErrNotReady) && networkNotReady(err) {
		return fmt.Errorf("%w: %w", txn.ErrNotReady, err)
	}
	return err
}

func (m *SonicBackend) prepareEVPNMappings(ctx context.Context, requests []*swtypes.NetworkRequest) error {
	i := slices.IndexFunc(requests, func(r *swtypes.NetworkRequest) bool { return r != nil && r.Kind == "EVPN" })
	if i < 0 {
		return nil
	}
	j, unlock, err := m.lockNetworkWriters(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.checkTransactionGuard(ctx); err != nil {
		return err
	}
	state, err := loadNetworkJournal(j)
	if err != nil {
		return err
	}
	record := state.Records[evpnRecordIdentity]
	changed, spec, err := evpnMappingsChange(record, requests[i])
	if err != nil || !changed || record.OwnerID != requests[i].OwnerID {
		return err // another owner is refused with its entry
	}
	db, raw, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	if err := evpnForeignMapping(db, state); err != nil {
		return err
	}
	if err := evpnAdoptedMapping(state, spec.Mappings); err != nil {
		return err
	}
	live := evpnLiveRows(db)
	if len(live) == 0 {
		return nil
	}
	up, down, err := evpnStopRows(db, state, requests, live)
	if err != nil {
		return err
	}
	after := maps.Clone(db)
	for key := range down {
		after[key] = maps.Clone(db[key])
		after[key][bgpAdminStatus] = bgpAdminDown
	}
	hash := vlanAuthorityHash(after)
	for id, r := range state.Records {
		if networkSubset(after, r.Fields) && (r.Kind != "Port" || r.PortLayout == networkPortLayout(after, &networkPlan{Identity: id})) {
			r.Fingerprint = hash
		}
	}
	if err := storeNetworkJournal(j, state); err != nil {
		return fmt.Errorf("network journal update before the peers are shut down: %w", err)
	}
	applied, err := m.casVLANChange(ctx, raw, up, down)
	if err != nil {
		return fmt.Errorf("shutting down the peers: write outcome uncertain: %w", err)
	}
	if !applied {
		return fmt.Errorf("CONFIG_DB changed before the peers were shut down")
	}
	return m.requirePeersStopped(withHostUnits(withContainerAccess(ctx, m.containers), m.hostUnits), slices.Sorted(maps.Keys(down)))
}

// evpnAdoptedMapping refuses to drop an L2VNI with fields that were on the
// switch before the operator: they are never deleted, so the set without the
// L2VNI could not be applied.
func evpnAdoptedMapping(state *networkJournalState, after []swtypes.EVPNMappingSnapshot) error {
	for _, id := range slices.Sorted(maps.Keys(state.Records)) {
		r := state.Records[id]
		if r.Kind != networkKindVLANVNI || slices.ContainsFunc(after, func(ref swtypes.EVPNMappingSnapshot) bool { return ref.UID == r.OwnerID }) {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(r.Fields)) {
			for field := range r.Fields[key] {
				if _, ours := r.Owned[key][field]; !ours {
					return fmt.Errorf("the L2VNI mappings cannot change: %s was on the switch before the operator managed it, so it is not removed; keep its L2VNI", key)
				}
			}
		}
	}
	return nil
}

// evpnStopRows returns the admin states of the live rows, up and down, and
// sets them down in their records. It refuses a row that the generation does
// not set to Down, or that the operator does not own.
func evpnStopRows(db vlanChangeDB, state *networkJournalState, requests []*swtypes.NetworkRequest, live []string) (vlanChangeDB, vlanChangeDB, error) {
	stops := map[string]bool{}
	for _, r := range requests {
		if r == nil || r.Kind != "BGPPeer" && r.Kind != "EVPNPeer" {
			continue
		}
		var s struct {
			AdminState string `json:"adminState"`
		}
		id, err := networkIdentity(r)
		if err == nil {
			err = json.Unmarshal(r.Spec, &s)
		}
		if err != nil {
			return nil, nil, err
		}
		stops[id] = s.AdminState != "Up"
	}
	identity := func(key string) string {
		if peer, ok := strings.CutPrefix(key, bgpNeighborTable); ok {
			return "BGPPeer|" + peer
		}
		return "EVPNPeer|" + strings.TrimSuffix(strings.TrimPrefix(key, bgpNeighborAFTable), "|"+evpnAF)
	}
	var refused []string
	for _, key := range live {
		if !stops[identity(key)] {
			refused = append(refused, key)
		}
	}
	if len(refused) > 0 {
		return nil, nil, evpnPeersUp(refused)
	}
	up, down := vlanChangeDB{}, vlanChangeDB{}
	for _, key := range live {
		r := state.Records[identity(key)]
		if r == nil || db[key][bgpAdminStatus] != bgpAdminUp || r.Fields[key][bgpAdminStatus] != bgpAdminUp || r.Owned[key][bgpAdminStatus] != bgpAdminUp {
			return nil, nil, fmt.Errorf("%s, and %s is up, but the operator did not enable it; shut it down on the switch", evpnPeersDownFirst, key)
		}
		r.Fields[key][bgpAdminStatus], r.Owned[key][bgpAdminStatus] = bgpAdminDown, bgpAdminDown
		up[key] = map[string]string{bgpAdminStatus: bgpAdminUp}
		down[key] = map[string]string{bgpAdminStatus: bgpAdminDown}
	}
	return up, down, nil
}

// requirePeersStopped waits until FRR has the neighbors shut down. Unlike the
// wait of a rollback it fails when that does not happen: the rows that go next
// would change under a running session.
func (m *SonicBackend) requirePeersStopped(ctx context.Context, peers []string) error {
	last := errors.New("still enabled in FRR")
	for start := time.Now(); time.Since(start) < networkPreflightWait; {
		config, err := runRoutingRead(ctx, routingBGPConfig)
		if err == nil && frrPeersStopped(string(config), peers) {
			return nil
		}
		if err != nil {
			last = err
		}
		if err := txn.Backoff(ctx, peerStopRetry); err != nil {
			return err
		}
	}
	return networkNotReadyError{fmt.Errorf("the peers are set down, but FRR did not shut them down in %s (%w); the L2VNI mappings were not changed", networkPreflightWait, last)}
}

// evpnPolicyMembers returns row, that of a community list, as it is when the
// route targets of its peer changed. They change with the peer's mappings, and
// only while the peer is shut down.
func evpnPolicyMembers(db, desired vlanChangeDB, key, afKey string) (map[string]string, error) {
	row, want := db[key], desired[key][evpnCommunityMembers]
	if old, ok := row[evpnCommunityMembers]; !ok || old == want {
		return row, nil
	}
	peer := strings.TrimSuffix(strings.TrimPrefix(afKey, bgpNeighborAFTable), "|"+evpnAF)
	if db[afKey][bgpAdminStatus] != bgpAdminDown || db[bgpNeighborTable+peer][bgpAdminStatus] != bgpAdminDown {
		return nil, fmt.Errorf("the route targets of EVPN peer %s change only while it is down: set adminState Down on its SwitchEVPNPeer and SwitchBGPPeer first", peer)
	}
	row = maps.Clone(row)
	row[evpnCommunityMembers] = want
	return row, nil
}
