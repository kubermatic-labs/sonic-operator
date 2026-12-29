// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The switchlet derives the owner of a VLAN record from the VLAN ID and the
// UID of the SwitchVLAN. An earlier switchlet derived it from the VLAN ID
// alone, the VLAN's own key. This file moves records between the two, and
// hands a VLAN over when one generation replaces its SwitchVLAN by another.
// Records with an owner that the switchlet did not derive are never touched.

// NetworkVLANOwner is the owner that the applied generation names for a VLAN.
type NetworkVLANOwner struct {
	ID     uint32
	Owner  string
	Delete bool
}

// vlanOwnerSucceeds reports whether a VLAN record may pass to owner within a
// generation of the switchlet (see PrepareNetworkVLANs).
func vlanOwnerSucceeds(r *networkRecord, owner string) bool {
	return r.Kind == networkKindVLAN && swtypes.IsSwitchletOwner(r.OwnerID) && swtypes.IsSwitchletOwner(owner)
}

// vlanOwnKey reports whether one of the two owners of VLAN id is the VLAN's
// own key: then they name the same record before and after an upgrade (or a
// downgrade) of the manager or the switchlet, not two SwitchVLANs.
func vlanOwnKey(id uint32, a, b string) bool {
	own := swtypes.SwitchletVLANOwnerID(id, "")
	return a == own || b == own
}

// PrepareNetworkVLANs runs in a transaction of the switchlet before the
// claims in dropped are deleted. requests are the VLAN requests of the
// generation. It returns the claims of the records that passed to another
// owner; they are settled and must not be deleted.
//
//   - A record under the VLAN's own key passes to the SwitchVLAN's owner, and
//     the reverse. It keeps what it owns of the rows the request lists. Any
//     other row it owned stays on the switch and is nobody's: the record does
//     not say which SwitchVLAN added it.
//   - A record of another SwitchVLAN, which this generation replaces: with
//     deletionPolicy Delete (and its claim dropped), its unchanged members
//     that the request does not list are removed, and the rows that both list
//     pass on, as if they had been deleted and added again. Otherwise nothing
//     is removed and the new owner owns nothing of it.
//   - A member that the request no longer lists and the record owns is removed
//     now if it is a port channel whose claim is dropped: the port channel
//     cannot be deleted while it is a member.
//
// The records change before CONFIG_DB does, so a rollback restores every
// removed row. The removal waits until SONiC took the members out.
func (m *SonicBackend) PrepareNetworkVLANs(ctx context.Context, requests []*swtypes.NetworkRequest, dropped []string) ([]string, error) {
	superseded, err := m.prepareNetworkVLANs(ctx, requests, dropped)
	if err != nil && !errors.Is(err, txn.ErrNotReady) && networkNotReady(err) {
		err = fmt.Errorf("%w: %w", txn.ErrNotReady, err)
	}
	return superseded, err
}

func (m *SonicBackend) prepareNetworkVLANs(ctx context.Context, requests []*swtypes.NetworkRequest, dropped []string) ([]string, error) {
	requests = slices.DeleteFunc(slices.Clone(requests), func(r *swtypes.NetworkRequest) bool {
		return r.Kind != networkKindVLAN || !swtypes.IsSwitchletOwner(r.OwnerID)
	})
	if len(requests) == 0 {
		return nil, nil
	}
	if !txn.IsWithin(ctx) {
		return nil, fmt.Errorf("VLANs are written only through the transaction engine (--switchconfig-transactions)")
	}
	locks, unlock, err := m.lockNetworkVLANs(ctx, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := loadNetworkJournal(locks.network)
	if err != nil {
		return nil, err
	}
	for id, r := range state.Records {
		if r.Pending != nil {
			return nil, fmt.Errorf("network operation %s is pending", id)
		}
	}
	db, raw, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	next := *state
	next.Records = maps.Clone(state.Records)
	leaving := droppedPortChannels(state, dropped)
	removed := vlanChangeDB{}
	var superseded []string
	for _, r := range requests {
		p, err := decodeNetworkVLAN(r)
		if err != nil {
			return nil, err
		}
		old := state.Records[p.identity]
		if old == nil || !vlanOwnerSucceeds(old, r.OwnerID) {
			continue // new, or refused when it is written
		}
		claim := swtypes.ClaimID(old.Kind, old.OwnerID)
		record, gone := succeedVLANRecord(db, p, old, slices.Contains(dropped, claim), leaving)
		next.Records[p.identity] = record
		maps.Copy(removed, gone)
		if old.OwnerID != r.OwnerID {
			superseded = append(superseded, claim)
		}
	}
	if !reflect.DeepEqual(next.Records, state.Records) {
		if err := storeNetworkJournal(locks.network, &next); err != nil {
			return nil, fmt.Errorf("network journal: %w", err)
		}
	}
	if len(removed) == 0 {
		return superseded, nil
	}
	m.configDirty = true
	applied, err := m.casVLANChange(ctx, raw, removed, vlanChangeDB{})
	if err != nil {
		return nil, fmt.Errorf("remove VLAN members: write outcome uncertain: %w", err)
	}
	if !applied {
		return nil, networkNotReadyError{fmt.Errorf("CONFIG_DB changed during the removal of the VLAN members")}
	}
	return superseded, m.waitVLANMembersLeft(ctx, removed)
}

// succeedVLANRecord returns the record of old after the preparation of p, and
// the member rows to remove now.
func succeedVLANRecord(db vlanChangeDB, p *networkVLANPlan, old *networkRecord, dropped bool, leaving map[string]bool) (*networkRecord, vlanChangeDB) {
	out := *old
	out.OwnerID, out.Owned, out.Fields = p.ownerID, vlanChangeDB{}, maps.Clone(old.Fields)
	removed := vlanChangeDB{}
	same, ownKey := old.OwnerID == p.ownerID, vlanOwnKey(p.id, old.OwnerID, p.ownerID)
	replaced := !same && !ownKey && dropped && old.DeletionPolicy == networkVLANDeletionDelete
	for key, fields := range old.Owned {
		_, port, member := vlanMemberRow(key)
		listed := maps.Equal(p.desired[key], fields)
		remove := member && maps.Equal(db[key], fields) && (replaced && !listed || same && p.removeOwned && p.desired[key] == nil && leaving[port])
		switch {
		case remove:
			removed[key] = fields
			delete(out.Fields, key)
		case same, listed && (ownKey || replaced):
			out.Owned[key] = fields
		}
	}
	if !same {
		out.DeletionPolicy = p.deletionPolicy()
	}
	return &out, removed
}

// droppedPortChannels returns the names of the port channels whose claims
// are in dropped.
func droppedPortChannels(state *networkJournalState, dropped []string) map[string]bool {
	out := map[string]bool{}
	for _, r := range state.Records {
		if r.Kind != "PortChannel" || !slices.Contains(dropped, swtypes.ClaimID(r.Kind, r.OwnerID)) {
			continue
		}
		for key := range r.Fields {
			if table, name, _ := strings.Cut(key, "|"); table == "PORTCHANNEL" {
				out[name] = true
			}
		}
	}
	return out
}

// AdoptNetworkVLANOwners gives the records that are still under their VLAN's
// own key to the owners of the applied generation, with everything they own.
// It must run outside a transaction, while none can start. It changes the
// network journal only.
func (m *SonicBackend) AdoptNetworkVLANOwners(ctx context.Context, owners []NetworkVLANOwner) error {
	g := &networkGroup{m: m}
	locks, unlock, err := g.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	state, err := loadNetworkJournal(locks.network)
	if err != nil {
		return err
	}
	records := maps.Clone(state.Records)
	for _, o := range owners {
		identity := fmt.Sprintf("VLAN|%d", o.ID)
		r := records[identity]
		if r == nil || r.Kind != networkKindVLAN || r.Pending != nil || r.OwnerID != swtypes.SwitchletVLANOwnerID(o.ID, "") || r.OwnerID == o.Owner {
			continue
		}
		adopted := *r
		adopted.OwnerID = o.Owner
		if o.Delete {
			adopted.DeletionPolicy = networkVLANDeletionDelete
		}
		records[identity] = &adopted
	}
	if reflect.DeepEqual(records, state.Records) {
		return nil
	}
	if err := m.checkTransactionGuard(ctx); err != nil {
		return err
	}
	if err := g.checkOtherWriters(ctx, locks); err != nil {
		return err
	}
	state.Records = records
	return storeNetworkJournal(locks.network, state)
}

// NetworkVLANMembers returns the members of the VLANs ids by VLAN and
// interface, with their tagging mode. A port that CONFIG_DB lists, or that
// SONiC still has in the VLAN (APPL_DB), is a member.
func (m *SonicBackend) NetworkVLANMembers(ctx context.Context, ids []uint32) (map[uint32]map[string]string, error) {
	_, unlock, err := m.lockNetworkVLANs(ctx, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// APPL_DB first: a port that a writer outside the locks adds in between
	// is then still seen in CONFIG_DB, which it reaches first.
	appl, err := m.networkVLANRuntime(ctx)
	if err != nil {
		return nil, err
	}
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	byName, out := map[string]map[string]string{}, map[uint32]map[string]string{}
	for _, id := range ids {
		name := fmt.Sprintf("Vlan%d", id)
		byName[name] = map[string]string{}
		maps.Copy(byName[name], appl[name])
		out[id] = byName[name]
	}
	for key, fields := range db {
		if vlan, port, ok := vlanMemberRow(key); ok && byName[vlan] != nil {
			byName[vlan][port] = fields["tagging_mode"]
		}
	}
	return out, nil
}
