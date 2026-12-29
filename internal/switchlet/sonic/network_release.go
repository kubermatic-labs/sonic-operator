// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// ErrReleaseRefused marks a release of network claims that the switch
// refused; nothing was changed.
var ErrReleaseRefused = errors.New("release refused")

// NetworkKindDeleted reports whether the switch deletes the owned
// configuration of kind when a generation drops its claim.
func NetworkKindDeleted(kind string) bool { return NetworkDeleteRank(kind) < len(networkDeleteOrder) }

// NetworkClaimKeys returns the claims ("<kind>/<owner>") of every record in
// the network journal, each with the CONFIG_DB keys its records cover,
// sorted. It returns no field and no value.
func (m *SonicBackend) NetworkClaimKeys(ctx context.Context) (map[string][]string, error) {
	locks, unlock, err := (&networkGroup{m: m}).lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := loadNetworkJournal(locks.network)
	if err != nil {
		return nil, err
	}
	return claimKeys(state), nil
}

func claimKeys(state *networkJournalState) map[string][]string {
	out := map[string][]string{}
	for _, r := range state.Records {
		claim := swtypes.ClaimID(r.Kind, r.OwnerID)
		out[claim] = append(out[claim], slices.Collect(maps.Keys(r.Fields))...)
	}
	for claim, keys := range out {
		slices.Sort(keys)
		out[claim] = slices.Compact(keys)
	}
	return out
}

// ReleaseNetworkClaims drops the records of claims from the network journal,
// all of them or none, and returns the CONFIG_DB keys they covered. It never
// reads or writes CONFIG_DB: the configuration stays and is foreign from
// then on. A claim without a record is skipped. It must run outside a
// transaction, while none can start.
//
// It refuses (ErrReleaseRefused) while another operation is unfinished, and
// when a record that stays needs one that would go: the write paths of ACL
// bindings and EVPN look up the records of the objects they build on.
func (m *SonicBackend) ReleaseNetworkClaims(ctx context.Context, claims []string) (map[string][]string, error) {
	g := &networkGroup{m: m}
	locks, unlock, err := g.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := m.checkTransactionGuard(ctx); err != nil {
		return nil, err
	}
	if err := g.checkOtherWriters(ctx, locks); err != nil {
		return nil, fmt.Errorf("%w: %w; finish it first", ErrReleaseRefused, err)
	}
	state, err := loadNetworkJournal(locks.network)
	if err != nil {
		return nil, err
	}
	for identity, r := range state.Records {
		if r.Pending != nil {
			return nil, fmt.Errorf("%w: network operation %s is pending; finish it first", ErrReleaseRefused, identity)
		}
	}
	keys := claimKeys(state)
	released := map[string][]string{}
	kept := maps.Clone(state.Records)
	for identity, r := range state.Records {
		if claim := swtypes.ClaimID(r.Kind, r.OwnerID); slices.Contains(claims, claim) {
			released[claim] = keys[claim]
			delete(kept, identity)
		}
	}
	if len(released) == 0 {
		return released, nil
	}
	for _, identity := range slices.Sorted(maps.Keys(state.Records)) {
		if kept[identity] != nil {
			continue
		}
		if by := recordNeededBy(identity, kept); by != "" {
			return nil, fmt.Errorf("%w: %s is still needed by %s, which the switch also holds; release that claim as well, or keep both",
				ErrReleaseRefused, swtypes.ClaimID(state.Records[identity].Kind, state.Records[identity].OwnerID), by)
		}
	}
	state.Records = kept
	if err := storeNetworkJournal(locks.network, state); err != nil {
		return nil, fmt.Errorf("network journal update: %w", err)
	}
	return released, nil
}

// recordNeededBy returns the claim of a record in kept whose write path
// needs the record identity, or "":
//   - an ACL binding needs the record of its policy;
//   - an EVPN peer needs the BGP peer's and the global EVPN record;
//   - the global EVPN record needs those of its L2VNI mappings.
func recordNeededBy(identity string, kept map[string]*networkRecord) string {
	kind, target, _ := strings.Cut(identity, "|")
	for _, id := range slices.Sorted(maps.Keys(kept)) {
		r := kept[id]
		needed := false
		switch kind {
		case "ACLPolicy":
			needed = id == "ACLBinding|"+target
		case "BGPPeer":
			needed = id == "EVPNPeer|"+target
		case "EVPN":
			needed = r.Kind == "EVPNPeer"
		case "VLANVNI":
			needed = r.Kind == "EVPN" && len(r.EVPNMappings) > 0
		}
		if needed {
			return swtypes.ClaimID(r.Kind, r.OwnerID)
		}
	}
	return ""
}
