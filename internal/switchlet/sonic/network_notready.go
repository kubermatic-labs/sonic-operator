// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"maps"
	"strings"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// noteNotReady remembers the requests of the current transaction that were
// answered NOT_READY: nothing of them was written, so an entry that depends
// on one of them cannot be planned either.
func (m *SonicBackend) noteNotReady(ctx context.Context, requests []*swtypes.NetworkRequest, statuses []*swtypes.Status) {
	if !txn.IsWithin(ctx) {
		return
	}
	for i, st := range statuses {
		if st != nil && st.Code == swerrors.NOT_READY {
			m.txnNotReady = append(m.txnNotReady, requests[i])
		}
	}
}

// withNotReady returns db as it would be with the entries of the current
// transaction that were not ready, and their identities. It is for planning
// only: an entry that cannot be planned on db, but can be on the result,
// fails only because of them. Without such entries it returns no identities.
//
// Rows and fields are only added. An entry that would change an existing
// value, that has another owner, or that cannot be planned itself is left
// out, so that whatever depends on it keeps its own error.
func (m *SonicBackend) withNotReady(ctx context.Context, db vlanChangeDB, state *networkJournalState) (vlanChangeDB, []string) {
	if !txn.IsWithin(ctx) || len(m.txnNotReady) == 0 {
		return db, nil
	}
	after := maps.Clone(db)
	var added []string
	for _, r := range m.txnNotReady {
		identity, desired, err := m.planNotReady(after, state, r)
		// Every field that exists already must have the desired value.
		if err != nil || !networkSubset(desired, networkTarget(after, desired)) || networkSubset(after, desired) {
			continue
		}
		for key, fields := range desired {
			row := maps.Clone(after[key])
			if row == nil {
				row = map[string]string{}
			}
			maps.Copy(row, fields)
			after[key] = row
		}
		added = append(added, identity)
	}
	return after, added
}

// planNotReady returns the rows that an entry which was not ready writes.
func (m *SonicBackend) planNotReady(db vlanChangeDB, state *networkJournalState, r *swtypes.NetworkRequest) (string, vlanChangeDB, error) {
	if r.Kind == networkKindVLAN {
		p, err := decodeNetworkVLAN(r)
		if err != nil {
			return "", nil, err
		}
		if record := state.Records[p.identity]; record != nil && (record.OwnerID != r.OwnerID || record.Kind != r.Kind) {
			return "", nil, fmt.Errorf("%s has another owner", p.identity)
		}
		return p.identity, p.desired, newNetworkVLANMembers(db).check(p)
	}
	identity, err := networkIdentity(r)
	if err != nil {
		return "", nil, err
	}
	record := state.Records[identity]
	if record != nil && (record.OwnerID != r.OwnerID || record.Kind != r.Kind) {
		return "", nil, fmt.Errorf("%s has another owner", identity)
	}
	planner := m.planNetwork
	if planner == nil {
		planner = planNetworkResource
	}
	p, err := planner(bufferPlanningDB(db, record), r)
	if err != nil {
		return "", nil, err
	}
	if p == nil {
		return "", nil, fmt.Errorf("no network plan")
	}
	return identity, p.Desired, nil
}

// dependsNotReady is the error of an entry that cannot be planned, with
// err, only because the entries with the given identities were not ready.
func dependsNotReady(identities []string, err error) error {
	return networkNotReadyError{fmt.Errorf("not written, waits for entries that the switch was not ready for (%s): %w", strings.Join(identities, ", "), err)}
}
