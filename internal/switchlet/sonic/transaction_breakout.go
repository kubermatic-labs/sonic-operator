// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// BreakoutTableGroup is the transaction table group of port breakouts: the
// PORT rows of one parent port, its BREAKOUT_CFG row and the per-port default
// rows of its ports. A plan lists it after the network group, which saves the
// configuration. Rollback runs in reverse, so the ports are back before the
// network fields that need them.
const BreakoutTableGroup = "breakout"

// breakoutDeadline is the commit-confirm deadline of a generation with a
// breakout. The engine keeps a quarter of it for the confirmation. The rest
// covers the shutdown of the old ports (up to 20 s), their removal (up to
// 60 s) and the start of the new ones (up to 30 s).
const breakoutDeadline = 150 * time.Second

// breakoutTransaction is the breakout of the transaction in flight.
type breakoutTransaction struct {
	point    breakoutRestorePoint
	progress breakoutProgressStore
}

// notStarted is the progress of a breakout that has written nothing.
func (t *breakoutTransaction) notStarted() breakoutProgress {
	return breakoutProgress{Version: breakoutProgressVersion, Snapshot: t.point.ID}
}

// breakoutRestorePoint is the snapshot of the breakout table group.
type breakoutRestorePoint struct {
	Version int `json:"version"`
	// ID ties the progress file to this restore point.
	ID string `json:"id"`
	// BootID is the boot the OIDs in Change are from.
	BootID string         `json:"bootID"`
	Change breakoutChange `json:"change"`
	// Config is the fingerprint of CONFIG_DB before the breakout.
	Config string `json:"config"`
}

const breakoutRestorePointVersion = 1

type breakoutGroup struct {
	m        *SonicBackend
	network  networkGroup
	progress breakoutProgressStore
}

// BreakoutTransactionGroup returns the table group driver for port breakouts.
// transactionDir is the journal directory of the transaction engine. The
// driver keeps a private file there.
func (m *SonicBackend) BreakoutTransactionGroup(transactionDir string) (txn.Group, error) {
	if m.networkJournalDir == "" {
		return nil, fmt.Errorf("the breakout transaction group requires --network-journal-dir")
	}
	if !filepath.IsAbs(transactionDir) {
		return nil, fmt.Errorf("the breakout transaction group requires the transaction journal directory")
	}
	return &breakoutGroup{m: m, network: networkGroup{m: m}, progress: breakoutProgressStore{dir: filepath.Clean(transactionDir)}}, nil
}

// TransactionGroups returns the drivers of the CONFIG_DB table groups, for the
// switchlet and for the independent rollback watchdog, which must be able to
// restore everything the switchlet writes. transactionDir is the journal
// directory of the transaction engine.
func (m *SonicBackend) TransactionGroups(transactionDir string) ([]txn.Group, error) {
	network, err := m.NetworkTransactionGroup()
	if err != nil {
		return nil, err
	}
	breakout, err := m.BreakoutTransactionGroup(transactionDir)
	if err != nil {
		return nil, err
	}
	return []txn.Group{network, breakout}, nil
}

type breakoutRequestsKey struct{}

// WithPortBreakouts passes the requested breakouts of a generation to the
// snapshot of the breakout table group.
func WithPortBreakouts(ctx context.Context, requests []swtypes.PortBreakoutRequest) context.Context {
	return context.WithValue(ctx, breakoutRequestsKey{}, slices.Clone(requests))
}

func (g *breakoutGroup) Name() string { return BreakoutTableGroup }

func (g *breakoutGroup) Deadline() time.Duration { return breakoutDeadline }

func (m *SonicBackend) breakoutBootID() (string, error) {
	var clock txn.Clock = txn.SystemClock{}
	if m.breakoutClock != nil {
		clock = m.breakoutClock
	}
	now, err := clock.Now()
	return now.ID, err
}

// Snapshot checks the requested breakouts (WithPortBreakouts) against the
// switch. A refusal leaves nothing journaled and nothing written.
func (g *breakoutGroup) Snapshot(ctx context.Context) ([]byte, error) {
	requests, _ := ctx.Value(breakoutRequestsKey{}).([]swtypes.PortBreakoutRequest)
	if len(requests) == 0 {
		return nil, fmt.Errorf("the generation has no port breakout")
	}
	journal, unlock, err := g.network.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	m := g.m
	m.txnBreakout = nil
	if err := g.network.checkOtherWriters(ctx); err != nil {
		return nil, err
	}
	state, err := loadNetworkJournal(journal)
	if err != nil {
		return nil, err
	}
	db, _, err := m.readBreakoutDB(ctx)
	if err != nil {
		return nil, err
	}
	change, err := m.planPortBreakout(ctx, db, requests, state)
	if err != nil {
		return nil, err
	}
	boot, err := m.breakoutBootID()
	if err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	t := &breakoutTransaction{progress: g.progress, point: breakoutRestorePoint{
		Version: breakoutRestorePointVersion, ID: hex.EncodeToString(id), BootID: boot, Change: *change, Config: vlanAuthorityHash(db),
	}}
	data, err := json.Marshal(t.point)
	if err != nil {
		return nil, err
	}
	// It replaces the file of an earlier transaction. A rollback that finds
	// none knows that it was lost.
	if err := t.progress.store(t.notStarted()); err != nil {
		return nil, fmt.Errorf("write %s: %w", t.progress.path(), err)
	}
	m.txnBreakout = t
	return data, nil
}

func decodeBreakoutRestorePoint(data []byte) (*breakoutRestorePoint, error) {
	var point breakoutRestorePoint
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	err := d.Decode(&point)
	if err == nil {
		if _, err = d.Token(); errors.Is(err, io.EOF) {
			err = nil
		}
	}
	c := &point.Change
	if err != nil || point.Version != breakoutRestorePointVersion || len(point.ID) != 32 || point.BootID == "" ||
		validateBreakoutPlatform(&c.Platform) != nil || c.Platform.Port != c.Request.Port ||
		breakoutConfigMatches(c.Before, &c.Platform, breakoutMode(c.Before, &c.Platform)) != nil ||
		breakoutConfigMatches(c.After, &c.Platform, c.Request.Mode) != nil {
		return nil, fmt.Errorf("invalid breakout snapshot")
	}
	return &point, nil
}

// breakoutInFlight returns the breakout the snapshot planned.
func (m *SonicBackend) breakoutInFlight(ctx context.Context) (*breakoutTransaction, error) {
	if !txn.IsWithin(ctx) {
		return nil, fmt.Errorf("a port breakout is possible only in a transaction")
	}
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	if m.txnBreakout == nil {
		return nil, fmt.Errorf("the transaction has no port breakout")
	}
	return m.txnBreakout, nil
}

// ApplyPortBreakout writes the breakout that the snapshot of the breakout
// table group planned. It saves nothing. An error that is txn.ErrNotReady
// means that nothing was written.
func (m *SonicBackend) ApplyPortBreakout(ctx context.Context) error {
	for _, step := range m.breakoutSteps() {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// breakoutSteps are the steps of ApplyPortBreakout, in order.
func (m *SonicBackend) breakoutSteps() []func(context.Context) error {
	named := []struct {
		name string
		run  func(context.Context, *breakoutTransaction) error
	}{
		{"shut the old ports down", m.breakoutStopPorts},
		{"delete the old ports", m.breakoutDeletePorts},
		{"wait for the old ports to go", m.breakoutAwaitRemoval},
		{"add the new ports", m.breakoutAddPorts},
	}
	steps := make([]func(context.Context) error, 0, len(named))
	for _, step := range named {
		steps = append(steps, func(ctx context.Context) error {
			t, err := m.breakoutInFlight(ctx)
			if err != nil {
				return err
			}
			if err := step.run(ctx, t); err != nil {
				return fmt.Errorf("breakout of %s to %s: %s: %w", t.point.Change.Request.Port, t.point.Change.Request.Mode, step.name, err)
			}
			return nil
		})
	}
	return steps
}

// breakoutWrite runs one write step under the locks every writer takes. plan
// gets all of CONFIG_DB and changes it to what it should be, or refuses;
// journal is the locked network journal. The write happens only if CONFIG_DB
// is still what plan saw; otherwise the step starts again. last are the rows
// to write last, in that order. ready, if set, runs right before the write,
// also when there is nothing to write; unwritten, if set, runs after a write
// that did not happen.
func (m *SonicBackend) breakoutWrite(ctx context.Context, last []string, plan func(db vlanChangeDB, journal *vlanAuthorityJournal) error, ready, unwritten func() error) error {
	g := networkGroup{m: m}
	journal, unlock, err := g.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.artifactAdmission(ctx); err != nil {
		return err
	}
	for range breakoutWriteRetries {
		db, raw, err := m.readBreakoutDB(ctx)
		if err != nil {
			return err
		}
		want := cloneVLANChangeDB(db)
		if err := plan(want, journal); err != nil {
			return err
		}
		if ready != nil {
			if err := ready(); err != nil {
				return err
			}
		}
		if len(changedKeys(db, want)) == 0 {
			return nil
		}
		written, err := m.breakoutReplace(ctx, raw, db, want, last)
		if err != nil || written {
			return err
		}
		if unwritten != nil {
			if err := unwritten(); err != nil {
				return err
			}
		}
	}
	return errBreakoutConfigBusy
}

// breakoutStopPorts is the first write. It plans the breakout again: nothing
// may have changed since the snapshot. Until the write, nothing is lost, so
// every error before it is txn.ErrNotReady, and the next delivery gets the
// refusal from the snapshot.
func (m *SonicBackend) breakoutStopPorts(ctx context.Context, t *breakoutTransaction) error {
	c := &t.point.Change
	writing := false
	err := m.breakoutWrite(ctx, breakoutPortKeys(breakoutPortNames(c.Before)), func(db vlanChangeDB, journal *vlanAuthorityJournal) error {
		network, err := loadNetworkJournal(journal)
		if err != nil {
			return err
		}
		now, err := m.planPortBreakout(ctx, db, []swtypes.PortBreakoutRequest{c.Request}, network)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(now, c) {
			return fmt.Errorf("the ports of %s or their default rows changed since the transaction started; nothing was changed", c.Request.Port)
		}
		maps.Copy(db, breakoutShutDown(c.Before))
		return nil
	}, func() error {
		// From here on a rollback has ports to put back.
		if err := t.progress.store(breakoutProgress{Version: breakoutProgressVersion, Snapshot: t.point.ID, Started: true}); err != nil {
			return errors.Join(fmt.Errorf("record that the breakout starts: %w", err), t.progress.store(t.notStarted()))
		}
		writing = true
		return nil
	}, func() error {
		writing = false
		return t.progress.store(t.notStarted())
	})
	if err != nil && !writing && !errors.Is(err, txn.ErrNotReady) {
		return fmt.Errorf("%w: %w", txn.ErrNotReady, err)
	}
	return err
}

// breakoutDeletePorts waits until SONiC has shut the old ports down, and then
// deletes their default rows and the ports.
func (m *SonicBackend) breakoutDeletePorts(ctx context.Context, t *breakoutTransaction) error {
	c := &t.point.Change
	p := &c.Platform
	down := breakoutShutDown(c.Before)
	ports := breakoutPortKeys(breakoutPortNames(c.Before))
	state := "the ports " + strings.Join(breakoutPortNames(c.Before), ", ") + " are shut down, and nothing was deleted"
	if err := m.breakoutAwaitShutdown(ctx, c.Before); err != nil {
		return fmt.Errorf("%w; %s", err, state)
	}
	return m.breakoutWrite(ctx, ports, func(db vlanChangeDB, journal *vlanAuthorityJournal) error {
		network, err := loadNetworkJournal(journal)
		if err != nil {
			return err
		}
		if differ := changedKeys(breakoutTarget(db, p), down); len(differ) > 0 {
			return fmt.Errorf("%s changed since the ports were shut down; %s", strings.Join(differ, ", "), state)
		}
		// Without its PORT_QOS_MAP row, for example, the port's lossless rows
		// would look foreign. Name what was changed.
		differ := append(breakoutDefaultNames(breakoutMissingDefaults(db, c.Defaults.Remove, c.Defaults.Lossless)), breakoutPresentDefaults(db, c.Defaults.Remove, c.Defaults.Lossless)...)
		if len(differ) > 0 {
			return fmt.Errorf("%s changed since the transaction started; %s", strings.Join(differ, ", "), state)
		}
		defaults, err := breakoutDependencies(db, p, breakoutMode(c.Before, p), c.Request.Mode, breakoutOwners(network))
		if err != nil {
			return fmt.Errorf("%w; %s", err, state)
		}
		// buffermgrd may have deleted its rows when the ports went down.
		if differ := changedKeys(breakoutWithoutLossless(defaults.Remove, c.Defaults.Lossless), breakoutWithoutLossless(c.Defaults.Remove, c.Defaults.Lossless)); len(differ) > 0 {
			return fmt.Errorf("%s changed since the transaction started; %s", strings.Join(differ, ", "), state)
		}
		breakoutRemoveDefaults(db, defaults.Remove)
		for _, key := range ports {
			delete(db, key)
		}
		return nil
	}, nil, nil)
}

// breakoutAwaitRemoval waits, without the locks, until SONiC has removed the
// old ports.
func (m *SonicBackend) breakoutAwaitRemoval(ctx context.Context, t *breakoutTransaction) error {
	oids := map[string][]string{}
	for name, oid := range t.point.Change.OIDs {
		oids[name] = []string{oid}
	}
	return m.waitBreakoutRemoval(ctx, &t.point.Change.Platform, breakoutPortNames(t.point.Change.Before), oids, m.breakoutTimes().removal)
}

// breakoutAddPorts adds the new ports, their default rows and BREAKOUT_CFG.
func (m *SonicBackend) breakoutAddPorts(ctx context.Context, t *breakoutTransaction) error {
	c := &t.point.Change
	p := &c.Platform
	return m.breakoutWrite(ctx, breakoutAddOrder(c.After, c.Defaults.Create), func(db vlanChangeDB, _ *vlanAuthorityJournal) error {
		if err := breakoutNoPorts(db, c); err != nil {
			return err
		}
		names := slices.Sorted(maps.Keys(breakoutNames(p)))
		found := breakoutReferences(db, p, names, breakoutAliases(c.Before, c.After))
		leftover, foreign := breakoutOwnDefaults(breakoutDefaultScope(db, p), names, nil, c.Defaults.Lossless)
		if found = append(found, foreign...); len(found) > 0 {
			return fmt.Errorf("%s appeared while the old ports were removed", strings.Join(found, ", "))
		}
		breakoutRemoveDefaults(db, leftover)
		breakoutAddDefaults(db, c.Defaults.Create)
		maps.Copy(db, cloneVLANChangeDB(c.After))
		return nil
	}, nil, nil)
}

// breakoutAddOrder is the order in which ports are added: the ports, their
// default rows, and BREAKOUT_CFG last.
func breakoutAddOrder(target, defaults vlanChangeDB) []string {
	order := breakoutPortKeys(breakoutPortNames(target))
	order = append(order, slices.Sorted(maps.Keys(defaults))...)
	for key := range target {
		if strings.HasPrefix(key, "BREAKOUT_CFG|") {
			order = append(order, key)
		}
	}
	return order
}

// breakoutNoPorts checks that CONFIG_DB is in the state between the delete of
// the ports and the add of others: no port of the parent, no other port on
// its lanes, and the old BREAKOUT_CFG row.
func breakoutNoPorts(db vlanChangeDB, c *breakoutChange) error {
	p := &c.Platform
	cfg := "BREAKOUT_CFG|" + p.Port
	differ := changedKeys(breakoutTarget(db, p), vlanChangeDB{cfg: c.Before[cfg]})
	if differ = append(differ, breakoutForeignLanes(db, p)...); len(differ) > 0 {
		return fmt.Errorf("%s appeared or changed while the ports were removed", strings.Join(differ, ", "))
	}
	return nil
}

// VerifyPortBreakout checks that CONFIG_DB has the new layout and waits until
// SONiC runs it. Attributes of the ports that somebody else changed meanwhile
// (a description) are no failure.
func (m *SonicBackend) VerifyPortBreakout(ctx context.Context) error {
	t, err := m.breakoutInFlight(ctx)
	if err != nil {
		return err
	}
	c := &t.point.Change
	db, _, err := m.readBreakoutDB(ctx)
	if err != nil {
		return err
	}
	if err := breakoutConfigMatches(db, &c.Platform, c.Request.Mode); err != nil {
		return fmt.Errorf("the breakout of %s is not in CONFIG_DB: %w", c.Request.Port, err)
	}
	return m.waitBreakoutRuntime(ctx, &c.Platform, breakoutTarget(db, &c.Platform), m.breakoutTimes().converge)
}

// Persist checks that the configuration the network group saved holds the new
// layout. It must come after the network group in the plan.
func (g *breakoutGroup) Persist(ctx context.Context) error {
	t, err := g.m.breakoutInFlight(ctx)
	if err != nil {
		return err
	}
	journal, unlock, err := g.network.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	c := &t.point.Change
	data, err := g.m.savedConfigFile()
	if err != nil {
		return fmt.Errorf("read the saved configuration after the breakout: %w", err)
	}
	saved, err := breakoutSavedRows(data)
	if err != nil {
		return err
	}
	if err := breakoutConfigMatches(saved, &c.Platform, c.Request.Mode); err != nil {
		return fmt.Errorf("the saved configuration does not have the breakout of %s: %w", c.Request.Port, err)
	}
	if err := g.refreshNetworkRecords(ctx, journal, t.point.Config, data); err != nil {
		return fmt.Errorf("give the network records the fingerprint of CONFIG_DB after the breakout of %s: %w", c.Request.Port, err)
	}
	g.m.txnBreakout = nil
	return nil
}

// refreshNetworkRecords gives the network records the fingerprint of the
// CONFIG_DB after the breakout, as every network write does for the records
// it did not write. It leaves out a record whose fingerprint was not the one
// from before the breakout, and one whose fields are not in CONFIG_DB and in
// the saved configuration.
func (g *breakoutGroup) refreshNetworkRecords(ctx context.Context, journal *vlanAuthorityJournal, before string, saved []byte) error {
	state, err := loadNetworkJournal(journal)
	if err != nil {
		return err
	}
	db, _, err := g.m.readBreakoutDB(ctx)
	if err != nil {
		return err
	}
	now := vlanAuthorityHash(db)
	refreshed := false
	for _, r := range state.Records {
		if r.Pending != nil || r.Fingerprint != before || !networkSubset(db, r.Fields) {
			continue
		}
		if ok, err := networkSavedFields(saved, r.Fields); err != nil || !ok {
			continue
		}
		r.Fingerprint, refreshed = now, true
	}
	if !refreshed {
		return nil
	}
	return storeNetworkJournal(journal, state)
}
