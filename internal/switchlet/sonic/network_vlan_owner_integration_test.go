//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const switchletTestPortChannel = "switchlet-pc"

// switchletVLAN is the switchlet's request for a VLAN of the SwitchVLAN with
// the UID owner, or of a manager that names no owner. policy is Additive,
// Owned or Delete (Owned with deletionPolicy Delete).
func switchletVLAN(id uint32, owner, policy string, members ...string) *swtypes.NetworkRequest {
	r := networkVLANRequest(id, policy, members...)
	if policy == networkVLANDeletionDelete {
		r = networkVLANDeleteRequest(id, members...)
	}
	r.OwnerID = swtypes.SwitchletVLANOwnerID(id, owner)
	return r
}

// switchletGeneration runs what the switchlet does for a generation of the
// switchlet inside its transaction: prepare, delete the dropped claims, write
// the VLANs. claims are the claims of requests; every other record is dropped.
func switchletGeneration(ctx context.Context, m *SonicBackend, requests ...*swtypes.NetworkRequest) (blocked bool, err error) {
	held, err := m.NetworkClaims(ctx)
	if err != nil {
		return false, err
	}
	for _, r := range requests {
		delete(held, swtypes.ClaimID(r.Kind, r.OwnerID))
	}
	dropped := slices.Sorted(maps.Keys(held))
	settled, err := m.PrepareNetworkVLANs(ctx, requests, dropped)
	if err != nil {
		return false, err
	}
	// VLAN before PortChannel (networkDeleteOrder).
	slices.Reverse(dropped)
	for _, c := range dropped {
		if slices.Contains(settled, c) {
			continue
		}
		kind, owner := "VLAN", c[len("VLAN/"):]
		if c == swtypes.ClaimID("PortChannel", switchletTestPortChannel) {
			kind, owner = "PortChannel", switchletTestPortChannel
		}
		if err := m.DeleteNetworkClaim(ctx, kind, owner); IsDeleteBlocked(err) {
			blocked = true
		} else if err != nil {
			return blocked, err
		}
	}
	return blocked, networkVLANWrite(ctx, m, requests...)
}

func mustGeneration(t *testing.T, m *SonicBackend, requests ...*swtypes.NetworkRequest) {
	t.Helper()
	if blocked, err := switchletGeneration(txn.Within(t.Context()), m, requests...); err != nil || blocked {
		t.Fatalf("blocked %v: %v", blocked, err)
	}
}

// rolledBack runs a generation in the network table group, rolls it back and
// checks that CONFIG_DB and the network journal are as before.
func rolledBack(t *testing.T, b *suiteBackend, m *SonicBackend, requests ...*swtypes.NetworkRequest) {
	t.Helper()
	if err := b.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	g, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	before := networkVLANDeleteState(t, m)
	snap, err := g.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := switchletGeneration(txn.Within(t.Context()), m, requests...); err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(before, networkVLANDeleteState(t, m)) {
		t.Fatal("the generation changed nothing")
	}
	if err := g.Restore(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	if after := networkVLANDeleteState(t, m); !reflect.DeepEqual(before, after) {
		t.Fatalf("after the rollback:\n%v\nwant\n%v", after, before)
	}
}

func wantRows(t *testing.T, b *suiteBackend, rows map[string]bool) {
	t.Helper()
	for key, want := range rows {
		if b.has(key) != want {
			t.Errorf("%s: present %v, want %v", key, !want, want)
		}
	}
}

// addPortChannel records a port channel that the switchlet added.
func addPortChannel(t *testing.T, b *suiteBackend, m *SonicBackend) {
	t.Helper()
	fields := vlanChangeDB{"PORTCHANNEL|PortChannel1": {"admin_status": "up"}, "PORTCHANNEL_MEMBER|PortChannel1|Ethernet12": {"NULL": "NULL"}}
	for key, row := range fields {
		if err := b.db.HSet(t.Context(), key, row).Err(); err != nil {
			t.Fatal(err)
		}
	}
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err == nil {
		state.Records["PortChannel|PortChannel1"] = &networkRecord{Kind: "PortChannel", OwnerID: switchletTestPortChannel, Fields: fields, Owned: fields, Fingerprint: vlanAuthorityHash(fields)}
		err = storeNetworkJournal(j, state)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// The first everyday case of #140: one generation moves the untagged VLAN of
// a port, and its rollback moves it back. Foreign members stay.
func TestSwitchletMovesTheUntaggedVLAN(t *testing.T) {
	foreign := vlanChangeDB{"VLAN|Vlan10": {"vlanid": "10"}, "VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"}}
	b, m, _ := networkVLANFixture(t, foreign)
	mustGeneration(t, m, switchletVLAN(10, "a", "Owned", "Ethernet0=untagged"), switchletVLAN(20, "b", "Owned"))
	move := []*swtypes.NetworkRequest{switchletVLAN(10, "a", "Owned"), switchletVLAN(20, "b", "Owned", "Ethernet0=untagged")}
	rolledBack(t, b, m, move...)
	mustGeneration(t, m, move...)
	wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": false, "VLAN_MEMBER|Vlan20|Ethernet0": true, "VLAN_MEMBER|Vlan10|Ethernet8": true, "VLAN|Vlan10": true})
}

// The second everyday case: one generation deletes a port channel and takes
// it out of its VLAN. The member goes first, and SONiC has taken it out
// before the port channel is deleted.
func TestSwitchletDeletesAPortChannelOfAVLAN(t *testing.T) {
	b, m, appl := networkVLANFixture(t, nil)
	addPortChannel(t, b, m)
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, switchletVLAN(10, "a", "Owned", "PortChannel1=tagged", "Ethernet0=tagged")); err != nil {
		t.Fatal(err)
	}
	gen := switchletVLAN(10, "a", "Owned", "Ethernet0=tagged")
	rolledBack(t, b, m, gen)

	// SONiC has it until the test takes it out.
	for key, field := range map[string]string{"VLAN_TABLE:Vlan10": "admin_status", "VLAN_MEMBER_TABLE:Vlan10:PortChannel1": "tagging_mode"} {
		if err := appl.HSet(ctx, key, field, "tagged").Err(); err != nil {
			t.Fatal(err)
		}
	}
	early := make(chan bool, 1)
	go func() {
		for b.has("VLAN_MEMBER|Vlan10|PortChannel1") {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		early <- !b.has("PORTCHANNEL|PortChannel1")
		_ = appl.Del(context.Background(), "VLAN_MEMBER_TABLE:Vlan10:PortChannel1").Err()
	}()
	mustGeneration(t, m, gen)
	if <-early {
		t.Error("the port channel was deleted before SONiC took it out of the VLAN")
	}
	wantRows(t, b, map[string]bool{"PORTCHANNEL|PortChannel1": false, "VLAN_MEMBER|Vlan10|PortChannel1": false, "VLAN_MEMBER|Vlan10|Ethernet0": true})

	// While the VLAN lists it, or somebody else added it, the port channel
	// is not deleted and nothing is removed.
	addPortChannel(t, b, m)
	if err := b.db.HSet(ctx, "VLAN_MEMBER|Vlan10|PortChannel1", "tagging_mode", "tagged").Err(); err != nil {
		t.Fatal(err)
	}
	if blocked, err := switchletGeneration(ctx, m, gen); err != nil || !blocked {
		t.Fatalf("a foreign membership: blocked %v, %v", blocked, err)
	}
	wantRows(t, b, map[string]bool{"PORTCHANNEL|PortChannel1": true, "VLAN_MEMBER|Vlan10|PortChannel1": true})
}

// SONiC that does not take the port channel out in time makes the generation
// not ready: it is rolled back and tried again, not latched.
func TestSwitchletPortChannelRemovalTimeoutIsNotReady(t *testing.T) {
	b, m, appl := networkVLANFixture(t, nil)
	addPortChannel(t, b, m)
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, switchletVLAN(10, "a", "Owned", "PortChannel1=tagged")); err != nil {
		t.Fatal(err)
	}
	for key, field := range map[string]string{"VLAN_TABLE:Vlan10": "admin_status", "VLAN_MEMBER_TABLE:Vlan10:PortChannel1": "tagging_mode"} {
		if err := appl.HSet(ctx, key, field, "tagged").Err(); err != nil {
			t.Fatal(err)
		}
	}
	wait := networkVLANMoveWait
	networkVLANMoveWait = 300 * time.Millisecond
	t.Cleanup(func() { networkVLANMoveWait = wait })
	if _, err := switchletGeneration(ctx, m, switchletVLAN(10, "a", "Owned")); !errors.Is(err, txn.ErrNotReady) {
		t.Fatalf("got %v", err)
	}
	wantRows(t, b, map[string]bool{"PORTCHANNEL|PortChannel1": true})
}

// Records under the VLAN's own key, which every earlier switchlet wrote.
func TestSwitchletVLANRecordsWithoutAnOwner(t *testing.T) {
	setup := func(t *testing.T) (*suiteBackend, *SonicBackend) {
		b, m, _ := networkVLANFixture(t, vlanChangeDB{"VLAN|Vlan10": {"vlanid": "10"}, "VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"}})
		mustGeneration(t, m, switchletVLAN(10, "", "Additive", "Ethernet0=untagged", "Ethernet4=tagged", "Ethernet8=tagged"))
		return b, m
	}
	t.Run("adopted, then removed", func(t *testing.T) {
		b, m := setup(t)
		owner := swtypes.SwitchletVLANOwnerID(10, "a")
		if err := m.AdoptNetworkVLANOwners(t.Context(), []NetworkVLANOwner{{ID: 10, Owner: owner}, {ID: 11, Owner: "switchlet-x"}}); err != nil {
			t.Fatal(err)
		}
		if claims, err := m.NetworkClaims(t.Context()); err != nil || !claims["VLAN/"+owner] || len(claims) != 1 {
			t.Fatalf("claims %v %v", claims, err)
		}
		gone := switchletVLAN(10, "a", "Owned", "Ethernet4=tagged")
		rolledBack(t, b, m, gone)
		mustGeneration(t, m, gone)
		// Ethernet8 was there before.
		wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": false, "VLAN_MEMBER|Vlan10|Ethernet4": true, "VLAN_MEMBER|Vlan10|Ethernet8": true})
	})
	t.Run("first generation with an owner", func(t *testing.T) {
		b, m := setup(t)
		// Which SwitchVLAN added Ethernet0 is not recorded: it stays.
		first := switchletVLAN(10, "a", "Owned", "Ethernet4=tagged")
		rolledBack(t, b, m, first)
		mustGeneration(t, m, first)
		wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": true, "VLAN_MEMBER|Vlan10|Ethernet4": true})
		// Ethernet4 is still owned, Ethernet0 is foreign from now on.
		mustGeneration(t, m, switchletVLAN(10, "a", "Owned"))
		wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": true, "VLAN_MEMBER|Vlan10|Ethernet4": false})
	})
	t.Run("back to a manager without owners", func(t *testing.T) {
		b, m := setup(t)
		mustGeneration(t, m, switchletVLAN(10, "a", "Owned", "Ethernet0=untagged"))
		mustGeneration(t, m, switchletVLAN(10, "", "Additive"))
		mustGeneration(t, m, switchletVLAN(10, "", "Additive"))
		wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": true, "VLAN|Vlan10": true})
	})
}

// A SwitchVLAN that replaces another one with the same VLAN ID in one
// generation never inherits the members of the earlier one.
func TestSwitchletVLANOfAnotherSwitchVLAN(t *testing.T) {
	for policy, removed := range map[string]bool{"Delete": true, "Owned": false, "Additive": false} {
		t.Run(policy, func(t *testing.T) {
			b, m, _ := networkVLANFixture(t, nil)
			mustGeneration(t, m, switchletVLAN(10, "a", policy, "Ethernet0=untagged", "Ethernet4=tagged"))
			if err := b.db.HSet(t.Context(), "VLAN_MEMBER|Vlan10|Ethernet8", "tagging_mode", "tagged").Err(); err != nil {
				t.Fatal(err)
			}
			second := switchletVLAN(10, "b", "Owned", "Ethernet4=tagged", "Ethernet12=tagged")
			rolledBack(t, b, m, second)
			mustGeneration(t, m, second)
			// deletionPolicy Delete of the first removes what it added and
			// the second does not list; Orphan leaves it.
			wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": !removed, "VLAN_MEMBER|Vlan10|Ethernet4": true, "VLAN_MEMBER|Vlan10|Ethernet8": true, "VLAN_MEMBER|Vlan10|Ethernet12": true})
			// The second removes only its own members, which are those of
			// both only if they would have been deleted with the first.
			mustGeneration(t, m, switchletVLAN(10, "b", "Owned"))
			wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": !removed, "VLAN_MEMBER|Vlan10|Ethernet4": !removed, "VLAN_MEMBER|Vlan10|Ethernet8": true, "VLAN_MEMBER|Vlan10|Ethernet12": false})
		})
	}
}

// With an unknown ownership the claim of the replaced SwitchVLAN is not
// dropped, and nothing is removed for it. Records that no switchlet
// wrote are never passed on.
func TestSwitchletVLANSuccessionNeedsTheDroppedClaim(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	mustGeneration(t, m, switchletVLAN(10, "a", "Delete", "Ethernet0=untagged"))
	second := switchletVLAN(10, "b", "Owned")
	if _, err := m.PrepareNetworkVLANs(ctx, []*swtypes.NetworkRequest{second}, nil); err != nil {
		t.Fatal(err)
	}
	if err := networkVLANWrite(ctx, m, second); err != nil {
		t.Fatal(err)
	}
	wantRows(t, b, map[string]bool{"VLAN_MEMBER|Vlan10|Ethernet0": true})

	foreign := networkVLANRequest(20, "Owned", "Ethernet4=tagged")
	if err := networkVLANEnsure(ctx, m, foreign); err != nil {
		t.Fatal(err)
	}
	if settled, err := m.PrepareNetworkVLANs(ctx, []*swtypes.NetworkRequest{switchletVLAN(20, "b", "Owned")}, []string{"VLAN/" + foreign.OwnerID}); err != nil || len(settled) != 0 {
		t.Fatalf("settled %v: %v", settled, err)
	}
	if err := networkVLANWrite(ctx, m, switchletVLAN(20, "b", "Owned")); err == nil {
		t.Fatal("took over a VLAN that no switchlet owns")
	}
}

// The members that are read back are those of CONFIG_DB and those that SONiC
// has not taken out yet.
func TestNetworkVLANMembers(t *testing.T) {
	_, m, appl := networkVLANFixture(t, vlanChangeDB{"VLAN|Vlan10": {"vlanid": "10"}, "VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"},
		"VLAN|Vlan100": {"vlanid": "100"}, "VLAN_MEMBER|Vlan100|Ethernet4": {"tagging_mode": "tagged"}})
	for key, field := range map[string]string{"VLAN_TABLE:Vlan10": "admin_status", "VLAN_MEMBER_TABLE:Vlan10:Ethernet0": "tagging_mode"} {
		if err := appl.HSet(t.Context(), key, field, "untagged").Err(); err != nil {
			t.Fatal(err)
		}
	}
	got, err := m.NetworkVLANMembers(t.Context(), []uint32{10, 20})
	want := map[uint32]map[string]string{10: {"Ethernet0": "untagged", "Ethernet8": "tagged"}, 20: {}}
	if a, _ := json.Marshal(got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s %v", a, err)
	}
}
