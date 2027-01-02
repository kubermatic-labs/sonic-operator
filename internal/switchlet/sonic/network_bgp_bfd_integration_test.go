//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/txntest"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// bfdLocalAddress is the address of Ethernet0 in evpnTestDB.
const bfdLocalAddress = "198.51.100.1"

type bfdFixture struct {
	t      *testing.T
	k      *kindTransaction
	frr    *simulatedFRR
	ctx    context.Context
	number int64
}

// newBFDFixture is a switch with one peer that is Up, without BFD.
func newBFDFixture(t *testing.T) *bfdFixture {
	k, frr := firstBootFixture(t)
	f := &bfdFixture{t: t, k: k, frr: frr, ctx: frr.context(t.Context())}
	f.applied("Up", nil)
	return f
}

func (f *bfdFixture) entries(state string, bfd *api.BGPPeerBFD) []*swtypes.NetworkRequest {
	return firstBootEntries(f.t, state, func(s *api.SwitchConfigSpec) {
		s.VLANs, s.VXLAN, s.EVPNPeers = nil, nil, nil
		// Not the /32 of the loopback: the firewall of SONiC drops its BFD.
		s.BGPPeers[0].LocalAddress = bfdLocalAddress
		s.BGPPeers[0].BFD = bfd
	})
}

// start applies the next generation, and does not confirm it.
func (f *bfdFixture) start(state string, bfd *api.BGPPeerBFD) (txn.Report, txn.Plan) {
	f.t.Helper()
	f.number++
	plan := f.k.plan(f.number, func(ctx context.Context) error { return applyStaged(ctx, f.k.m, f.entries(state, bfd), -1) })
	r, err := f.k.engine.Apply(f.ctx, plan, fmt.Sprint(f.number, "a"))
	if err != nil {
		f.t.Fatal(err)
	}
	return r, plan
}

func (f *bfdFixture) applied(state string, bfd *api.BGPPeerBFD) {
	f.t.Helper()
	saves := *f.k.saves
	r, plan := f.start(state, bfd)
	if r.Outcome != txn.OutcomeAwaitingConfirmation || *f.k.saves != saves {
		f.t.Fatalf("%+v, %d saves", r, *f.k.saves-saves)
	}
	r, err := f.k.engine.Apply(f.ctx, plan, fmt.Sprint(f.number, "b"))
	if err != nil || r.Outcome != txn.OutcomeApplied {
		f.t.Fatalf("%+v %v", r, err)
	}
	for _, e := range f.entries(state, bfd) {
		if out, st := f.k.m.GetNetworkResource(f.ctx, e); st != nil || !out.ConfigurationVerified || !out.RuntimeVerified {
			f.t.Fatalf("%s: %+v %v", e.Kind, out, st)
		}
	}
}

// refused applies a generation that must change nothing.
func (f *bfdFixture) refused(state string, bfd *api.BGPPeerBFD, reason string) {
	f.t.Helper()
	before := f.k.config(f.t)
	r, _ := f.start(state, bfd)
	if r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, reason) {
		f.t.Fatalf("%+v", r)
	}
	if !reflect.DeepEqual(before, f.k.config(f.t)) {
		f.t.Fatal("a refused generation changed the switch")
	}
}

// set sets fields of a row by hand, or removes those with the value "".
func (f *bfdFixture) set(key string, fields map[string]string) {
	f.t.Helper()
	db := f.k.m.clientPool["CONFIG_DB"]
	for field, value := range fields {
		var err error
		if value == "" {
			err = db.HDel(f.t.Context(), key, field).Err()
		} else {
			err = db.HSet(f.t.Context(), key, field, value).Err()
		}
		if err != nil {
			f.t.Fatal(err)
		}
	}
}

// timers returns the peer's own keepalive and hold time in CONFIG_DB.
func (f *bfdFixture) timers() string {
	row := f.k.config(f.t)[bfdPeerKey]
	return row["keepalive"] + "/" + row["holdtime"]
}

func (f *bfdFixture) hasTimers(want string) {
	f.t.Helper()
	if got := f.timers(); got != want {
		f.t.Fatalf("the peer has the timers %s, not %s", got, want)
	}
}

func (f *bfdFixture) field() string {
	v, ok := f.k.config(f.t)[bfdPeerKey]["bfd"]
	if !ok {
		return "absent"
	}
	return v
}

// BFD is turned on and off while the peer is Up. The peer is never shut
// down for it, and while its BFD session is up it is not turned off.
func TestBGPPeerBFDOnRunningPeer(t *testing.T) {
	f := newBFDFixture(t)
	on := &api.BGPPeerBFD{Enabled: true}

	f.frr.noBFDD = true
	f.refused("Up", on, "needs bfdd")
	f.frr.noBFDD = false

	f.applied("Up", on)
	if f.field() != "true" {
		t.Fatalf("bfd %s", f.field())
	}
	f.frr.bfd = `[{"peer":"192.0.2.2","vrf":"default","status":"up"}]`
	f.refused("Up", &api.BGPPeerBFD{}, "its BFD session is up")
	f.refused("Up", nil, "its BFD session is up")
	if f.frr.stopped {
		t.Fatal("the peer was shut down")
	}

	// The neighbor has no BFD (any more): turning it off ends nothing. Leaving
	// the field out means the same as false.
	f.frr.bfd = `[{"peer":"192.0.2.2","vrf":"default","status":"down"}]`
	f.applied("Up", nil)
	if f.field() != "false" || f.frr.stopped {
		t.Fatalf("bfd %s, shut down %v", f.field(), f.frr.stopped)
	}
	f.applied("Up", on)

	// The way out that the refusal names.
	f.frr.bfd = `[{"peer":"192.0.2.2","vrf":"default","status":"up"}]`
	f.applied("Down", on)
	f.applied("Down", &api.BGPPeerBFD{})
	f.applied("Up", &api.BGPPeerBFD{})
	if f.field() != "false" {
		t.Fatalf("bfd %s", f.field())
	}
}

// A generation that turned BFD on and is not confirmed is rolled back to the
// peer as it was, and is never saved.
func TestBGPPeerBFDRollsBack(t *testing.T) {
	f := newBFDFixture(t)
	before, saves := f.k.config(t), *f.k.saves
	r, _ := f.start("Up", &api.BGPPeerBFD{Enabled: true})
	if r.Outcome != txn.OutcomeAwaitingConfirmation || f.field() != "true" {
		t.Fatalf("%+v, bfd %s", r, f.field())
	}
	f.k.clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := f.k.engine.Expire(f.ctx); !done || err != nil {
		t.Fatal(done, err)
	}
	if after := f.k.config(t); !reflect.DeepEqual(before, after) || *f.k.saves != saves {
		t.Fatalf("not rolled back, %d saves:\n%v\n%v", *f.k.saves-saves, before, after)
	}
}

// BFD that somebody else configured stays as long as the peer does not
// declare it, and is not changed even if the peer does.
func TestBGPPeerBFDForeign(t *testing.T) {
	f := newBFDFixture(t)
	set := func(v string) {
		if err := f.k.m.clientPool["CONFIG_DB"].HSet(t.Context(), bfdPeerKey, "bfd", v).Err(); err != nil {
			t.Fatal(err)
		}
	}
	set("true")
	f.applied("Up", nil)
	if f.field() != "true" {
		t.Fatalf("bfd %s", f.field())
	}
	f.refused("Up", &api.BGPPeerBFD{}, "")
	f.applied("Up", &api.BGPPeerBFD{Enabled: true})
	if f.field() != "true" {
		t.Fatalf("bfd %s", f.field())
	}
}

// adopt makes the switch forget that the operator wrote its network
// configuration, and adopts it again, as for an existing configuration.
func (f *bfdFixture) adopt(state string) {
	f.t.Helper()
	journal, unlock, err := f.k.m.lockNetworkWriters(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	err = storeNetworkJournal(journal, &networkJournalState{Version: 1, Records: map[string]*networkRecord{}})
	unlock()
	if err != nil {
		f.t.Fatal(err)
	}
	f.applied(state, nil)
	if owned := f.peerRecord().Owned[bfdPeerKey]; len(owned) != 0 {
		f.t.Fatalf("not adopted: %v", owned)
	}
}

func (f *bfdFixture) peerRecord() *networkRecord {
	f.t.Helper()
	journal, unlock, err := f.k.m.lockNetworkWriters(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	defer unlock()
	state, err := loadNetworkJournal(journal)
	if err != nil {
		f.t.Fatal(err)
	}
	return state.Records["BGPPeer|default|192.0.2.2"]
}

// The documented way to turn BFD off works for an adopted peer, too (#412).
func TestBGPPeerBFDOffOnAdoptedPeer(t *testing.T) {
	f := newBFDFixture(t)
	f.adopt("Up")
	on, off := &api.BGPPeerBFD{Enabled: true}, &api.BGPPeerBFD{}
	f.applied("Up", on)
	f.frr.bfd = `[{"peer":"192.0.2.2","vrf":"default","status":"up"}]`
	f.refused("Up", off, "its BFD session is up")

	// Not confirmed: the peer is enabled again, and the field is not the
	// operator's.
	before := f.k.config(t)
	if r, _ := f.start("Down", on); r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v", r)
	}
	f.k.clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := f.k.engine.Expire(f.ctx); !done || err != nil {
		t.Fatal(done, err)
	}
	if after := f.k.config(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("not rolled back:\n%v\n%v", before, after)
	}
	if _, ours := f.peerRecord().Owned[bfdPeerKey][bgpAdminStatus]; ours {
		t.Fatal("the rollback kept the ownership of admin_status")
	}

	f.applied("Down", on)
	f.applied("Down", off)
	f.applied("Up", off)
	f.hasTimers("/")
	if row := f.k.config(t)[bfdPeerKey]; row["bfd"] != "false" || row[bgpAdminStatus] != bgpAdminUp {
		t.Fatalf("%v", row)
	}
}

// An admin state that the operator did not write is replaced only if the
// resource declared it before, and nobody changed it since.
func TestBGPPeerForeignAdminState(t *testing.T) {
	t.Run("up on the switch, first declared Down", func(t *testing.T) {
		f := newBFDFixture(t)
		f.adopt("Up")
		f.forget("BGPPeer|default|192.0.2.2")
		f.refused("Down", nil, bfdPeerKey+" has admin_status=\"up\"")
	})
	t.Run("down on the switch, first declared Up", func(t *testing.T) {
		f := newBFDFixture(t)
		f.applied("Down", nil)
		f.forget("BGPPeer|default|192.0.2.2")
		f.refused("Up", nil, "first set adminState to the state on the switch")
		f.applied("Down", nil)
		f.applied("Up", nil)
	})
	t.Run("changed by hand", func(t *testing.T) {
		f := newBFDFixture(t)
		f.adopt("Up")
		f.set(bfdPeerKey, map[string]string{bgpAdminStatus: bgpAdminDown})
		f.refused("Up", nil, bfdPeerKey+" has admin_status=\"down\"")
		f.applied("Down", nil)
		f.applied("Up", nil)
	})
}

// forget drops one record of the network journal.
func (f *bfdFixture) forget(identity string) {
	f.t.Helper()
	journal, unlock, err := f.k.m.lockNetworkWriters(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	defer unlock()
	state, err := loadNetworkJournal(journal)
	if err != nil {
		f.t.Fatal(err)
	}
	delete(state.Records, identity)
	if err := storeNetworkJournal(journal, state); err != nil {
		f.t.Fatal(err)
	}
}

// BFD on a local address whose packets SONiC's firewall drops is refused, and
// nothing is written. BFD that an older switchlet turned on there stays
// applicable, and can be turned off (#411).
func TestBGPPeerBFDFirewalled(t *testing.T) {
	f := newBFDFixture(t)
	on := &api.BGPPeerBFD{Enabled: true}
	f.applied("Up", on)
	f.applied("Up", nil)
	// The network address of a second subnet: caclmgrd drops it everywhere.
	const blocked = "LOOPBACK_INTERFACE|Loopback9|" + bfdLocalAddress + "/32"
	f.set(blocked, map[string]string{"NULL": "NULL"})
	f.refused("Up", on, "because of "+blocked)
	f.set(blocked, map[string]string{"NULL": ""})
	f.applied("Up", on)
	f.set(blocked, map[string]string{"NULL": "NULL"})
	f.applied("Up", on)
	f.applied("Up", nil)
}

// BFD needs a hold time of the peer itself, or FRR 10.4.1 acts on it 30 s late.
// The switchlet writes the timers in effect together with BFD, keeps them
// while BFD is on, and takes them away with it, without a shutdown.
func TestBGPPeerBFDTimers(t *testing.T) {
	for name, c := range map[string]struct {
		global map[string]string
		want   string
	}{
		"defaults":                 {nil, "60/180"},
		"of the instance":          {map[string]string{"keepalive": "10", "holdtime": "30"}, "10/30"},
		"one alone does not count": {map[string]string{"holdtime": "30"}, "60/180"},
		"keepalive as FRR has it":  {map[string]string{"keepalive": "60", "holdtime": "30"}, "10/30"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBFDFixture(t)
			on := &api.BGPPeerBFD{Enabled: true}
			f.set("BGP_GLOBALS|default", c.global)
			before := f.k.config(t)
			f.applied("Up", on)
			f.hasTimers(c.want)
			// They stay as written, also if the instance gets others.
			f.set("BGP_GLOBALS|default", map[string]string{"keepalive": "7", "holdtime": "21"})
			f.applied("Up", on)
			f.hasTimers(c.want)
			f.set("BGP_GLOBALS|default", map[string]string{"keepalive": c.global["keepalive"], "holdtime": c.global["holdtime"]})

			f.applied("Up", nil)
			f.hasTimers("/")
			after := f.k.config(t)
			delete(after[bfdPeerKey], "bfd")
			if !reflect.DeepEqual(before, after) || f.frr.stopped {
				t.Fatalf("shut down %v:\n%v\n%v", f.frr.stopped, before, after)
			}
			f.applied("Up", &api.BGPPeerBFD{})
			f.applied("Up", on)
			f.hasTimers(c.want)
		})
	}
}

// Timers that the operator did not write are never changed, neither with BFD
// on nor off. If BFD cannot work with them, it is refused.
func TestBGPPeerBFDForeignTimers(t *testing.T) {
	f := newBFDFixture(t)
	on := &api.BGPPeerBFD{Enabled: true}
	timers := func(keepalive, holdtime string) {
		f.set(bfdPeerKey, map[string]string{"keepalive": keepalive, "holdtime": holdtime})
	}
	timers("0", "0")
	f.refused("Up", on, "hold time of at least 3")
	timers("", "9")
	f.refused("Up", on, "only one of keepalive and holdtime")
	timers("3", "")
	f.refused("Up", on, "only one of keepalive and holdtime")
	timers("3", "9")
	f.set("BGP_GLOBALS|default", map[string]string{"keepalive": "0", "holdtime": "0"})
	f.refused("Up", on, "BGP_GLOBALS|default has holdtime")
	f.set("BGP_GLOBALS|default", map[string]string{"keepalive": "", "holdtime": ""})

	f.applied("Up", on)
	f.hasTimers("3/9")
	timers("4", "12") // still theirs
	f.applied("Up", on)
	f.hasTimers("4/12")
	f.applied("Up", &api.BGPPeerBFD{})
	f.hasTimers("4/12")
}

// Somebody changed the timers that the operator wrote: they are neither
// overwritten nor removed. Removed ones are only forgotten.
func TestBGPPeerBFDTimersChangedByHand(t *testing.T) {
	f := newBFDFixture(t)
	on := &api.BGPPeerBFD{Enabled: true}
	f.applied("Up", on)
	f.set(bfdPeerKey, map[string]string{"holdtime": "90"})
	f.refused("Up", on, "")
	f.refused("Up", nil, "somebody changed keepalive or holdtime")
	f.set(bfdPeerKey, map[string]string{"keepalive": "", "holdtime": ""})
	f.applied("Up", on)
	f.hasTimers("60/180")
	f.set(bfdPeerKey, map[string]string{"keepalive": "", "holdtime": ""})
	f.applied("Up", nil)
	f.set(bfdPeerKey, map[string]string{"keepalive": "3", "holdtime": "9"})
	f.applied("Up", nil)
	f.hasTimers("3/9")
}

// A generation that turned BFD off is rolled back to the timers it removed.
func TestBGPPeerBFDOffRollsBack(t *testing.T) {
	f := newBFDFixture(t)
	f.applied("Up", &api.BGPPeerBFD{Enabled: true})
	before, saves := f.k.config(t), *f.k.saves
	r, _ := f.start("Up", nil)
	if r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v", r)
	}
	f.hasTimers("/")
	f.k.clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := f.k.engine.Expire(f.ctx); !done || err != nil {
		t.Fatal(done, err)
	}
	if after := f.k.config(t); !reflect.DeepEqual(before, after) || *f.k.saves != saves {
		t.Fatalf("not rolled back, %d saves:\n%v\n%v", *f.k.saves-saves, before, after)
	}
	f.applied("Up", nil)
	f.hasTimers("/")
}

// Turning BFD on and off passes the suite of the table groups: it is rolled
// back after a crash or a failed operation at any point.
func TestBGPPeerBFDSuite(t *testing.T) {
	for name, bfd := range map[string]*api.BGPPeerBFD{"on": {Enabled: true}, "off": nil} {
		t.Run(name, func(t *testing.T) {
			f := newBFDFixture(t)
			if bfd == nil {
				f.applied("Up", &api.BGPPeerBFD{Enabled: true})
			}
			seed := f.k.config(t)
			journal, err := os.ReadFile(filepath.Join(f.k.m.networkJournalDir, "network.json"))
			if err != nil {
				t.Fatal(err)
			}
			var peer *swtypes.NetworkRequest
			for _, r := range f.entries("Up", bfd) {
				if r.Kind == "BGPPeer" {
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
					frr := &simulatedFRR{t: t, m: &SonicBackend{clientPool: map[string]*redis.Client{"CONFIG_DB": db}}, ups: map[string]bool{}}
					if _, st := m.EnsureNetworkResource(frr.context(ctx), peer); st != nil {
						return errors.New(st.Message)
					}
					row, err := db.HGetAll(t.Context(), bfdPeerKey).Result()
					if _, has := row["holdtime"]; has != (bfd != nil) || err != nil {
						return fmt.Errorf("unexpected row: %v %w", row, err)
					}
					return nil
				}}
				sw.Foreign = func(t *testing.T) {
					if err := db.HSet(t.Context(), bfdPeerKey, "weight", "7").Err(); err != nil {
						t.Fatal(err)
					}
				}
				return sw
			})
		})
	}
}
