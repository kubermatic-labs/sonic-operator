// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

func vlanAuthorityResult(db vlanChangeDB, id uint32, r *vlanAuthorityRecord) *agent.VLANAuthorityResult {
	result := &agent.VLANAuthorityResult{VLAN: vlanChangeView(db, id), Digest: vlanAuthorityDigest(db, id), OwnershipKnown: true}
	if r == nil {
		return result
	}
	result.OwnerID = r.OwnerID
	expected := r.Confirmed
	if r.Pending != nil {
		expected = r.Pending.After
	}
	result.RuntimeVerified = db != nil && expected != nil && reflect.DeepEqual(vlanChangeTarget(db, id), expected) && vlanAuthoritySafe(db, id, expected) == nil
	result.PersistenceVerified = result.RuntimeVerified && r.Pending == nil && vlanAuthorityHash(db) == r.Fingerprint
	return result
}

// Recovery always completes the recorded request, never the new caller's target.
// An uncertain CAS reply remains pending. A definite CAS rejection is safe to
// abandon, allowing a fresh snapshot/reapproval rather than a permanent wedge.
//
//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (m *SonicAgent) recoverVLANAuthority(ctx context.Context, j *vlanAuthorityJournal, r *vlanAuthorityRecord, db vlanChangeDB, raw string) (*agent.VLANAuthorityResult, *agent.Status) {
	p := r.Pending
	runtimeVerified := false
	fail := func(code uint32, message string) (*agent.VLANAuthorityResult, *agent.Status) {
		result := vlanAuthorityResult(db, r.VLANID, r)
		result.RuntimeVerified = result.RuntimeVerified && runtimeVerified
		result.PersistenceVerified = false
		return result, agenterrors.NewErrorStatus(code, message)
	}
	fingerprint := vlanAuthorityHash(db)
	pre := fingerprint == p.PreHash && reflect.DeepEqual(vlanChangeTarget(db, r.VLANID), p.Before)
	post := fingerprint == p.PostHash && reflect.DeepEqual(vlanChangeTarget(db, r.VLANID), p.After)
	intermediate := p.Intermediate != nil && fingerprint == p.IntermediateHash && reflect.DeepEqual(vlanChangeTarget(db, r.VLANID), p.Intermediate)
	if !pre && !post && !intermediate {
		return fail(agenterrors.ALREADY_EXISTS, "pending VLAN operation matches neither pre, intermediate nor post snapshot; deliberate recovery required")
	}
	if err := vlanAuthoritySafe(db, r.VLANID, p.After); err != nil {
		return fail(agenterrors.ALREADY_EXISTS, "pending operation unsafe: "+err.Error())
	}
	// Upgrade persisted v1 pending mode changes only from their exact pre-state.
	// An old post-state may already be broken: verify it, never blindly replay it.
	if pre && p.Intermediate == nil {
		if target := vlanAuthorityIntermediate(p.Before, p.After); target != nil {
			p.Intermediate = target
			p.IntermediateHash = vlanAuthorityHash(vlanAuthorityReplaceTarget(db, p.Before, target))
			if err := j.store(r); err != nil {
				return fail(agenterrors.SERVER_ERROR, "pending migration journal uncertain; retry")
			}
		}
	}
	if pre && !post {
		if err := vlanAuthoritySafe(db, r.VLANID, p.Before); err != nil {
			return fail(agenterrors.ALREADY_EXISTS, "pending current state unsafe: "+err.Error())
		}
		m.configDirty = true
		target := p.After
		if p.Intermediate != nil {
			target = p.Intermediate
		}
		applied, err := m.casVLANChange(ctx, raw, p.Before, target)
		if err != nil {
			return fail(agenterrors.SERVER_ERROR, "VLAN apply outcome uncertain; retry pending operation")
		}
		if !applied {
			if r.Confirmed == nil {
				err = j.remove(r.VLANID)
			} else {
				r.Pending = nil
				err = j.store(r)
			}
			if err != nil {
				r.Pending = p
				return fail(agenterrors.SERVER_ERROR, "CAS rejected; pending journal cleanup uncertain, retry")
			}
			result := vlanAuthorityResult(db, r.VLANID, r)
			if r.Confirmed == nil {
				result.OwnerID = ""
			}
			result.RuntimeVerified, result.PersistenceVerified = false, false
			return result, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, "CONFIG_DB changed before atomic apply; refresh snapshot and retry")
		}
	}
	var err error
	db, raw, err = m.vlanChangeSnapshot(ctx)
	if err != nil {
		return fail(agenterrors.SERVER_ERROR, "post-apply observation failed; persistence pending")
	}
	if p.Intermediate != nil && vlanAuthorityHash(db) == p.IntermediateHash && reflect.DeepEqual(vlanChangeTarget(db, r.VLANID), p.Intermediate) {
		if err := m.waitVLANAuthorityRuntime(ctx, r.VLANID, p.Intermediate); err != nil {
			return fail(agenterrors.SERVER_ERROR, "member removal convergence pending; retry: "+err.Error())
		}
		// Use the complete intermediate observation as CAS expectation. Never
		// refresh the expected raw snapshot around an unrelated concurrent write.
		m.configDirty = true
		applied, err := m.casVLANChange(ctx, raw, p.Intermediate, p.After)
		if err != nil {
			return fail(agenterrors.SERVER_ERROR, "VLAN add outcome uncertain; retry pending operation")
		}
		if !applied {
			// Removal already happened. Retain all proof and block other saves.
			return fail(agenterrors.ALREADY_EXISTS, "CONFIG_DB changed before staged add; pending operation requires deliberate recovery")
		}
		db, _, err = m.vlanChangeSnapshot(ctx)
		if err != nil {
			return fail(agenterrors.SERVER_ERROR, "post-add observation failed; persistence pending")
		}
	}
	if vlanAuthorityHash(db) != p.PostHash {
		return fail(agenterrors.ALREADY_EXISTS, "configuration changed after apply; pending operation requires deliberate recovery")
	}
	if err := m.waitVLANAuthorityRuntime(ctx, r.VLANID, p.After); err != nil {
		return fail(agenterrors.SERVER_ERROR, "APPL_DB convergence pending; not persisted: "+err.Error())
	}
	runtimeVerified = true
	// Runtime waits allow other CONFIG_DB writers to run. Recheck the full
	// fingerprint before saving, not only after persistence has already happened.
	db, _, err = m.vlanChangeSnapshot(ctx)
	if err != nil || vlanAuthorityHash(db) != p.PostHash {
		return fail(agenterrors.ALREADY_EXISTS, "configuration changed while waiting for APPL_DB; pending operation requires deliberate recovery")
	}
	// Even an exact recovered post-state does not prove an earlier save succeeded.
	m.configDirty = true
	if ctx.Err() != nil {
		return fail(agenterrors.SERVER_ERROR, "persistence pending; request canceled")
	}
	if s := m.saveConfigLocked(ctx); s != nil && s.Code != 0 {
		return fail(s.Code, "persistence pending; save outcome uncertain, retry")
	}
	if ctx.Err() != nil {
		return fail(agenterrors.SERVER_ERROR, "persistence pending; canceled after save")
	}
	db, _, err = m.vlanChangeSnapshot(ctx)
	if err != nil {
		return fail(agenterrors.SERVER_ERROR, "post-save observation failed; persistence pending")
	}
	if vlanAuthorityHash(db) != p.PostHash {
		return fail(agenterrors.ALREADY_EXISTS, "configuration changed during save; pending operation requires deliberate recovery")
	}
	runtimeVerified = false
	if err := m.waitVLANAuthorityRuntime(ctx, r.VLANID, p.After); err != nil {
		return fail(agenterrors.SERVER_ERROR, "post-save APPL_DB convergence pending; retry: "+err.Error())
	}
	runtimeVerified = true
	db, _, err = m.vlanChangeSnapshot(ctx)
	if err != nil || vlanAuthorityHash(db) != p.PostHash {
		return fail(agenterrors.ALREADY_EXISTS, "configuration changed before completion; pending operation requires deliberate recovery")
	}
	oldConfirmed, oldFingerprint := r.Confirmed, r.Fingerprint
	r.Confirmed, r.Fingerprint, r.Pending = p.After, p.PostHash, nil
	if err := j.store(r); err != nil {
		r.Confirmed, r.Fingerprint, r.Pending = oldConfirmed, oldFingerprint, p
		return fail(agenterrors.SERVER_ERROR, "save acknowledged but completion journal uncertain; retry")
	}
	m.configDirty = false
	return vlanAuthorityResult(db, r.VLANID, r), nil
}

func (j *vlanAuthorityJournal) checkPending(id uint32) error {
	return j.checkPendingMode(id, false)
}
func (j *vlanAuthorityJournal) checkPendingMode(id uint32, allowRecovery bool) error {
	d, err := j.root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	files, err := d.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") || f.Name() == vlanAuthorityFile(id) {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(f.Name(), "vlan-"), ".json"), 10, 32)
		if err != nil || vlanAuthorityFile(uint32(n)) != f.Name() {
			return fmt.Errorf("unrecognized journal record; inspect before writes")
		}
		r, err := j.load(uint32(n))
		if err != nil {
			return err
		}
		if r == nil {
			return fmt.Errorf("journal changed while locked")
		}
		if r.Pending != nil && !allowRecovery {
			return fmt.Errorf("%w: Vlan%d has pending persistence; reconcile its owner first", artifactstate.ErrForeignPending, n)
		}
	}
	return nil
}

// lockOrdinaryConfig checks only the filesystem journal, not full CONFIG_DB.
// Hold both locks through mutation, save and any existing setter rollback.
// It blocks on all pending work but allows confirmed ownership on unrelated
// configuration.
func (m *SonicAgent) lockOrdinaryConfig(ctx context.Context) (func(), *agent.Status) {
	for !m.configMutex.TryLock() {
		if err := txn.Backoff(ctx, 5*time.Millisecond); err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
	}
	if err := ctx.Err(); err != nil {
		m.configMutex.Unlock()
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	if m.journalDir == "" {
		breakoutUnlock, err := m.guardBreakoutWrites(ctx)
		if err != nil {
			m.configMutex.Unlock()
			return nil, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, err.Error())
		}
		return func() { breakoutUnlock(); m.configMutex.Unlock() }, nil
	}
	j, err := m.lockVLANAuthorityJournal(ctx)
	if err != nil {
		m.configMutex.Unlock()
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	unlock := func() { j.close(); m.configMutex.Unlock() }
	if err := j.checkPending(0); err != nil {
		unlock()
		return nil, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, err.Error())
	}
	breakoutUnlock, err := m.guardBreakoutWrites(ctx)
	if err != nil {
		unlock()
		return nil, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, err.Error())
	}
	return func() { breakoutUnlock(); unlock() }, nil
}
