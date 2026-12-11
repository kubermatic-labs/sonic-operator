// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// NetworkTableGroup is the transaction table group of the network kinds
// written through EnsureNetworkResource.
const NetworkTableGroup = "network"

// SetTransactionGuard installs the transaction engine's write guard. While a
// transaction is in flight, network writes and the writers that guard on
// them (VLAN, breakout) outside the transaction are refused, so that a
// rollback cannot undo them or be undone by them. Startup only.
func (m *SonicAgent) SetTransactionGuard(guard func(context.Context) error) {
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	m.transactionGuard = guard
}

func (m *SonicAgent) checkTransactionGuard(ctx context.Context) error {
	if m.transactionGuard == nil {
		return nil
	}
	return m.transactionGuard(ctx)
}

// NetworkTransactionGroup returns the table group driver for the network
// kinds. It requires the network journal.
func (m *SonicAgent) NetworkTransactionGroup() (txn.Group, error) {
	if m.networkJournalDir == "" {
		return nil, fmt.Errorf("the network transaction group requires --network-journal-dir")
	}
	return &networkGroup{m: m}, nil
}

type networkGroup struct{ m *SonicAgent }

// networkSnapshot is the restore point of the network table group: the whole
// CONFIG_DB and the network journal. Restore uses the journal to find the
// fields the transaction wrote and puts only those back.
type networkSnapshot struct {
	Version int                  `json:"version"`
	DB      vlanChangeDB         `json:"db"`
	Journal *networkJournalState `json:"journal"`
}

func (g *networkGroup) Name() string { return NetworkTableGroup }

// Deadline: network writes are CONFIG_DB writes; the default deadline applies.
func (g *networkGroup) Deadline() time.Duration { return 0 }

// lock takes configMutex and the cooperating journal locks in the order every
// writer uses, and returns the locked network journal.
func (g *networkGroup) lock(ctx context.Context) (*vlanAuthorityJournal, func(), error) {
	m := g.m
	for !m.configMutex.TryLock() {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	var closers []func()
	unlock := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
		m.configMutex.Unlock()
	}
	if m.journalDir != "" {
		j, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			unlock()
			return nil, nil, err
		}
		closers = append(closers, j.close)
	}
	if m.breakoutJournalDir != "" {
		j, err := m.lockBreakoutJournal(ctx)
		if err != nil {
			unlock()
			return nil, nil, err
		}
		closers = append(closers, j.close)
	}
	j, err := m.lockNetworkJournal(ctx)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	closers = append(closers, j.close)
	return j, unlock, nil
}

func (g *networkGroup) Snapshot(ctx context.Context) ([]byte, error) {
	j, unlock, err := g.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := loadNetworkJournal(j)
	if err != nil {
		return nil, err
	}
	for identity, r := range state.Records {
		if r.Pending != nil {
			return nil, fmt.Errorf("network operation %s is pending; complete it before a transaction", identity)
		}
	}
	db, _, err := g.m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(networkSnapshot{Version: 1, DB: db, Journal: state})
}

func (g *networkGroup) Persist(ctx context.Context) error {
	_, unlock, err := g.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	g.m.configDirty = true
	if st := g.m.saveConfigLocked(ctx); st != nil && st.Code != 0 {
		return fmt.Errorf("config save: %s", st.Message)
	}
	g.m.configDirty = false
	return nil
}

// networkFieldSet is a set of CONFIG_DB key/field pairs.
type networkFieldSet map[string]map[string]bool

func (s networkFieldSet) add(db vlanChangeDB) {
	for key, fields := range db {
		if s[key] == nil {
			s[key] = map[string]bool{}
		}
		for field := range fields {
			s[key][field] = true
		}
	}
}

func (s networkFieldSet) addRecord(r *networkRecord) {
	if r == nil {
		return
	}
	s.add(r.Fields)
	s.add(r.Owned)
	if r.Pending != nil {
		s.add(r.Pending.After)
		s.add(r.Pending.Owned)
		s.add(r.Pending.Before)
	}
}

// restrict returns the values of db for the fields in s.
func (s networkFieldSet) restrict(db vlanChangeDB) vlanChangeDB {
	out := vlanChangeDB{}
	for key, fields := range s {
		for field := range fields {
			if value, ok := db[key][field]; ok {
				if out[key] == nil {
					out[key] = map[string]string{}
				}
				out[key][field] = value
			}
		}
	}
	return out
}

// touchedNetworkFields returns the fields of every journal record that differs
// between the snapshot and now: the fields the transaction wrote or claimed.
func touchedNetworkFields(before, after *networkJournalState) networkFieldSet {
	set := networkFieldSet{}
	identities := map[string]bool{}
	for id := range before.Records {
		identities[id] = true
	}
	for id := range after.Records {
		identities[id] = true
	}
	for id := range identities {
		b, a := before.Records[id], after.Records[id]
		if reflect.DeepEqual(b, a) {
			continue
		}
		set.addRecord(b)
		set.addRecord(a)
	}
	return set
}

// Restore puts back the CONFIG_DB fields that the transaction's network
// journal records cover and the network journal itself, then saves the
// configuration. Fields outside those records, including foreign ones and
// those of other writers, are not touched.
func (g *networkGroup) Restore(ctx context.Context, data []byte) error {
	var snap networkSnapshot
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&snap); err != nil || snap.Version != 1 || snap.Journal == nil || snap.Journal.Records == nil {
		return fmt.Errorf("invalid network snapshot")
	}
	m := g.m
	ctx = context.WithValue(ctx, artifactRecoveryKey{}, true)
	j, unlock, err := g.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := loadNetworkJournal(j)
	if err != nil {
		return err
	}
	touched := touchedNetworkFields(snap.Journal, current)
	db, raw, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	from, to := touched.restrict(db), touched.restrict(snap.DB)
	if !reflect.DeepEqual(from, to) {
		m.configDirty = true
		applied, err := m.casVLANChange(ctx, raw, from, to)
		if err != nil {
			return fmt.Errorf("network restore write outcome uncertain: %w", err)
		}
		if !applied {
			return fmt.Errorf("CONFIG_DB changed during network restore; retrying")
		}
	}
	restored := *snap.Journal
	restored.Records = maps.Clone(snap.Journal.Records)
	if !reflect.DeepEqual(current.Records, restored.Records) {
		if err := storeNetworkJournal(j, &restored); err != nil {
			return fmt.Errorf("network journal restore: %w", err)
		}
	}
	db, _, err = m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(touched.restrict(db), to) {
		return fmt.Errorf("network restore not verified in CONFIG_DB")
	}
	m.configDirty = true
	if st := m.saveConfigLocked(ctx); st != nil && st.Code != 0 {
		return fmt.Errorf("config save after network restore: %s", st.Message)
	}
	m.configDirty = false
	return nil
}
