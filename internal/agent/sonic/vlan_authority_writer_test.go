// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"reflect"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// Authoritative VLANs were removed together with push delivery. These are the
// functions that wrote their journal, as the last release had them: the tests
// create the records with them that recoverVLANAuthority, and the checks of
// every other writer, still have to handle on a switch that has such records.

func (m *SonicAgent) GetVLANAuthority(ctx context.Context, id uint32) (*agent.VLANAuthorityResult, *agent.Status) {
	if id < 1 || id > 4094 {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, "VLAN ID must be between 1 and 4094")
	}
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	var r *vlanAuthorityRecord
	if m.journalDir != "" {
		j, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
		defer j.close()
		r, err = j.load(id)
		if err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
	}
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	result := m.observedVLANAuthorityResult(ctx, db, id, r)
	result.OwnershipKnown = m.journalDir != ""
	return result, nil
}

//nolint:gocyclo // One guarded sequence: journals, ownership, adoption, write, confirmation.
func (m *SonicAgent) ReconcileVLANAuthority(ctx context.Context, request *agent.VLANAuthorityRequest) (*agent.VLANAuthorityResult, *agent.Status) {
	if err := validateVLANAuthority(request); err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
	}
	// Never retain a caller-owned slice in a durable operation.
	r := *request
	v := *r.VLAN
	v.Members = append([]agent.VLANMember(nil), v.Members...)
	r.VLAN = &v
	id := v.ID
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	j, err := m.lockVLANAuthorityJournal(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	defer j.close()
	record, err := j.load(id)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	if record != nil && record.Pending != nil {
		ctx = context.WithValue(ctx, artifactRecoveryKey{}, true)
	}
	if record == nil {
		if err := m.releaseNetworkVLANRecord(ctx, id, r.OwnerID); err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, err.Error())
		}
	}
	breakoutUnlock, err := m.guardBreakoutWrites(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, err.Error())
	}
	defer breakoutUnlock()
	db, raw, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	fail := func(code uint32, message string) (*agent.VLANAuthorityResult, *agent.Status) {
		return m.observedVLANAuthorityResult(ctx, db, id, record), agenterrors.NewErrorStatus(code, message)
	}
	if record != nil && record.OwnerID != r.OwnerID {
		return fail(agenterrors.ALREADY_EXISTS, "VLAN is owned by a different CR UID; ownership cannot transfer")
	}
	if record != nil && record.Pending != nil {
		changed := !reflect.DeepEqual(vlanAuthorityDesired(&r), record.Pending.After)
		result, status := m.recoverVLANAuthority(ctx, j, record, db, raw)
		if status == nil && changed {
			return result, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, "previous pending operation recovered; new desired configuration pending, retry reconcile")
		}
		return result, status
	}
	// Whole-DB persistence must not advance around another VLAN's unresolved
	// write. Otherwise our save could invalidate its pending pre/post proof.
	if err := j.checkPending(id); err != nil {
		return fail(agenterrors.ALREADY_EXISTS, err.Error())
	}
	if r.Delete && record == nil {
		return fail(agenterrors.ALREADY_EXISTS, "deletion requires existing ownership by this CR UID")
	}
	before, after := vlanChangeTarget(db, id), vlanAuthorityDesired(&r)
	if err := vlanAuthoritySafe(db, id, before); err != nil {
		return fail(agenterrors.BAD_REQUEST, err.Error())
	}
	if err := vlanAuthoritySafe(db, id, after); err != nil {
		return fail(agenterrors.BAD_REQUEST, err.Error())
	}
	if record == nil && len(before) != 0 && r.AdoptionDigest != vlanAuthorityDigest(db, id) {
		return fail(agenterrors.ALREADY_EXISTS, "existing VLAN takeover requires adoptionDigest matching the current snapshot digest")
	}
	if record != nil && reflect.DeepEqual(before, after) && reflect.DeepEqual(record.Confirmed, after) && record.Fingerprint == vlanAuthorityHash(db) {
		result := m.observedVLANAuthorityResult(ctx, db, id, record)
		if !result.RuntimeVerified {
			return result, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, "CONFIG_DB unchanged but APPL_DB not verified; inspect runtime convergence")
		}
		return result, nil
	}
	if record == nil {
		record = &vlanAuthorityRecord{Version: 1, VLANID: id, OwnerID: r.OwnerID}
	}
	// Derive the post fingerprint without persisting or exposing the raw DB.
	post := vlanAuthorityReplaceTarget(db, before, after)
	record.Pending = &vlanAuthorityPending{Request: r, Before: before, After: after, PreHash: vlanAuthorityHash(db), PostHash: vlanAuthorityHash(post)}
	if intermediate := vlanAuthorityIntermediate(before, after); intermediate != nil {
		record.Pending.Intermediate = intermediate
		record.Pending.IntermediateHash = vlanAuthorityHash(vlanAuthorityReplaceTarget(db, before, intermediate))
	}
	if err := j.store(record); err != nil {
		return fail(agenterrors.SERVER_ERROR, "pending journal write failed; retry: "+err.Error())
	}
	return m.recoverVLANAuthority(ctx, j, record, db, raw)
}

// Release is an orphan operation: exact owner only, no CONFIG_DB mutation/save.
// Missing ownership is not guessed to belong to the caller.
func (m *SonicAgent) ReleaseVLANAuthority(ctx context.Context, id uint32, owner string) *agent.Status {
	if id < 1 || id > 4094 || owner == "" || len(owner) > 256 {
		return agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, "valid VLAN ID and exact owner UID required")
	}
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	j, err := m.lockVLANAuthorityJournal(ctx)
	if err != nil {
		return agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	defer j.close()
	r, err := j.load(id)
	if err != nil {
		return agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	if r == nil || r.OwnerID != owner {
		return agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, "release requires exact existing owner UID")
	}
	if r.Pending != nil {
		return agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, "cannot release ownership with pending persistence; recover first")
	}
	if err := j.remove(id); err != nil {
		return agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, "release journal durability uncertain; inspect ownership before retry")
	}
	return nil
}

// releaseNetworkVLANRecord refuses authoritative ownership of a VLAN that
// another SwitchVLAN, delivered through a SwitchConfig, owns. A record of the
// same owner is released: its reconcilePolicy changed. The caller holds
// configMutex and the VLAN authority journal, so no such write can start.
func (m *SonicAgent) releaseNetworkVLANRecord(ctx context.Context, id uint32, ownerID string) error {
	if m.networkJournalDir == "" {
		return nil
	}
	j, err := m.lockNetworkJournal(ctx)
	if err != nil {
		return err
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		return err
	}
	identity := fmt.Sprintf("VLAN|%d", id)
	r := state.Records[identity]
	if r == nil {
		return nil
	}
	if r.OwnerID != ownerID {
		return fmt.Errorf("the VLAN is managed by a SwitchVLAN delivered through a SwitchConfig (owner %s); delete that SwitchVLAN, which leaves the VLAN on the switch, before taking authoritative ownership", r.OwnerID)
	}
	if err := m.checkTransactionGuard(ctx); err != nil {
		return err
	}
	delete(state.Records, identity)
	return storeNetworkJournal(j, state)
}

// A CONFIG_DB match alone is not proof that vlanmgr consumed the operation.
// Reads and known no-ops observe once; mutating recovery uses the bounded wait.
func (m *SonicAgent) observedVLANAuthorityResult(ctx context.Context, db vlanChangeDB, id uint32, r *vlanAuthorityRecord) *agent.VLANAuthorityResult {
	result := vlanAuthorityResult(db, id, r)
	if result.RuntimeVerified {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if m.checkVLANAuthorityRuntime(ctx, id, vlanChangeTarget(db, id)) != nil {
			result.RuntimeVerified, result.PersistenceVerified = false, false
		}
	}
	return result
}
