// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// VLANBackend is the switchlet's side of VLAN ownership and of status.vlans.
// Both calls refuse while a transaction is in flight and unless generation
// of the SwitchConfig with uid is the one the switch applied last.
type VLANBackend interface {
	// AdoptVLANOwners changes the owner of the records of VLANs that the
	// switch wrote for this generation before it knew owners from the
	// VLAN's own key to the one in owners. It never touches CONFIG_DB.
	AdoptVLANOwners(ctx context.Context, uid string, generation int64, owners []VLANOwner) error
	// VLANMembers returns the members of the VLANs ids on the switch, one
	// item per VLAN.
	VLANMembers(ctx context.Context, uid string, generation int64, ids []uint32) ([]api.SwitchConfigVLANStatus, error)
}

// VLANOwner is the owner that a generation names for one VLAN.
type VLANOwner struct {
	ID    uint32
	Owner string
	// Delete is deletionPolicy Delete.
	Delete bool
}

// vlanStatusBudget bounds the size of status.vlans: with the largest spec
// (api.SwitchConfigSizeBudget) the object stays below the limit of etcd.
const vlanStatusBudget = 512 * 1024

// vlanPolicies returns the policies of the request for v. A missing policy
// is Additive and Orphan; Orphan is not sent.
func vlanPolicies(v *api.SwitchConfigVLAN) (api.VLANReconcilePolicy, api.VLANDeletionPolicy, error) {
	policy := api.VLANReconcilePolicyAdditive
	if v.ReconcilePolicy == api.SwitchConfigVLANReconcilePolicyOwned {
		policy = api.VLANReconcilePolicyOwned
	}
	if v.DeletionPolicy != api.VLANDeletionPolicyDelete {
		return policy, "", nil
	}
	if policy != api.VLANReconcilePolicyOwned {
		return "", "", fmt.Errorf("VLAN %d: deletionPolicy Delete needs reconcilePolicy Owned", v.ID)
	}
	return policy, api.VLANDeletionPolicyDelete, nil
}

// unsupportedVLANPolicies names the VLAN policies this switchlet does not
// know. Authoritative is one of them: it goes through its own RPC
// (ReconcileVLANAuthority), and the compiler leaves such a SwitchVLAN out.
func unsupportedVLANPolicies(spec *api.SwitchConfigSpec) []string {
	var out []string
	for _, v := range spec.VLANs {
		if p := v.ReconcilePolicy; p != "" && p != api.SwitchConfigVLANReconcilePolicyAdditive && p != api.SwitchConfigVLANReconcilePolicyOwned {
			out = append(out, fmt.Sprintf("vlans[%d].reconcilePolicy %q", v.ID, p))
		}
		if p := v.DeletionPolicy; p != "" && p != api.VLANDeletionPolicyOrphan && p != api.VLANDeletionPolicyDelete {
			out = append(out, fmt.Sprintf("vlans[%d].deletionPolicy %q", v.ID, p))
		}
	}
	return out
}

// addVLANs adds one VLAN entry per VLAN of spec that the generation manages.
//
// The owner is derived from the VLAN ID and the SwitchVLAN's UID, so that
// the record of one SwitchVLAN is never continued for another one with the
// same VLAN ID. Without the UID (a manager that predates it), the owner
// depends on the VLAN ID alone, as before.
func addVLANs(d *swtypes.SwitchConfigDelivery, spec *api.SwitchConfigSpec) error {
	vlans, err := vlanRequests(spec)
	if err != nil {
		return err
	}
	owners := map[uint32]string{}
	for _, v := range spec.VLANs {
		owners[v.ID] = swtypes.SwitchletVLANOwnerID(v.ID, v.OwnerID)
	}
	for _, v := range vlans {
		if vlanObserved(spec, v.VLANID) {
			if len(v.Members) > 0 {
				return fmt.Errorf("VLAN %d has the member %s, but spec.ownership only observes the VLAN", v.VLANID, v.Members[0].InterfaceName)
			}
			continue
		}
		if err := appendEntry(d, kindVLAN, strconv.FormatUint(uint64(v.VLANID), 10), owners[v.VLANID], v); err != nil {
			return err
		}
	}
	return nil
}

// heldVLANClaims returns the claims of VLANs that spec only observes but
// names an owner of: the SwitchVLAN exists and is not applied, so what the
// switch owns for it is kept, under its owner or the VLAN's own key.
func heldVLANClaims(spec *api.SwitchConfigSpec) []string {
	var out []string
	for _, v := range spec.VLANs {
		if v.OwnerID != "" && vlanObserved(spec, v.ID) {
			out = append(out, swtypes.ClaimID(kindVLAN, swtypes.SwitchletVLANOwnerID(v.ID, v.OwnerID)), swtypes.ClaimID(kindVLAN, swtypes.SwitchletVLANOwnerID(v.ID, "")))
		}
	}
	return out
}

// vlanClaimAliases returns the claims under the VLANs' own keys of the VLANs
// that spec names an owner of. A record that the switch wrote before it knew
// the owner has that claim until it is adopted: it is still wanted.
func vlanClaimAliases(spec *api.SwitchConfigSpec) []string {
	var out []string
	for _, v := range spec.VLANs {
		if v.OwnerID != "" {
			out = append(out, swtypes.ClaimID(kindVLAN, swtypes.SwitchletVLANOwnerID(v.ID, "")))
		}
	}
	return out
}

// syncVLANs does what follows once sc's generation is applied and reported:
// it adopts the records that an earlier switchlet wrote without the owner,
// and reports the members of the managed VLANs in status.vlans. after is the
// result of reporting the generation. A problem here is retried and never
// changes what was reported about the generation.
func (s *Switchlet) syncVLANs(ctx context.Context, sc *api.SwitchConfig, after time.Duration) time.Duration {
	if s.cfg.VLANs == nil || after == retryBackoff {
		return after
	}
	uid, gen := string(sc.UID), sc.Generation
	var owners []VLANOwner
	var ids []uint32
	for _, v := range vlansByID(&sc.Spec) {
		observed := vlanObserved(&sc.Spec, v.ID)
		if v.OwnerID != "" {
			owners = append(owners, VLANOwner{ID: v.ID, Owner: swtypes.SwitchletVLANOwnerID(v.ID, v.OwnerID), Delete: !observed && v.DeletionPolicy == api.VLANDeletionPolicyDelete})
		}
		if !observed {
			ids = append(ids, v.ID)
		}
	}
	if len(owners) > 0 {
		if err := s.cfg.VLANs.AdoptVLANOwners(ctx, uid, gen, owners); err != nil {
			s.cfg.Logf("generation %d: recording the owners of its VLANs: %v; trying again", gen, err)
			return retryBackoff
		}
	}
	report := &api.SwitchConfigVLANsStatus{Generation: gen}
	if len(ids) > 0 {
		items, err := s.cfg.VLANs.VLANMembers(ctx, uid, gen, ids)
		if err != nil {
			s.cfg.Logf("generation %d: reading the VLAN members: %v; trying again", gen, err)
			return retryBackoff
		}
		var omitted int
		if report.Items, omitted = boundVLANItems(items, vlanStatusBudget); omitted > 0 {
			s.cfg.Logf("generation %d: status.vlans leaves out %d VLANs with the most members to stay below %d bytes; ports that leave them stay held", gen, omitted, vlanStatusBudget)
		}
	}
	if equality.Semantic.DeepEqual(sc.Status.VLANs, report) {
		return after
	}
	// items is always named: a merge patch without it would keep the items of
	// an earlier generation under this one.
	patch := map[string]any{"generation": report.Generation, "items": report.Items}
	if err := patchStatus(ctx, s.clients, s.cfg.RequestTimeout, sc.Namespace, sc.Name, sc.UID, map[string]any{"vlans": patch}); err != nil {
		s.cfg.Logf("writing the VLAN members of generation %d: %v; trying again", gen, err)
		return retryBackoff
	}
	return after
}

// boundVLANItems returns the items that fit into budget bytes, in ascending
// order of the ID, and how many were left out: those with the most members,
// so that most VLANs stay reported.
func boundVLANItems(items []api.SwitchConfigVLANStatus, budget int) ([]api.SwitchConfigVLANStatus, int) {
	kept := slices.Clone(items)
	slices.SortStableFunc(kept, func(a, b api.SwitchConfigVLANStatus) int { return len(a.Members) - len(b.Members) })
	size, n := 0, 0
	for ; n < len(kept); n++ {
		b, err := json.Marshal(kept[n])
		if err != nil {
			break
		}
		if size += len(b) + 1; size > budget {
			break
		}
	}
	omitted := len(kept) - n
	kept = kept[:n]
	slices.SortFunc(kept, func(a, b api.SwitchConfigVLANStatus) int { return int(a.ID) - int(b.ID) })
	return kept, omitted
}
