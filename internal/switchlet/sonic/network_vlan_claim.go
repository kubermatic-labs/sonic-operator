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

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// ErrClaimRefused marks a claim of VLANs that the switch refused; nothing was
// changed.
var ErrClaimRefused = errors.New("claim refused")

// ErrClaimUncertain marks a claim whose write failed although the record may
// have been, or was, replaced.
var ErrClaimUncertain = errors.New("claim not completed cleanly")

// NetworkVLANClaim names a VLAN that its owner takes over, with all of its
// members.
type NetworkVLANClaim struct {
	ID      uint32
	Owner   string
	Members []swtypes.VLANMember
}

// ClaimNetworkVLANs records every VLAN of claims and its members as owned, all
// of them or none: from then on they are removed like rows that the operator
// added. It returns the CONFIG_DB keys that were not owned before, by VLAN.
// It never writes CONFIG_DB. It must run outside a transaction, while none can
// start.
//
// It refuses (ErrClaimRefused) unless the owner's record and CONFIG_DB both
// have exactly the named rows. Only named rows become owned: a member that a
// writer outside the cooperating locks adds after the CONFIG_DB snapshot, or
// that nobody saw, stays foreign. A named row that was changed since is not
// removed either, because a removal compares it with the record.
//
// The journal is replaced by one rename, so a stop at any point leaves the old
// record or the new one. An error after the rename (ErrClaimUncertain) means
// that the VLANs are owned now, or may be. A repeated claim settles it: taking
// the journal's lock syncs the directory before anything is read.
func (m *SonicBackend) ClaimNetworkVLANs(ctx context.Context, claims []NetworkVLANClaim) (map[uint32][]string, error) {
	g := &networkGroup{m: m}
	journal, unlock, err := g.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := m.checkTransactionGuard(ctx); err != nil {
		return nil, err
	}
	if err := g.checkOtherWriters(ctx); err != nil {
		return nil, fmt.Errorf("%w: %w; finish it first", ErrClaimRefused, err)
	}
	state, err := loadNetworkJournal(journal)
	if err != nil {
		return nil, err
	}
	for _, identity := range slices.Sorted(maps.Keys(state.Records)) {
		if state.Records[identity].Pending != nil {
			return nil, fmt.Errorf("%w: network operation %s is pending; finish it first", ErrClaimRefused, identity)
		}
	}
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	if db["CONFIG_DB_INITIALIZED"]["__sonic_string__"] != "1" {
		return nil, fmt.Errorf("%w: CONFIG_DB is not initialized (a config reload may be running); try again once it is", ErrClaimRefused)
	}
	next := *state
	next.Records = maps.Clone(state.Records)
	added, changed := map[uint32][]string{}, false
	for _, c := range claims {
		vlan := &swtypes.VLAN{ID: c.ID, Members: c.Members}
		if err := validateVLANMembership(vlan); err != nil {
			return nil, fmt.Errorf("%w: VLAN %d: %w", ErrClaimRefused, c.ID, err)
		}
		rows, identity := vlanMembershipRows(vlan), fmt.Sprintf("VLAN|%d", c.ID)
		r := state.Records[identity]
		if r == nil || r.Kind != networkKindVLAN || r.OwnerID != c.Owner {
			return nil, fmt.Errorf("%w: the switch has no record of Vlan%d for its SwitchVLAN; wait until the SwitchVLAN is Ready", ErrClaimRefused, c.ID)
		}
		if keys := changedKeys(r.Fields, rows); len(keys) > 0 {
			return nil, fmt.Errorf("%w: the switch applied Vlan%d with other rows than the claim names: %s", ErrClaimRefused, c.ID, capped(keys))
		}
		if err := vlanClaimMatches(db, state, c.ID, rows); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrClaimRefused, err)
		}
		added[c.ID] = changedKeys(r.Owned, rows)
		if len(added[c.ID]) == 0 {
			continue
		}
		claimed := *r
		claimed.Owned = rows
		next.Records[identity], changed = &claimed, true
	}
	if !changed {
		return added, nil
	}
	if err := storeNetworkJournal(journal, &next); err != nil {
		return nil, vlanClaimStoreError(journal, &next, claims, err)
	}
	return added, nil
}

// vlanClaimStoreError says what the journal holds after storing next failed
// with err. The journal's lock is still held, so what it reads is what this
// claim left.
func vlanClaimStoreError(journal *vlanAuthorityJournal, next *networkJournalState, claims []NetworkVLANClaim, err error) error {
	const repeat = "Check the switch's storage and issue the claim again: repeating it is safe"
	now, readErr := loadNetworkJournal(journal)
	if readErr != nil {
		return fmt.Errorf("%w: writing the network journal failed (%w) and it cannot be read back (%w), so the VLANs may be the operator's already. %s", ErrClaimUncertain, err, readErr, repeat)
	}
	for _, c := range claims {
		identity := fmt.Sprintf("VLAN|%d", c.ID)
		if !reflect.DeepEqual(now.Records[identity], next.Records[identity]) {
			// One rename replaces the journal: none of it is in place.
			return fmt.Errorf("network journal: %w; nothing was recorded", err)
		}
	}
	return fmt.Errorf("%w: the VLANs are recorded as the operator's, so reconcilePolicy Owned and deletionPolicy Delete apply to them, but the network journal could not be synced to disk (%w), so a power loss may undo that. %s", ErrClaimUncertain, err, repeat)
}

// vlanClaimMatches refuses unless db has VLAN id with exactly rows. The one
// thing it may have more is a field of the VLAN's row that another record of
// the operator holds with this value, such as a DHCP relay's: that is not
// foreign, and goes with its own object.
func vlanClaimMatches(db vlanChangeDB, state *networkJournalState, id uint32, rows vlanChangeDB) error {
	name := fmt.Sprintf("Vlan%d", id)
	recorded := func(key, field, value string) bool {
		for _, r := range state.Records {
			if v, ok := r.Fields[key][field]; ok && v == value {
				return true
			}
		}
		return false
	}
	var diff []string
	for key := range db {
		if vlan, _, ok := vlanMemberRow(key); ok && vlan == name && rows[key] == nil {
			diff = append(diff, key+" is on the switch and not in the SwitchVLAN")
		}
	}
	for key, want := range rows {
		if db[key] == nil {
			diff = append(diff, key+" is not on the switch")
			continue
		}
		for field, value := range want {
			if got := db[key][field]; got != value {
				diff = append(diff, fmt.Sprintf("%s has %s %q on the switch, not %q", key, field, got, value))
			}
		}
		for field, value := range db[key] {
			if _, ok := want[field]; !ok && !recorded(key, field, value) {
				diff = append(diff, fmt.Sprintf("%s has the field %s, which is not the operator's", key, field))
			}
		}
	}
	if len(diff) == 0 {
		return nil
	}
	slices.Sort(diff)
	const most = 10
	more := ""
	if len(diff) > most {
		diff, more = diff[:most], fmt.Sprintf("; and %d more", len(diff)-most)
	}
	return fmt.Errorf("%s on the switch differs from its SwitchVLAN: %s%s. Change the SwitchVLAN or the switch until they agree, and claim it again", name, strings.Join(diff, "; "), more)
}
