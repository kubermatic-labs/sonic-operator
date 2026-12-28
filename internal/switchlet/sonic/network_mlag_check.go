// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// CheckMLAG reports whether an MLAG request could be written now: the
// refusals of EnsureNetworkResource that depend on what the switch has
// (another owner, changed or removed fields) and the write preflight
// (consumers, port channels, local address, reachability). It reads only; no
// journal record is made and nothing is claimed.
//
// The returned reason is one of the api.SwitchConfigMLAGReason constants. An
// error means that the check could not run, which says nothing about the
// request.
func (m *SonicBackend) CheckMLAG(ctx context.Context, r *swtypes.NetworkRequest) (reason, message string, err error) {
	if r == nil || r.Kind != "MLAG" {
		return "", "", errors.New("expected an MLAG request")
	}
	if err := swtypes.ValidateNetworkRequest(r, true); err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(withHostUnits(withContainerAccess(ctx, m.containers), m.hostUnits), 15*time.Second)
	defer cancel()
	// The locks are taken in the order of every writer (see networkResource).
	if err := m.lockConfigMutex(ctx); err != nil {
		return "", "", fmt.Errorf("the switch is busy: %w", err)
	}
	defer m.configMutex.Unlock()
	state := &networkJournalState{Records: map[string]*networkRecord{}}
	if m.networkJournalDir != "" {
		journal, err := m.lockNetworkJournal(ctx)
		if err != nil {
			return "", "", fmt.Errorf("the switch is busy: %w", err)
		}
		defer journal.close()
		if state, err = loadNetworkJournal(journal); err != nil {
			return "", "", err
		}
	}
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return "", "", err
	}
	p, err := planNetworkMLAG(db, r)
	if err != nil {
		return "", "", err
	}
	for _, record := range state.Records {
		if record.Pending != nil {
			return "", "", errors.New("a network operation of the switch is pending")
		}
	}
	if conflict := mlagConflict(db, state, p, r); conflict != "" {
		return api.SwitchConfigMLAGReasonConflict, conflict, nil
	}
	var s mlagSpec
	if err := mlagJSON(r.Spec, &s, true); err != nil {
		return "", "", err
	}
	if err := mlagNativeSupport(ctx); err != nil {
		return api.SwitchConfigMLAGReasonConsumer, err.Error(), nil
	}
	if err := mlagDependencies(db, s); err != nil {
		return api.SwitchConfigMLAGReasonDependency, err.Error(), nil
	}
	if err := mlagReachability(ctx, db, s); err != nil {
		return api.SwitchConfigMLAGReasonUnreachable, err.Error(), nil
	}
	return api.SwitchConfigMLAGReasonEligible, "iccpd and mclagsyncd run, the port channels and the local address exist, and the peer address is reachable", nil
}

// mlagConflict says why EnsureNetworkResource would refuse p for what the
// switch already has, or "". The switchlet only ever adds MLAG configuration: it
// changes no value and removes no field. MLAG has none of the exceptions
// networkResource makes for other kinds.
func mlagConflict(db vlanChangeDB, state *networkJournalState, p *networkPlan, r *swtypes.NetworkRequest) string {
	const manual = "; the switchlet never changes or removes MLAG configuration. Set the SwitchMLAG back to what the switch has, or remove the switch's MLAG configuration by hand or by reprovisioning"
	record := state.Records[p.Identity]
	if record != nil && (record.Kind != r.Kind || record.OwnerID != r.OwnerID) {
		return "the switch's MLAG domain is recorded for another owner" + manual
	}
	for identity, other := range state.Records {
		if identity == p.Identity {
			continue
		}
		for key, fields := range p.Desired {
			for field := range fields {
				if _, ok := other.Fields[key][field]; ok {
					return fmt.Sprintf("%s field %s belongs to %s", key, field, identity) + manual
				}
			}
		}
	}
	if record != nil {
		for _, key := range slices.Sorted(maps.Keys(record.Fields)) {
			for _, field := range slices.Sorted(maps.Keys(record.Fields[key])) {
				if _, ok := p.Desired[key][field]; !ok {
					return fmt.Sprintf("the switch has %s, which this section does not", key) + manual
				}
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(p.Desired)) {
		for _, field := range slices.Sorted(maps.Keys(p.Desired[key])) {
			if old, ok := db[key][field]; ok && old != p.Desired[key][field] {
				return fmt.Sprintf("the switch has %s %s=%s, this section wants %s", key, field, old, p.Desired[key][field]) + manual
			}
		}
	}
	return ""
}
