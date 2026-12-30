//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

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
