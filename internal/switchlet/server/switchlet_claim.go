// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// networkVLANClaimBackend is what a claim of VLANs needs from the backend.
type networkVLANClaimBackend interface {
	// ClaimNetworkVLANs records the VLANs and their members as owned, all or
	// none, and returns the keys that were not owned before.
	ClaimNetworkVLANs(ctx context.Context, claims []sonic.NetworkVLANClaim) (map[uint32][]string, error)
}

var (
	_ networkVLANClaimBackend = (*sonic.SonicBackend)(nil)
	_ switchlet.VLANClaimer   = (*switchletApplier)(nil)
)

// ClaimVLANs implements switchlet.VLANClaimer. The transaction engine's lock
// is held throughout, so no transaction snapshots the records while they
// change. Only the network journal changes: the ownership record already has
// the claim of every VLAN of the applied generation.
func (a *switchletApplier) ClaimVLANs(ctx context.Context, c switchlet.VLANClaim) ([]switchlet.ClaimedVLAN, error) {
	s := a.server
	backend, ok := s.SwitchBackend.(networkVLANClaimBackend)
	if !ok || s.transactions == nil {
		return nil, fmt.Errorf("%w: the switchlet keeps no VLAN records", switchcommand.ErrNotSupported)
	}
	if s.ownership == nil {
		return nil, fmt.Errorf("%w: the switchlet keeps no ownership record (--switchconfig-ownership-file), so it could not delete a claimed VLAN", switchcommand.ErrNotSupported)
	}
	if !s.writes.AllowsNetworkKind(kindVLAN) {
		return nil, fmt.Errorf("%w (%s): VLANs; nothing was recorded", switchcommand.ErrOutsideWriteCeiling, s.writes)
	}
	var out []switchlet.ClaimedVLAN
	idle := false
	err := s.transactions.WhileIdle(ctx, func(st txn.Status) error {
		idle = true
		record, err := s.ownership.load()
		if err != nil || record == nil {
			return fmt.Errorf("%w: the switch lost its record of owned configuration (OwnershipUnknown); confirm the claims of the applied generation first. Nothing was recorded", switchcommand.ErrNotClaimable)
		}
		if st.Applied == nil || st.Applied.UID != c.SwitchConfigUID || st.Applied.Number != c.Generation ||
			record.SwitchConfigUID != c.SwitchConfigUID || record.Generation != c.Generation {
			return fmt.Errorf("%w: generation %d, the current one, is not the generation the switch applied and recorded last; nothing was recorded. Issue it again once that generation is applied", switchcommand.ErrNotClaimable, c.Generation)
		}
		claims := make([]sonic.NetworkVLANClaim, 0, len(c.VLANs))
		for _, v := range c.VLANs {
			if !slices.Contains(record.Claims, swtypes.ClaimID(kindVLAN, v.Owner)) {
				return fmt.Errorf("%w: the switch's ownership record does not list VLAN %d for its SwitchVLAN; nothing was recorded. Wait until the SwitchVLAN is Ready", switchcommand.ErrNotClaimable, v.ID)
			}
			claim := sonic.NetworkVLANClaim{ID: v.ID, Owner: v.Owner}
			for _, m := range v.Members {
				claim.Members = append(claim.Members, swtypes.VLANMember{InterfaceName: m.InterfaceName, TaggingMode: m.TaggingMode})
			}
			claims = append(claims, claim)
		}
		added, err := backend.ClaimNetworkVLANs(ctx, claims)
		if errors.Is(err, sonic.ErrClaimRefused) {
			return fmt.Errorf("%w: %w; nothing was recorded", switchcommand.ErrNotClaimable, err)
		}
		if errors.Is(err, sonic.ErrClaimUncertain) {
			return fmt.Errorf("%w: %w", switchcommand.ErrClaimUncertain, err)
		}
		if err != nil {
			return notRecorded("the switch could not record the VLANs", err)
		}
		for _, v := range c.VLANs {
			item := switchlet.ClaimedVLAN{VLANID: v.ID, Keys: []string{fmt.Sprintf("VLAN|Vlan%d", v.ID)}, Added: added[v.ID]}
			for _, m := range v.Members {
				item.Keys = append(item.Keys, fmt.Sprintf("VLAN_MEMBER|Vlan%d|%s", v.ID, m.InterfaceName))
			}
			slices.Sort(item.Keys)
			if item.Added == nil {
				item.Added = []string{}
			}
			out = append(out, item)
		}
		return nil
	})
	if errors.Is(err, txn.ErrPending) || errors.Is(err, txn.ErrNotRecovered) {
		return nil, fmt.Errorf("%w: %w; nothing was recorded. Issue it again once the generation is confirmed or rolled back", switchcommand.ErrTransactionInFlight, err)
	}
	if err != nil && !idle {
		return nil, notRecorded("the switch cannot tell whether a transaction runs", err)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// notRecorded is the error of a claim that failed before it changed anything.
func notRecorded(what string, err error) error {
	return fmt.Errorf("%s (%w), so this command recorded nothing. Fix the cause and issue the claim again: repeating it is safe", what, err)
}
