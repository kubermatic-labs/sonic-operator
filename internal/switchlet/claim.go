// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// VLANClaimer is the switchlet's side of taking full ownership of adopted
// VLANs.
type VLANClaimer interface {
	// ClaimVLANs records the VLANs of c and their members as owned, all of
	// them or none, and never touches CONFIG_DB. It refuses while a
	// transaction is in flight (switchcommand.ErrTransactionInFlight), for a
	// switch whose write ceiling does not permit VLANs
	// (switchcommand.ErrOutsideWriteCeiling), and unless c.Generation is the
	// applied one and CONFIG_DB has every VLAN with exactly its members
	// (switchcommand.ErrNotClaimable). A VLAN that is owned already stays as
	// it is. After switchcommand.ErrClaimUncertain the VLANs are, or may be,
	// owned; after any other error nothing was recorded, and the error says so.
	ClaimVLANs(ctx context.Context, c VLANClaim) ([]ClaimedVLAN, error)
}

// VLANClaim is one claim.
type VLANClaim struct {
	// SwitchConfigUID and Generation name the generation that the VLANs and
	// their owners are of.
	SwitchConfigUID string
	Generation      int64
	VLANs           []VLANClaimItem
}

// VLANClaimItem is one VLAN to claim.
type VLANClaimItem struct {
	ID uint32
	// Owner is the owner of the VLAN's record, derived from its SwitchVLAN.
	Owner   string
	Members []api.SwitchCommandVLANMember
}

// ClaimedVLAN is one claimed VLAN.
type ClaimedVLAN struct {
	VLANID uint32 `json:"vlanID"`
	// Keys are the CONFIG_DB keys that the SwitchVLAN owns now.
	Keys []string `json:"keys"`
	// Added are those that it did not own before.
	Added []string `json:"added"`
}

// describeMembers lists members in a stable order.
func describeMembers(members []api.SwitchCommandVLANMember) string {
	if len(members) == 0 {
		return "no members"
	}
	out := make([]string, 0, len(members))
	for _, m := range sortedMembers(members) {
		out = append(out, m.InterfaceName+" "+m.TaggingMode)
	}
	return strings.Join(out, ", ")
}

func sortedMembers(members []api.SwitchCommandVLANMember) []api.SwitchCommandVLANMember {
	return slices.SortedFunc(slices.Values(members), func(a, b api.SwitchCommandVLANMember) int {
		return strings.Compare(a.InterfaceName, b.InterfaceName)
	})
}

// vlanClaimItems returns what a request claims under sc's generation: the
// named VLANs with the owners the generation gives them. It refuses a VLAN
// that the generation does not manage for a SwitchVLAN, manages for another
// one than the request names, or manages with other members.
func vlanClaimItems(sc *api.SwitchConfig, vlans []api.SwitchCommandVLAN) ([]VLANClaimItem, error) {
	requests, err := vlanRequests(&sc.Spec)
	if err != nil {
		return nil, fmt.Errorf("%w: the VLANs of generation %d cannot be derived: %w; nothing was recorded", switchcommand.ErrNotClaimable, sc.Generation, err)
	}
	owners := map[uint32]string{}
	for _, v := range sc.Spec.VLANs {
		if !vlanObserved(&sc.Spec, v.ID) {
			owners[v.ID] = v.OwnerID
		}
	}
	out := make([]VLANClaimItem, 0, len(vlans))
	for _, v := range vlans {
		if owners[v.VLANID] == "" {
			return nil, fmt.Errorf("%w: generation %d manages no VLAN %d for a SwitchVLAN; nothing was recorded. Set managementPolicy: Manage on its SwitchVLAN, wait until it is Ready and issue the claim again", switchcommand.ErrNotClaimable, sc.Generation, v.VLANID)
		}
		if owners[v.VLANID] != v.SwitchVLANUID {
			return nil, fmt.Errorf("%w: the claim is for the SwitchVLAN with the UID %s, but generation %d has VLAN %d for the one with the UID %s; nothing was recorded. If the SwitchVLAN was deleted and created again, check it and issue a new claim",
				switchcommand.ErrNotClaimable, v.SwitchVLANUID, sc.Generation, v.VLANID, owners[v.VLANID])
		}
		var members []api.SwitchCommandVLANMember
		for _, r := range requests {
			if r.VLANID == v.VLANID {
				for _, m := range r.Members {
					members = append(members, api.SwitchCommandVLANMember(m))
				}
			}
		}
		if !slices.Equal(sortedMembers(members), sortedMembers(v.Members)) {
			return nil, fmt.Errorf("%w: the claim names VLAN %d with %s, but generation %d has it with %s; nothing was recorded. Wait until the SwitchVLAN is Ready and issue the claim again",
				switchcommand.ErrNotClaimable, v.VLANID, describeMembers(v.Members), sc.Generation, describeMembers(members))
		}
		out = append(out, VLANClaimItem{ID: v.VLANID, Owner: swtypes.SwitchletVLANOwnerID(v.VLANID, owners[v.VLANID]), Members: v.Members})
	}
	return out, nil
}

// claimVLANs runs a ClaimVLANs request. The caller holds back transactions.
// As for a release, the generation is compared with kube-apiserver's current
// one first; the switch then checks that it is the applied one, and compares
// the members with CONFIG_DB when it writes the record.
func (s *Switchlet) claimVLANs(ctx context.Context, req *api.SwitchCommandRequest, out io.Writer) (note string, err error) {
	if s.cfg.Claimer == nil {
		return "", fmt.Errorf("%w: this switchlet cannot claim VLANs", switchcommand.ErrNotSupported)
	}
	sc := s.current()
	if sc == nil {
		return "", fmt.Errorf("%w: the switch sees no SwitchConfig %s/%s, so it cannot tell which SwitchVLAN a VLAN belongs to; nothing was recorded", switchcommand.ErrNotClaimable, s.cfg.Namespace, s.cfg.ObjectName)
	}
	if err := s.probe(ctx, sc); err != nil {
		return "", fmt.Errorf("%w: %w; nothing was recorded. Issue it again once the switch applied the current generation", switchcommand.ErrNotClaimable, err)
	}
	items, err := vlanClaimItems(sc, req.VLANs)
	if err != nil {
		return "", err
	}
	claimed, err := s.cfg.Claimer.ClaimVLANs(ctx, VLANClaim{SwitchConfigUID: string(sc.UID), Generation: sc.Generation, VLANs: items})
	if err != nil {
		return "", err
	}
	added := 0
	for _, v := range claimed {
		added += len(v.Added)
	}
	s.cfg.Logf("SwitchCommand %s claimed: %s; %d CONFIG_DB rows were not the operator's before", req.ID, describe(req), added)
	b, err := json.MarshalIndent(map[string]any{"claimed": claimed}, "", "  ")
	if err != nil {
		return "", err
	}
	if _, err := out.Write(append(b, '\n')); err != nil {
		return "", err
	}
	if added == 0 {
		return "the operator already owned these VLANs and all their members; nothing was changed", nil
	}
	return fmt.Sprintf("recorded %d CONFIG_DB rows of %d VLANs as the operator's; CONFIG_DB was not changed. reconcilePolicy Owned and deletionPolicy Delete of their SwitchVLANs apply to them from now on", added, len(claimed)), nil
}
