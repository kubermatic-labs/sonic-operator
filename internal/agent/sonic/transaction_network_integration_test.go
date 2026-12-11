//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

type transactionClock struct{ seconds float64 }

func (c *transactionClock) Now() (txn.BootTime, error) {
	return txn.BootTime{ID: "boot", Seconds: c.seconds}, nil
}

// The network table group restores exactly the fields its journal records
// cover, and the journal; foreign fields written meanwhile are kept.
func TestNetworkTransactionGroupRestore(t *testing.T) {
	m, db, req, saves := networkEngineFixture(t)
	ctx := t.Context()
	if err := db.HSet(ctx, "FOREIGN|x", "a", "1").Err(); err != nil {
		t.Fatal(err)
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := group.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
		t.Fatal(st)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 1 {
		t.Fatal("not applied")
	}
	if err := db.HSet(ctx, "FOREIGN|x", "a", "2").Err(); err != nil {
		t.Fatal(err)
	}
	savesBefore := *saves
	for range 2 { // idempotent
		if err := group.Restore(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 0 {
		t.Fatal("transaction write not restored")
	}
	if db.HGet(ctx, "FOREIGN|x", "a").Val() != "2" {
		t.Fatal("foreign field outside the transaction was touched")
	}
	if *saves == savesBefore {
		t.Fatal("restored configuration not saved")
	}
	j, err := m.lockNetworkJournal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadNetworkJournal(j)
	j.close()
	if err != nil || len(state.Records) != 0 {
		t.Fatalf("network journal not restored: %+v %v", state, err)
	}
	// The resource can be applied again from the restored state.
	if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
		t.Fatal(st)
	}
}

// End to end through the engine: an unconfirmed generation is rolled back at
// the deadline, and writes outside the transaction are frozen until then.
func TestNetworkTransactionEngineRollback(t *testing.T) {
	m, db, req, _ := networkEngineFixture(t)
	ctx := t.Context()
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &transactionClock{seconds: 100}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	sum := sha256.Sum256(req.Spec)
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: hex.EncodeToString(sum[:])},
		Groups:     []string{NetworkTableGroup},
		Apply: func(ctx context.Context) error {
			if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
				return errors.New(st.Message)
			}
			return nil
		},
		Verify: func(ctx context.Context) error {
			out, st := m.GetNetworkResource(ctx, req)
			if st != nil || !out.ConfigurationVerified {
				return errors.New("not verified")
			}
			return nil
		},
	}
	r, err := engine.Apply(ctx, plan, "c1")
	if err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 1 {
		t.Fatal("not applied")
	}
	if _, st := m.EnsureNetworkResource(ctx, req); st == nil {
		t.Fatal("a write outside the in-flight transaction must be refused")
	}
	clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 0 {
		t.Fatal("not rolled back")
	}
	if err := engine.Guard(ctx); err != nil {
		t.Fatal(err)
	}
	// The latched generation is not applied again; the next one is, and a
	// confirmation over a different connection persists it.
	if r, err := engine.Apply(ctx, plan, "c2"); err != nil || r.Outcome != txn.OutcomeRolledBack {
		t.Fatalf("%+v %v", r, err)
	}
	plan.Generation.Number = 2
	if r, err := engine.Apply(ctx, plan, "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if r, err := engine.Apply(cctx, plan, "c2"); err != nil || r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 1 {
		t.Fatal("confirmed generation missing")
	}
}
