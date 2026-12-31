//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// kindTransaction runs one request of a redundancy or port kind through the
// transaction engine, with the kind's real planner and a substituted probe of
// the switch.
type kindTransaction struct {
	m      *SonicBackend
	engine *txn.Engine
	clock  *transactionClock
	saves  *int
	dir    string
	// refusals is how many preflights fail before one passes; preflights
	// counts them all.
	refusals, preflights int
}

func newKindTransaction(t *testing.T, seed vlanChangeDB) *kindTransaction {
	t.Helper()
	m, db, _, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	for key, fields := range seed {
		if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	k := &kindTransaction{m: m, clock: &transactionClock{seconds: 100}, saves: saves}
	m.planNetwork = func(db vlanChangeDB, r *swtypes.NetworkRequest) (*networkPlan, error) {
		p, err := planNetworkResource(db, r)
		if err != nil {
			return nil, err
		}
		if p.Preflight != nil {
			p.Preflight = func(context.Context, *SonicBackend) error {
				k.preflights++
				if k.refusals > 0 {
					k.refusals--
					return errors.New("not converged")
				}
				return nil
			}
		}
		p.Persisted = nil
		p.Runtime = func(context.Context, *SonicBackend) (bool, json.RawMessage, error) { return true, nil, nil }
		return p, nil
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	k.dir = dir
	k.engine, err = txn.Open(dir, []txn.Group{group}, txn.Options{Clock: k.clock, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(k.engine.Guard)
	return k
}

func (k *kindTransaction) plan(number int64, apply func(context.Context) error) txn.Plan {
	return txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: number, Digest: hex.EncodeToString(make([]byte, 32))},
		Groups:     []string{NetworkTableGroup},
		Apply:      apply,
		Verify:     func(context.Context) error { return nil },
	}
}

func (k *kindTransaction) ensure(r *swtypes.NetworkRequest) func(context.Context) error {
	return func(ctx context.Context) error {
		if _, st := k.m.EnsureNetworkResource(ctx, r); st != nil {
			return errors.New(st.Message)
		}
		return nil
	}
}

func (k *kindTransaction) config(t *testing.T) vlanChangeDB {
	t.Helper()
	db, _, err := k.m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func portTestRequest(spec string) *swtypes.NetworkRequest {
	return &swtypes.NetworkRequest{Kind: "Port", OwnerID: "port-uid", Spec: json.RawMessage(spec)}
}

var transactionKinds = []struct {
	kind    string
	seed    func() vlanChangeDB
	request *swtypes.NetworkRequest
	// writes: the request adds configuration. A port is only adopted.
	writes bool
}{
	{"MLAG", mlagTestDB, mlagTestRequest(), true},
	{"EVPN", evpnTestDB, evpnTestRequest("EVPN", `{"tunnel":"vtep1","adminState":"Down"}`), true},
	{"EVPNPeer", evpnTestDB, evpnTestRequest("EVPNPeer", evpnTestPeer), true},
	{"Port", func() vlanChangeDB {
		return vlanChangeDB{"PORT|Ethernet0": {"lanes": "0", "mtu": "9100", "speed": "25000", "description": "foreign"}}
	}, portTestRequest(`{"nativeName":"Ethernet0","handle":"Ethernet0","mtu":9100}`), false},
}

// seedStagedNeighbor makes the neighbor that an EVPNPeer extends an owned
// one, as the SwitchBGPPeer of an earlier generation leaves it.
func seedStagedNeighbor(t *testing.T, k *kindTransaction) {
	t.Helper()
	j, err := k.m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	key := "BGP_NEIGHBOR|default|192.0.2.2"
	fields := vlanChangeDB{key: evpnTestDB()[key]}
	state.Records["BGPPeer|default|192.0.2.2"] = &networkRecord{Kind: "BGPPeer", OwnerID: "bgp-owner", Fields: fields, Owned: fields, Fingerprint: vlanAuthorityHash(k.config(t))}
	if err := storeNetworkJournal(j, state); err != nil {
		t.Fatal(err)
	}
}

// An unconfirmed generation with a port, MLAG or EVPN entry is rolled back
// completely and never saved; a confirmed one is saved once. A check that
// passes only after SONiC converged does not fail the generation, and a
// completed entry that is sent again only to be saved is not checked again.
func TestNetworkTransactionKindsRollBackAndPersist(t *testing.T) {
	for _, tc := range transactionKinds {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			k := newKindTransaction(t, tc.seed())
			if tc.kind == "EVPNPeer" {
				seedStagedNeighbor(t, k)
			}
			before := k.config(t)
			if tc.writes {
				k.refusals = 2
			}
			if r, err := k.engine.Apply(ctx, k.plan(1, k.ensure(tc.request)), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
				t.Fatalf("%+v %v", r, err)
			}
			if changed := !reflect.DeepEqual(before, k.config(t)); changed != tc.writes {
				t.Fatalf("configuration changed: %v, want %v", changed, tc.writes)
			}
			k.clock.seconds += txn.DefaultDeadline.Seconds()
			if done, err := k.engine.Expire(ctx); !done || err != nil {
				t.Fatalf("expire: %v %v", done, err)
			}
			if after := k.config(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("not rolled back:\n%v\n%v", before, after)
			}
			if claims, err := k.m.NetworkClaims(ctx); err != nil || claims[swtypes.ClaimID(tc.kind, tc.request.OwnerID)] {
				t.Fatalf("the rolled-back entry stays claimed: %v %v", claims, err)
			}
			if *k.saves != 0 {
				t.Fatalf("an unconfirmed generation was saved %d times", *k.saves)
			}

			for _, connection := range []string{"c1", "c2"} {
				r, err := k.engine.Apply(ctx, k.plan(2, k.ensure(tc.request)), connection)
				if err != nil || (connection == "c2") != (r.Outcome == txn.OutcomeApplied) {
					t.Fatalf("%s: %+v %v", connection, r, err)
				}
			}
			if *k.saves != 1 {
				t.Fatalf("want one save after confirmation, got %d", *k.saves)
			}
			applied := k.config(t)

			// A later generation carries the entry unchanged while its check
			// would fail, for example because the neighbor is down.
			k.refusals, k.preflights = 1000, 0
			foreign := func(ctx context.Context) error {
				if err := k.m.clientPool["CONFIG_DB"].HSet(ctx, "VRF|VrfOther", "NULL", "NULL").Err(); err != nil {
					return err
				}
				return k.ensure(tc.request)(ctx)
			}
			if r, err := k.engine.Apply(ctx, k.plan(3, foreign), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
				t.Fatalf("unchanged entry: %+v %v", r, err)
			}
			if k.preflights != 0 {
				t.Fatalf("an unchanged entry was checked %d times", k.preflights)
			}
			applied["VRF|VrfOther"] = map[string]string{"NULL": "NULL"}
			if !reflect.DeepEqual(applied, k.config(t)) {
				t.Fatal("an unchanged entry wrote")
			}
		})
	}
}

// The wait for convergence is bounded for the whole generation: a check that
// never passes fails it, and nothing it wrote stays.
func TestNetworkTransactionPreflightWaitIsBounded(t *testing.T) {
	ctx := t.Context()
	k := newKindTransaction(t, mlagTestDB())
	before := k.config(t)
	k.refusals = 1000
	apply := func(ctx context.Context) error {
		k.m.txnPreflightWait = 2 * networkPreflightRetry
		_ = k.ensure(mlagTestRequest())(ctx)
		return k.ensure(mlagTestRequest())(ctx)
	}
	if r, err := k.engine.Apply(ctx, k.plan(1, apply), "c1"); r.Outcome != txn.OutcomeRolledBack {
		t.Fatalf("%+v %v", r, err)
	}
	// Two waits for the first entry, none left for the second.
	if k.preflights != 4 {
		t.Fatalf("%d checks, want 4", k.preflights)
	}
	if after := k.config(t); !reflect.DeepEqual(before, after) {
		t.Fatal("the failed generation left configuration behind")
	}
	// Outside a transaction a failed check fails at once.
	k.preflights = 0
	if err := k.ensure(mlagTestRequest())(ctx); err == nil || k.preflights != 1 {
		t.Fatalf("outside a transaction: %v after %d checks", err, k.preflights)
	}
}

// A repaired port field is restored by a rollback. A port whose value differs
// from the request is refused. Dropping the claim of a port forgets the
// record and leaves the port as it is.
func TestNetworkTransactionPort(t *testing.T) {
	ctx := t.Context()
	k := newKindTransaction(t, vlanChangeDB{"PORT|Ethernet0": {"lanes": "0", "mtu": "9100", "description": "foreign"}})
	request := portTestRequest(`{"nativeName":"Ethernet0","handle":"Ethernet0","mtu":9100}`)
	if r, err := k.engine.Apply(ctx, k.plan(1, k.ensure(portTestRequest(`{"nativeName":"Ethernet0","handle":"Ethernet0","mtu":1500}`))), "c1"); r.Outcome != txn.OutcomeRolledBack {
		t.Fatalf("a differing value was accepted: %+v %v", r, err)
	}
	for _, connection := range []string{"c1", "c2"} {
		if r, err := k.engine.Apply(ctx, k.plan(2, k.ensure(request)), connection); err != nil {
			t.Fatalf("%+v %v", r, err)
		}
	}
	if err := k.m.clientPool["CONFIG_DB"].HSet(ctx, "PORT|Ethernet0", "mtu", "1500").Err(); err != nil {
		t.Fatal(err)
	}
	drifted := k.config(t)
	if r, err := k.engine.Apply(ctx, k.plan(3, k.ensure(request)), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("repair: %+v %v", r, err)
	}
	if got := k.config(t)["PORT|Ethernet0"]["mtu"]; got != "9100" {
		t.Fatalf("not repaired: mtu %s", got)
	}
	k.clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := k.engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	if after := k.config(t); !reflect.DeepEqual(drifted, after) {
		t.Fatalf("the repair was not rolled back: %v", after)
	}

	drop := func(ctx context.Context) error { return k.m.DeleteNetworkClaim(ctx, "Port", "port-uid") }
	for _, connection := range []string{"c1", "c2"} {
		if r, err := k.engine.Apply(ctx, k.plan(4, drop), connection); err != nil {
			t.Fatalf("%+v %v", r, err)
		}
	}
	if after := k.config(t); !reflect.DeepEqual(drifted, after) {
		t.Fatalf("dropping the claim changed the port: %v", after)
	}
	if claims, err := k.m.NetworkClaims(ctx); err != nil || len(claims) != 0 {
		t.Fatalf("the port stays claimed: %v %v", claims, err)
	}
}

// The managed admin state of a port is written inside the generation: it is
// rolled back with it and saved only once the generation is confirmed. A
// generation that no longer manages it leaves the port as it is (#146).
func TestNetworkTransactionPortAdminState(t *testing.T) {
	ctx := t.Context()
	k := newKindTransaction(t, vlanChangeDB{"PORT|Ethernet0": {"lanes": "0", "mtu": "9100", "admin_status": "up", "description": "foreign"}})
	down := portTestRequest(`{"nativeName":"Ethernet0","handle":"Ethernet0","adminState":"Down","managedAdminState":"down"}`)
	before := k.config(t)
	if r, err := k.engine.Apply(ctx, k.plan(1, k.ensure(down)), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if got := k.config(t)["PORT|Ethernet0"]["admin_status"]; got != "down" {
		t.Fatalf("admin_status = %q in the generation, want down", got)
	}
	k.clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := k.engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	if after := k.config(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("admin state not rolled back:\n%v\n%v", before, after)
	}
	if *k.saves != 0 {
		t.Fatalf("an unconfirmed admin state was saved %d times", *k.saves)
	}

	for _, connection := range []string{"c1", "c2"} {
		if r, err := k.engine.Apply(ctx, k.plan(2, k.ensure(down)), connection); err != nil || (connection == "c2") != (r.Outcome == txn.OutcomeApplied) {
			t.Fatalf("%s: %+v %v", connection, r, err)
		}
	}
	if got := k.config(t)["PORT|Ethernet0"]["admin_status"]; got != "down" || *k.saves != 1 {
		t.Fatalf("admin_status = %q after %d saves, want down after one", got, *k.saves)
	}

	// Up again, then no longer managed: the port keeps its state.
	up := portTestRequest(`{"nativeName":"Ethernet0","handle":"Ethernet0","adminState":"Up","managedAdminState":"up","mtu":9100}`)
	for _, connection := range []string{"c1", "c2"} {
		if r, err := k.engine.Apply(ctx, k.plan(3, k.ensure(up)), connection); err != nil || (connection == "c2") != (r.Outcome == txn.OutcomeApplied) {
			t.Fatalf("%s: %+v %v", connection, r, err)
		}
	}
	unmanaged := portTestRequest(`{"nativeName":"Ethernet0","handle":"Ethernet0","adminState":"Down","mtu":9100}`)
	for _, connection := range []string{"c1", "c2"} {
		if r, err := k.engine.Apply(ctx, k.plan(4, k.ensure(unmanaged)), connection); err != nil || (connection == "c2") != (r.Outcome == txn.OutcomeApplied) {
			t.Fatalf("%s: %+v %v", connection, r, err)
		}
	}
	if got := k.config(t)["PORT|Ethernet0"]["admin_status"]; got != "up" {
		t.Fatalf("admin_status = %q after the admin state was no longer managed, want up", got)
	}
}

// A SwitchInterface that managed the admin state and goes to managementPolicy
// Observe is left out of the next SwitchConfig, which drops the port's claim.
// The switchlet then forgets its record and writes nothing: the port keeps the
// admin state it has, neither the one from before the operator nor the
// declared one. Back on Manage, the declared state is set again (#341).
func TestReleasedPortKeepsItsAdminState(t *testing.T) {
	ctx := t.Context()
	managed := api.SwitchConfigSpec{SchemaVersion: 1,
		Ports: []api.SwitchConfigPort{{Name: "Ethernet0", AdminState: api.AdminStateDown}},
		Ownership: &api.SwitchConfigOwnership{
			Shared: []api.SwitchConfigSharedKey{{Table: "PORT", Key: "Ethernet0", Fields: []string{"admin_status"}}},
		}}
	for name, tc := range map[string]struct {
		observed api.SwitchConfigSpec
		// changed is the admin state somebody set on the switch before the
		// release, or "".
		changed, want string
	}{
		"admin state only": {observed: api.SwitchConfigSpec{SchemaVersion: 1}, want: "down"},
		"changed on the switch": {observed: api.SwitchConfigSpec{SchemaVersion: 1, Ownership: &api.SwitchConfigOwnership{
			Observed: []api.SwitchConfigObservedTable{{Table: "PORT", Keys: []api.OwnershipKey{"Ethernet0"}}}}}, changed: "up", want: "up"},
	} {
		t.Run(name, func(t *testing.T) {
			k := newKindTransaction(t, vlanChangeDB{"PORT|Ethernet0": {"lanes": "0", "mtu": "9100", "admin_status": "up", "description": "foreign"}})
			// generation applies spec as the switchlet does: its entries, and the
			// release of every claim it no longer has.
			generation := func(number int64, spec api.SwitchConfigSpec) txn.Plan {
				t.Helper()
				d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "sc", Generation: number}, Spec: spec}, 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				return k.plan(number, func(ctx context.Context) error {
					claims, err := k.m.NetworkClaims(ctx)
					if err != nil {
						return err
					}
					for claim := range claims {
						if kind, owner, _ := strings.Cut(claim, "/"); !slices.Contains(d.Ownership.Claims, claim) {
							if err := k.m.DeleteNetworkClaim(ctx, kind, owner); err != nil {
								return err
							}
						}
					}
					for _, e := range d.Entries {
						if err := k.ensure(e.Network)(ctx); err != nil {
							return err
						}
					}
					return nil
				})
			}
			apply := func(number int64, spec api.SwitchConfigSpec) {
				t.Helper()
				for _, connection := range []string{"c1", "c2"} {
					if r, err := k.engine.Apply(ctx, generation(number, spec), connection); err != nil || (connection == "c2") != (r.Outcome == txn.OutcomeApplied) {
						t.Fatalf("generation %d, %s: %+v %v", number, connection, r, err)
					}
				}
			}
			claimed := func(want int) {
				t.Helper()
				if claims, err := k.m.NetworkClaims(ctx); err != nil || len(claims) != want {
					t.Fatalf("claims %v %v, want %d", claims, err, want)
				}
			}

			apply(1, managed)
			claimed(1)
			if got := k.config(t)["PORT|Ethernet0"]["admin_status"]; got != "down" {
				t.Fatalf("admin_status = %q while managed, want down", got)
			}
			if tc.changed != "" {
				if err := k.m.clientPool["CONFIG_DB"].HSet(ctx, "PORT|Ethernet0", "admin_status", tc.changed).Err(); err != nil {
					t.Fatal(err)
				}
			}
			before, saves := k.config(t), *k.saves

			// A release that is not confirmed is undone: the port stays managed.
			if r, err := k.engine.Apply(ctx, generation(2, tc.observed), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
				t.Fatalf("%+v %v", r, err)
			}
			claimed(0)
			if after := k.config(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("the release changed the port:\n%v\n%v", before, after)
			}
			k.clock.seconds += txn.DefaultDeadline.Seconds()
			if done, err := k.engine.Expire(ctx); !done || err != nil {
				t.Fatalf("expire: %v %v", done, err)
			}
			claimed(1)
			if after := k.config(t); !reflect.DeepEqual(before, after) || *k.saves != saves {
				t.Fatalf("the rollback of the release changed the port, or saved it (%d saves, had %d):\n%v\n%v", *k.saves, saves, before, after)
			}

			apply(3, tc.observed)
			claimed(0)
			if after := k.config(t); !reflect.DeepEqual(before, after) || after["PORT|Ethernet0"]["admin_status"] != tc.want {
				t.Fatalf("the release changed the port, want admin_status %s:\n%v\n%v", tc.want, before, after)
			}

			apply(4, managed)
			claimed(1)
			if got := k.config(t)["PORT|Ethernet0"]["admin_status"]; got != "down" {
				t.Fatalf("admin_status = %q after the port was managed again, want down", got)
			}
		})
	}
}
