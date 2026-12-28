// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// vlanOwnerBackend keeps VLAN records by owner, in applied, and reports what
// PrepareNetworkVLANs was asked.
type vlanOwnerBackend struct {
	*ownBackend
	settle  []string
	order   []string
	dropped []string
	owners  []string
	members map[uint32]map[string]string
}

func (b *vlanOwnerBackend) NetworkClaims(context.Context) (map[string]bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]bool{}
	for owner, ok := range b.applied {
		if ok {
			out[swtypes.ClaimID("VLAN", owner)] = true
		}
	}
	return out, nil
}

func (b *vlanOwnerBackend) DeleteNetworkClaim(ctx context.Context, kind, owner string) error {
	b.order = append(b.order, "delete "+owner)
	return b.ownBackend.DeleteNetworkClaim(ctx, kind, owner)
}

func (b *vlanOwnerBackend) PrepareNetworkVLANs(ctx context.Context, requests []*swtypes.NetworkRequest, dropped []string) ([]string, error) {
	if err := b.guard(ctx); err != nil {
		return nil, err
	}
	b.order = append(b.order, "prepare")
	b.owners, b.dropped = nil, slices.Clone(dropped)
	for _, r := range requests {
		b.owners = append(b.owners, r.OwnerID)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.settle {
		delete(b.applied, strings.TrimPrefix(c, "VLAN/"))
	}
	return b.settle, nil
}

func (b *vlanOwnerBackend) AdoptNetworkVLANOwners(ctx context.Context, owners []sonic.NetworkVLANOwner) error {
	if err := b.guard(ctx); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, o := range owners {
		if own := swtypes.SwitchletVLANOwnerID(o.ID, ""); b.applied[own] {
			delete(b.applied, own)
			b.applied[o.Owner] = true
		}
	}
	return nil
}

func (b *vlanOwnerBackend) NetworkVLANMembers(_ context.Context, ids []uint32) (map[uint32]map[string]string, error) {
	out := map[uint32]map[string]string{}
	for _, id := range ids {
		out[id] = b.members[id]
	}
	return out, nil
}

func vlanGeneration(generation int64, claims []string, owners ...string) *pb.ApplySwitchConfigRequest {
	r := ownedRequest(generation, claims, owners...)
	for _, e := range r.GetEntries() {
		e.GetNetwork().Kind = "VLAN"
	}
	return r
}

// The VLANs are prepared before the dropped claims are deleted, only for
// owners of the switchlet, and a claim that the preparation settled is not
// deleted: its VLAN goes on under another owner.
func TestSwitchletVLANsArePreparedBeforeTheDeletes(t *testing.T) {
	s, own, _, path := ownServer(t)
	b := &vlanOwnerBackend{ownBackend: own}
	s.SwitchBackend = b
	s.writes, _ = ceiling.Parse("base,network")
	a10, b10, a20 := swtypes.SwitchletVLANOwnerID(10, "a"), swtypes.SwitchletVLANOwnerID(10, "b"), swtypes.SwitchletVLANOwnerID(20, "a")
	apply(t, s, vlanGeneration(1, []string{"VLAN/" + a10, "VLAN/" + a20}, a10, a20))
	b.order, b.settle = nil, []string{"VLAN/" + a10}
	apply(t, s, vlanGeneration(2, []string{"VLAN/" + b10, "VLAN/foreign"}, b10, "foreign"))
	if !slices.Equal(b.order, []string{"prepare", "delete " + a20}) || !slices.Equal(b.owners, []string{b10}) {
		t.Fatalf("order %v, prepared %v", b.order, b.owners)
	}
	want := []string{"VLAN/" + a10, "VLAN/" + a20}
	slices.Sort(want)
	if got := slices.Sorted(slices.Values(b.dropped)); !slices.Equal(got, want) {
		t.Fatalf("dropped %v, want %v", got, want)
	}
	if got := recordedClaims(t, path); slices.Contains(got, "VLAN/"+a10) || !slices.Contains(got, "VLAN/"+b10) {
		t.Fatalf("recorded %v", got)
	}
	// A VLAN no switchlet owns is not touched.
	b.order, b.settle = nil, nil
	apply(t, s, vlanGeneration(3, []string{"VLAN/" + b10, "VLAN/foreign"}, "foreign"))
	if len(b.order) != 0 {
		t.Fatalf("prepared for a foreign VLAN: %v", b.order)
	}
}

// Adoption changes the owner in the network journal and in the ownership
// record, for the applied generation only and never during a transaction, and
// finishes an adoption that was cut off between the two.
func TestAdoptVLANOwners(t *testing.T) {
	s, own, _, path := ownServer(t)
	b := &vlanOwnerBackend{ownBackend: own, members: map[uint32]map[string]string{10: {"Ethernet4": "tagged", "Ethernet0": "untagged"}}}
	s.SwitchBackend = b
	s.writes, _ = ceiling.Parse("base,network")
	a := newSwitchletApplier(s, s.writes)
	own10, own20 := swtypes.SwitchletVLANOwnerID(10, ""), swtypes.SwitchletVLANOwnerID(20, "")
	r1 := vlanGeneration(1, []string{"VLAN/" + own10, "VLAN/" + own20}, own10, own20)
	apply(t, s, r1)
	uid := r1.GetSwitchConfigUid()
	to := swtypes.SwitchletVLANOwnerID(10, "a")
	owners := []switchlet.VLANOwner{{ID: 10, Owner: to}}

	if err := a.AdoptVLANOwners(t.Context(), uid, 2, owners); err == nil {
		t.Fatal("adopted for a generation that is not applied")
	}
	if err := a.AdoptVLANOwners(t.Context(), "other", 1, owners); err == nil {
		t.Fatal("adopted for another SwitchConfig")
	}
	r2 := vlanGeneration(2, []string{"VLAN/" + own10, "VLAN/" + own20}, own10)
	if _, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), r2); err != nil {
		t.Fatal(err)
	}
	if err := a.AdoptVLANOwners(t.Context(), uid, 1, owners); err == nil {
		t.Fatal("adopted during a transaction")
	}
	if _, err := a.VLANMembers(t.Context(), uid, 1, []uint32{10}); err == nil {
		t.Fatal("read the members during a transaction")
	}
	if !b.applied[own10] || b.applied[to] {
		t.Fatalf("a refused adoption changed the records: %v", b.applied)
	}
	if out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), r2); err != nil || out.GetStatus().GetCode() != 0 {
		t.Fatalf("confirm: %+v %v", out, err)
	}

	// Cut off after the journal: only the ownership record is left to do.
	if err := b.AdoptNetworkVLANOwners(t.Context(), []sonic.NetworkVLANOwner{{ID: 10, Owner: to}}); err != nil {
		t.Fatal(err)
	}
	want := slices.Sorted(slices.Values([]string{"VLAN/" + to, "VLAN/" + own20}))
	for range 2 {
		if err := a.AdoptVLANOwners(t.Context(), uid, 2, owners); err != nil {
			t.Fatal(err)
		}
		if got := slices.Sorted(slices.Values(recordedClaims(t, path))); !slices.Equal(got, want) {
			t.Fatalf("recorded %v, want %v", got, want)
		}
	}

	got, err := a.VLANMembers(t.Context(), uid, 2, []uint32{10, 20})
	if err != nil || !reflect.DeepEqual(got, []api.SwitchConfigVLANStatus{
		{ID: 10, Members: []api.SwitchVLANObservedMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}, {InterfaceName: "Ethernet4", TaggingMode: "tagged"}}}, {ID: 20},
	}) {
		t.Fatalf("%+v %v", got, err)
	}
}

// A preparation that fails rolls the generation back before any delete.
func TestSwitchletVLANPreparationFails(t *testing.T) {
	s, own, _, _ := ownServer(t)
	b := &failingVLANBackend{&vlanOwnerBackend{ownBackend: own}}
	s.SwitchBackend = b
	s.writes, _ = ceiling.Parse("base,network")
	owner := swtypes.SwitchletVLANOwnerID(10, "a")
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), vlanGeneration(1, []string{"VLAN/" + owner}, owner))
	if err != nil {
		t.Fatal(err)
	}
	if out.GetStatus().GetCode() == 0 || !strings.Contains(out.GetStatus().GetMessage(), "prepare the VLANs: held up") || len(own.ensured) != 0 || len(own.deletes) != 0 {
		t.Fatalf("%+v, wrote %v, deleted %v", out, own.ensured, own.deletes)
	}
}

type failingVLANBackend struct{ *vlanOwnerBackend }

func (*failingVLANBackend) PrepareNetworkVLANs(context.Context, []*swtypes.NetworkRequest, []string) ([]string, error) {
	return nil, errors.New("held up")
}
