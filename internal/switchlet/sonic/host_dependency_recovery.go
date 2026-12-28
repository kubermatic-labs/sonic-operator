// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

// Legacy dual-pending states are serialized by the complete writer lock set.
// Only one already-recorded dependency may finish, with its existing fingerprint,
// safety and activation checks. New desired work never receives this permit.
func (m *SonicBackend) recoverHostDependencies(ctx context.Context) error {
	if e := host.CheckPending(m.hostJournalDir); e == nil {
		return nil
	} else if !errors.Is(e, host.ErrConflict) {
		return e
	}
	return m.withHostWriterLocks(ctx, func(network *vlanAuthorityJournal) error {
		if err := artifactstate.CheckRecovery(m.artifactStateDir); err != nil {
			return err
		}
		// A record of an earlier release cannot be finished any more. An unfinished
		// one next to the pending host transaction is a conflict.
		if err := m.checkLegacyRecords(); err != nil {
			if errors.Is(err, artifactstate.ErrForeignPending) {
				return fmt.Errorf("%w: %w", host.ErrConflict, err)
			}
			return fmt.Errorf("%w: %w", host.ErrStorage, err)
		}
		if network == nil {
			return nil
		}
		state, err := loadNetworkJournal(network)
		if err != nil {
			return host.ErrStorage
		}
		var identity string
		var pending *networkRecord
		for id, r := range state.Records {
			if r.Pending == nil {
				continue
			}
			if pending != nil {
				return host.ErrConflict
			}
			identity, pending = id, r
		}
		if pending == nil {
			return nil
		}
		snapshot := m.hostRecoverySnapshot
		if snapshot == nil {
			snapshot = m.NewHostNative().Snapshot
		}
		current, e := snapshot(ctx)
		if e != nil {
			return host.ErrNative
		}
		unlock, e := host.DeferForRecordedRecovery(ctx, m.hostJournalDir, current)
		if e != nil {
			return e
		}
		defer unlock()
		db, raw, e := m.vlanChangeSnapshot(ctx)
		if e != nil {
			return host.ErrNative
		}
		recoveryCtx := context.WithValue(context.WithValue(ctx, hostCASKey{}, true), artifactRecoveryKey{}, true)
		if _, st := m.finishRecordedNetwork(recoveryCtx, network, state, identity, pending, db, raw); st != nil && st.Code != 0 {
			return host.ErrConflict
		}
		return nil
	})
}
