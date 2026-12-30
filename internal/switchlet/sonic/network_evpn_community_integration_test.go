//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/txntest"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	communityTestPeer   = "192.0.2.2"
	communityTestRow    = "BGP_NEIGHBOR_AF|default|" + communityTestPeer + "|l2vpn_evpn"
	communityTestRecord = "EVPNPeer|default|" + communityTestPeer
)

// communityFixture is a switch with a running EVPN session whose peer an older
// switchlet configured.
type communityFixture struct {
	*kindTransaction
	ctx     context.Context
	entries []*swtypes.NetworkRequest
}

func (f *communityFixture) apply(entries []*swtypes.NetworkRequest) func(context.Context) error {
	return func(ctx context.Context) error { return applyStaged(ctx, f.m, entries, -1) }
}

// deliver applies a generation and, if it awaits that, confirms it.
func (f *communityFixture) deliver(t *testing.T, number int64, entries []*swtypes.NetworkRequest) txn.Report {
	t.Helper()
	var r txn.Report
	for _, connection := range []string{"a", "b"} {
		var err error
		if r, err = f.engine.Apply(f.ctx, f.plan(number, f.apply(entries)), fmt.Sprint(number, connection)); err != nil {
			t.Fatal(err)
		}
		if r.Outcome != txn.OutcomeAwaitingConfirmation {
			break
		}
	}
	return r
}

func (f *communityFixture) journal(t *testing.T, edit func(*networkRecord)) *networkJournalState {
	t.Helper()
	j, err := f.m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(state.Records[communityTestRecord])
		hash := vlanAuthorityHash(f.config(t))
		for _, r := range state.Records {
			r.Fingerprint = hash
		}
		if err := storeNetworkJournal(j, state); err != nil {
			t.Fatal(err)
		}
	}
	return state
}

func (f *communityFixture) set(t *testing.T, key, value string) {
	t.Helper()
	db := f.m.clientPool["CONFIG_DB"]
	var err error
	if value == "" {
		err = db.HDel(t.Context(), key, "send_community").Err()
	} else {
		err = db.HSet(t.Context(), key, "send_community", value).Err()
	}
	if err != nil {
		t.Fatal(err)
	}
}

func newCommunityFixture(t *testing.T) *communityFixture {
	t.Helper()
	k, frr := firstBootFixture(t)
	f := &communityFixture{kindTransaction: k, ctx: frr.context(t.Context()), entries: firstBootEntries(t, "Up")}
	if r := f.deliver(t, 1, f.entries); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	f.set(t, communityTestRow, "extended")
	f.journal(t, func(r *networkRecord) {
		r.Fields[communityTestRow]["send_community"] = "extended"
		r.Owned[communityTestRow]["send_community"] = "extended"
	})
	*f.saves = 0
	return f
}

func withoutCommunity(db vlanChangeDB, key string) vlanChangeDB {
	out := maps.Clone(db)
	out[key] = maps.Clone(db[key])
	delete(out[key], "send_community")
	return out
}

func recordsCommunity(state *networkJournalState) bool {
	r := state.Records[communityTestRecord]
	_, field := r.Fields[communityTestRow]["send_community"]
	_, owned := r.Owned[communityTestRow]["send_community"]
	return field || owned
}

// The next generation removes the field that an older switchlet wrote, and
// nothing else. It is saved only after the confirmation.
func TestEVPNCommunityCleanup(t *testing.T) {
	t.Parallel()
	f := newCommunityFixture(t)
	before := f.config(t)
	if r, err := f.engine.Apply(f.ctx, f.plan(2, f.apply(f.entries)), "a"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if after := f.config(t); !reflect.DeepEqual(after, withoutCommunity(before, communityTestRow)) {
		t.Fatalf("not only the field changed:\n%v\n%v", before, after)
	}
	if *f.saves != 0 {
		t.Fatal("saved before the confirmation")
	}
	if r, err := f.engine.Apply(f.ctx, f.plan(2, f.apply(f.entries)), "b"); err != nil || r.Outcome != txn.OutcomeApplied || *f.saves != 1 {
		t.Fatalf("%+v %v, %d saves", r, err, *f.saves)
	}
	if recordsCommunity(f.journal(t, nil)) {
		t.Fatal("the journal still records the field")
	}
	for _, r := range f.entries {
		if out, st := f.m.GetNetworkResource(f.ctx, r); st != nil || !out.ConfigurationVerified || !out.PersistenceVerified {
			t.Fatalf("%s: %+v %v", r.Kind, out, st)
		}
	}
}

// A generation that changes the peer as well does both in one write.
func TestEVPNCommunityCleanupWithChange(t *testing.T) {
	t.Parallel()
	f := newCommunityFixture(t)
	want := withoutCommunity(f.config(t), communityTestRow)
	want[communityTestRow]["admin_status"] = "down"
	want["BGP_NEIGHBOR|default|"+communityTestPeer]["admin_status"] = "down"
	if r := f.deliver(t, 2, firstBootEntries(t, "Down")); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	if after := f.config(t); !reflect.DeepEqual(after, want) {
		t.Fatalf("got  %v\nwant %v", after, want)
	}
}

// Removing the field depends on nothing that a preflight checks, so a link
// that is down does not fail a generation that changes nothing else.
func TestEVPNCommunityCleanupWithoutUnderlay(t *testing.T) {
	t.Parallel()
	f := newCommunityFixture(t)
	f.ctx = withKernel(f.ctx, evpnTestKernel(t, func(k *fakeKernel) { clear(k.routes) }))
	if r := f.deliver(t, 2, f.entries); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	if _, ok := f.config(t)[communityTestRow]["send_community"]; ok {
		t.Fatal("the field is still there")
	}
}

// A rollback puts the field and its journal record back.
func TestEVPNCommunityCleanupRollsBack(t *testing.T) {
	t.Parallel()
	f := newCommunityFixture(t)
	before, records := f.config(t), f.journal(t, nil).Records
	removed := false
	r, err := f.engine.Apply(f.ctx, f.plan(2, func(ctx context.Context) error {
		if err := f.apply(f.entries)(ctx); err != nil {
			return err
		}
		_, kept := f.config(t)[communityTestRow]["send_community"]
		removed = !kept
		return errStop
	}), "a")
	if err != nil || r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, errStop.Error()) || !removed {
		t.Fatalf("removed %v: %+v %v", removed, r, err)
	}
	if after := f.config(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("not rolled back:\n%v\n%v", before, after)
	}
	if after := f.journal(t, nil).Records; !reflect.DeepEqual(records, after) || *f.saves != 0 {
		t.Fatalf("journal not rolled back, or %d saves:\n%v\n%v", *f.saves, records, after)
	}
}

// A generation that is applied outside a transaction could not be rolled back.
func TestEVPNCommunityStaysOutsideTransaction(t *testing.T) {
	t.Parallel()
	f := newCommunityFixture(t)
	before := f.config(t)
	for _, r := range f.entries {
		if _, st := f.m.EnsureNetworkResource(f.ctx, r); st != nil {
			t.Fatalf("%s: %v", r.Kind, st)
		}
	}
	if after := f.config(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("changed:\n%v\n%v", before, after)
	}
}

// What no switchlet wrote is not removed.
func TestEVPNCommunityForeign(t *testing.T) {
	ipv4 := "BGP_NEIGHBOR_AF|default|" + communityTestPeer + "|ipv4_unicast"
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *communityFixture)
		refusal string
	}{
		{"another value", func(t *testing.T, f *communityFixture) { f.set(t, communityTestRow, "none") }, "send_community=none on " + communityTestRow},
		{"field not recorded", func(t *testing.T, f *communityFixture) {
			f.journal(t, func(r *networkRecord) {
				delete(r.Fields[communityTestRow], "send_community")
				delete(r.Owned[communityTestRow], "send_community")
			})
		}, ""},
		{"field recorded as found", func(t *testing.T, f *communityFixture) {
			f.journal(t, func(r *networkRecord) { delete(r.Owned[communityTestRow], "send_community") })
		}, ""},
		{"field on the IPv4 session", func(t *testing.T, f *communityFixture) { f.set(t, ipv4, "none") }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityFixture(t)
			tc.prepare(t, f)
			before := f.config(t)
			r := f.deliver(t, 2, f.entries)
			if tc.refusal == "" && r.Outcome != txn.OutcomeApplied || tc.refusal != "" && (r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, tc.refusal)) {
				t.Fatalf("%+v", r)
			}
			if after := f.config(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("changed:\n%v\n%v", before, after)
			}
		})
	}
}

// captureLog returns what deliver logs. The test must not run in parallel.
func captureLog(t *testing.T, deliver func()) string {
	t.Helper()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	deliver()
	return logged.String()
}

// A field that the journal does not record as written by a switchlet stays,
// and the log says so with the manual step, which works.
func TestEVPNCommunityUnrecordedIsLogged(t *testing.T) {
	const line = communityTestRow + " keeps send_community=extended, because the journal does not record that a switchlet wrote it"
	step := "HDEL '" + communityTestRow + "' send_community and change the SwitchConfig"
	for name, edit := range map[string]func(*networkRecord){
		"not recorded": func(r *networkRecord) {
			delete(r.Fields[communityTestRow], "send_community")
			delete(r.Owned[communityTestRow], "send_community")
		},
		"recorded as found": func(r *networkRecord) { delete(r.Owned[communityTestRow], "send_community") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCommunityFixture(t)
			f.journal(t, edit)
			before := f.config(t)
			for number := int64(2); number < 4; number++ {
				logged := captureLog(t, func() {
					if r := f.deliver(t, number, f.entries); r.Outcome != txn.OutcomeApplied {
						t.Fatalf("%+v", r)
					}
				})
				if !strings.Contains(logged, line) || !strings.Contains(logged, step) {
					t.Fatalf("generation %d does not log the field:\n%s", number, logged)
				}
			}
			if after := f.config(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("changed:\n%v\n%v", before, after)
			}
			f.set(t, communityTestRow, "")
			logged := captureLog(t, func() {
				if r := f.deliver(t, 4, f.entries); r.Outcome != txn.OutcomeApplied {
					t.Fatalf("%+v", r)
				}
			})
			if strings.Contains(logged, "send_community") || recordsCommunity(f.journal(t, nil)) {
				t.Fatalf("the field is still known after the manual step:\n%s", logged)
			}
		})
	}
	t.Run("recorded as written", func(t *testing.T) {
		f := newCommunityFixture(t)
		logged := captureLog(t, func() {
			if r := f.deliver(t, 2, f.entries); r.Outcome != txn.OutcomeApplied {
				t.Fatalf("%+v", r)
			}
		})
		if strings.Contains(logged, line) || !strings.Contains(logged, "removed send_community=extended") {
			t.Fatalf("logged:\n%s", logged)
		}
	})
}

// The row of a peer that is no longer in the SwitchConfig keeps the field, with
// its claim (DeleteBlocked) and after its release. Deleting the field by hand
// there does not block later generations, nor the peer when it comes back.
func TestEVPNCommunityLeftoverRow(t *testing.T) {
	for _, release := range []bool{false, true} {
		t.Run(fmt.Sprintf("released=%v", release), func(t *testing.T) {
			t.Parallel()
			f := newCommunityFixture(t)
			var rest []*swtypes.NetworkRequest
			var claim string
			for _, r := range f.entries {
				if r.Kind == "EVPNPeer" {
					claim = swtypes.ClaimID(r.Kind, r.OwnerID)
				} else {
					rest = append(rest, r)
				}
			}
			deliver := func(number int64, entries []*swtypes.NetworkRequest) {
				t.Helper()
				if r := f.deliver(t, number, entries); r.Outcome != txn.OutcomeApplied {
					t.Fatalf("generation %d: %+v", number, r)
				}
			}
			deliver(2, rest)
			if f.config(t)[communityTestRow]["send_community"] != "extended" {
				t.Fatal("the field of a peer outside the generation was removed")
			}
			if release {
				if released, err := f.m.ReleaseNetworkClaims(f.ctx, []string{claim}); err != nil || len(released) != 1 {
					t.Fatal(released, err)
				}
			}
			f.set(t, communityTestRow, "")
			want := f.config(t)
			saves := *f.saves
			deliver(3, rest)
			if *f.saves == saves {
				t.Fatal("the generation after the manual step was not saved")
			}
			deliver(4, f.entries)
			if after := f.config(t); !reflect.DeepEqual(want, after) || recordsCommunity(f.journal(t, nil)) {
				t.Fatalf("the field is back:\n%v\n%v", want, after)
			}
		})
	}
}

// Somebody deleted the field by hand: the switch takes generations again, and
// the journal forgets the field, but only if the generation is confirmed.
func TestEVPNCommunityDeletedByHand(t *testing.T) {
	t.Parallel()
	f := newCommunityFixture(t)
	f.set(t, communityTestRow, "")
	before, records := f.config(t), f.journal(t, nil).Records
	if err := evpnOwnedPolicy(f.m, before, communityTestPeer); err != nil {
		t.Fatalf("the entries before the peer's own refuse it: %v", err)
	}
	r, err := f.engine.Apply(f.ctx, f.plan(2, func(ctx context.Context) error {
		return errors.Join(f.apply(f.entries)(ctx), errStop)
	}), "a")
	if err != nil || r.Outcome != txn.OutcomeRolledBack || !strings.HasSuffix(r.Reason, errStop.Error()) || strings.Contains(r.Reason, "network field removal") {
		t.Fatalf("%+v %v", r, err)
	}
	if !reflect.DeepEqual(before, f.config(t)) || !reflect.DeepEqual(records, f.journal(t, nil).Records) {
		t.Fatal("not rolled back")
	}
	if r := f.deliver(t, 3, f.entries); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	if !reflect.DeepEqual(before, f.config(t)) || recordsCommunity(f.journal(t, nil)) {
		t.Fatal("CONFIG_DB changed, or the journal still records the field")
	}
	broken := withoutCommunity(before, communityTestRow)
	broken[communityTestRow]["route_map_in@"] = "FOREIGN"
	if evpnOwnedPolicy(f.m, broken, communityTestPeer) == nil {
		t.Fatal("another difference is accepted")
	}
}

// The cleanup passes the suite of the table groups: it is rolled back after a
// crash or a failed operation at any point.
func TestEVPNCommunityCleanupSuite(t *testing.T) {
	f := newCommunityFixture(t)
	seed := f.config(t)
	journal, err := os.ReadFile(filepath.Join(f.m.networkJournalDir, "network.json"))
	if err != nil {
		t.Fatal(err)
	}
	var peer *swtypes.NetworkRequest
	for _, r := range f.entries {
		if r.Kind == "EVPNPeer" {
			peer = r
		}
	}
	db := newVLANRedis(t)
	txntest.TestGroup(t, func(t *testing.T) *txntest.Switch {
		b, sw := newSuiteSwitch(t, db, seed)
		if err := os.WriteFile(filepath.Join(b.dir, "network.json"), journal, 0o600); err != nil {
			t.Fatal(err)
		}
		var m *SonicBackend
		sw.Open = func(t *testing.T) txn.Group {
			m = b.backend(t)
			g, err := m.NetworkTransactionGroup()
			if err != nil {
				t.Fatal(err)
			}
			return g
		}
		sw.Steps = []func(context.Context) error{func(ctx context.Context) error {
			if _, st := m.EnsureNetworkResource(ctx, peer); st != nil {
				return errors.New(st.Message)
			}
			row, err := db.HGetAll(t.Context(), communityTestRow).Result()
			if _, kept := row["send_community"]; kept || err != nil {
				return fmt.Errorf("the field is still there: %v %w", row, err)
			}
			return nil
		}}
		sw.Foreign = func(t *testing.T) {
			if err := db.HSet(t.Context(), communityTestRow, "weight", "7").Err(); err != nil {
				t.Fatal(err)
			}
		}
		return sw
	})
}
