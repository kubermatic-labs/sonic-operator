// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// networkVLANOwnerBackend is what VLAN ownership of the switchlet needs from
// the backend.
type networkVLANOwnerBackend interface {
	// PrepareNetworkVLANs prepares the records of requests before the claims
	// in dropped are deleted, and returns the claims it settled.
	PrepareNetworkVLANs(ctx context.Context, requests []*swtypes.NetworkRequest, dropped []string) ([]string, error)
	AdoptNetworkVLANOwners(ctx context.Context, owners []sonic.NetworkVLANOwner) error
	NetworkVLANMembers(ctx context.Context, ids []uint32) (map[uint32]map[string]string, error)
	NetworkClaims(context.Context) (map[string]bool, error)
}

var (
	_ networkVLANOwnerBackend = (*sonic.SonicBackend)(nil)
	_ switchlet.VLANBackend   = (*switchletApplier)(nil)
)

// prepareVLANs prepares the VLAN records of a generation of the switchlet
// (see sonic.PrepareNetworkVLANs), in its transaction, before the dropped
// claims are deleted. round may be nil.
func (s *proxyServer) prepareVLANs(ctx context.Context, request *pb.ApplySwitchConfigRequest, round *ownershipRound) error {
	backend, ok := s.SwitchBackend.(networkVLANOwnerBackend)
	if !ok {
		return nil
	}
	var requests []*swtypes.NetworkRequest
	for _, e := range request.GetEntries() {
		if n := e.GetNetwork(); n.GetKind() == kindVLAN && swtypes.IsSwitchletOwner(n.GetOwnerId()) {
			requests = append(requests, &swtypes.NetworkRequest{Kind: n.GetKind(), OwnerID: n.GetOwnerId(), Spec: n.GetSpecJson()})
		}
	}
	if len(requests) == 0 {
		return nil
	}
	var dropped []string
	if round != nil {
		dropped = round.removed
	}
	settled, err := backend.PrepareNetworkVLANs(ctx, requests, dropped)
	if err != nil {
		return fmt.Errorf("prepare the VLANs: %w", err)
	}
	if round != nil {
		round.removed = slices.DeleteFunc(slices.Clone(round.removed), func(c string) bool { return slices.Contains(settled, c) })
	}
	return nil
}

// whileApplied runs f while no transaction is in flight and the generation
// is the one the switch applied last.
func (a *switchletApplier) whileApplied(ctx context.Context, uid string, generation int64, f func(networkVLANOwnerBackend) error) error {
	backend, ok := a.server.SwitchBackend.(networkVLANOwnerBackend)
	if !ok || a.server.transactions == nil {
		return errors.New("the switchlet keeps no VLAN records")
	}
	return a.server.transactions.WhileIdle(ctx, func(st txn.Status) error {
		if st.Applied == nil || st.Applied.UID != uid || st.Applied.Number != generation {
			return fmt.Errorf("generation %d is not the one the switch applied last", generation)
		}
		return f(backend)
	})
}

// AdoptVLANOwners implements switchlet.VLANBackend. The network journal goes
// first. A cut-off between it and the ownership record is repaired by the
// next call, which finds the old claim in the record only.
func (a *switchletApplier) AdoptVLANOwners(ctx context.Context, uid string, generation int64, owners []switchlet.VLANOwner) error {
	return a.whileApplied(ctx, uid, generation, func(backend networkVLANOwnerBackend) error {
		out := make([]sonic.NetworkVLANOwner, 0, len(owners))
		for _, o := range owners {
			out = append(out, sonic.NetworkVLANOwner{ID: o.ID, Owner: o.Owner, Delete: o.Delete})
		}
		if err := backend.AdoptNetworkVLANOwners(ctx, out); err != nil {
			return err
		}
		if a.server.ownership == nil {
			return nil
		}
		record, err := a.server.ownership.load()
		if err != nil || record == nil {
			return nil // reported as OwnershipUnknown
		}
		held, err := backend.NetworkClaims(ctx)
		if err != nil {
			return err
		}
		claims := map[string]bool{}
		for _, c := range record.Claims {
			claims[c] = true
		}
		for _, o := range owners {
			from, to := swtypes.ClaimID(kindVLAN, swtypes.SwitchletVLANOwnerID(o.ID, "")), swtypes.ClaimID(kindVLAN, o.Owner)
			if claims[from] && !held[from] {
				delete(claims, from)
				claims[to] = true
			}
		}
		next := *record
		if next.Claims = slices.Sorted(maps.Keys(claims)); slices.Equal(next.Claims, record.Claims) {
			return nil
		}
		return a.server.ownership.save(&next)
	})
}

// VLANMembers implements switchlet.VLANBackend.
func (a *switchletApplier) VLANMembers(ctx context.Context, uid string, generation int64, ids []uint32) ([]api.SwitchConfigVLANStatus, error) {
	var out []api.SwitchConfigVLANStatus
	err := a.whileApplied(ctx, uid, generation, func(backend networkVLANOwnerBackend) error {
		members, err := backend.NetworkVLANMembers(ctx, ids)
		if err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(members)) {
			item := api.SwitchConfigVLANStatus{ID: id}
			for _, name := range slices.Sorted(maps.Keys(members[id])) {
				item.Members = append(item.Members, api.SwitchVLANObservedMember{InterfaceName: name, TaggingMode: members[id][name]})
			}
			out = append(out, item)
		}
		return nil
	})
	return out, err
}
