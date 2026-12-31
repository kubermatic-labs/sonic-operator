//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	claimVLANRow = "VLAN|Vlan10"
	claimMember0 = "VLAN_MEMBER|Vlan10|Ethernet0"
	claimMember4 = "VLAN_MEMBER|Vlan10|Ethernet4"
	claimMember8 = "VLAN_MEMBER|Vlan10|Ethernet8"
)

// adoptedVLAN is a switch with a VLAN somebody configured by hand, which the
// SwitchVLAN "a" adopted with deletionPolicy Delete.
func adoptedVLAN(t *testing.T) (*suiteBackend, *SonicBackend) {
	t.Helper()
	b, m, _ := networkVLANFixture(t, vlanChangeDB{
		claimVLANRow: {"vlanid": "10"}, claimMember0: {"tagging_mode": "untagged"}, claimMember4: {"tagging_mode": "tagged"},
	})
	mustGeneration(t, m, adoptedVLANRequest("Ethernet0=untagged", "Ethernet4=tagged"))
	return b, m
}

func adoptedVLANRequest(members ...string) *swtypes.NetworkRequest {
	return switchletVLAN(10, "a", networkVLANDeletionDelete, members...)
}

func vlanClaim(id uint32, owner string, members ...string) NetworkVLANClaim {
	c := NetworkVLANClaim{ID: id, Owner: swtypes.SwitchletVLANOwnerID(id, owner)}
	for _, m := range members {
		name, mode, _ := strings.Cut(m, "=")
		c.Members = append(c.Members, swtypes.VLANMember{InterfaceName: name, TaggingMode: mode})
	}
	return c
}

func adoptedClaim() NetworkVLANClaim {
	return vlanClaim(10, "a", "Ethernet0=untagged", "Ethernet4=tagged")
}

// claimVLANs claims while CONFIG_DB is marked initialized. The mark goes
// again: the suite's save writes hashes only.
func claimVLANs(t *testing.T, b *suiteBackend, m *SonicBackend, claims ...NetworkVLANClaim) (map[uint32][]string, error) {
	t.Helper()
	networkVLANForgetFixture(t, b)
	defer func() {
		if err := b.db.Del(context.Background(), "CONFIG_DB_INITIALIZED").Err(); err != nil {
			t.Error(err)
		}
	}()
	return m.ClaimNetworkVLANs(t.Context(), claims)
}

func mustClaim(t *testing.T, b *suiteBackend, m *SonicBackend, claims ...NetworkVLANClaim) map[uint32][]string {
	t.Helper()
	before := mustRunning(t, b)
	added, err := claimVLANs(t, b, m, claims...)
	if err != nil {
		t.Fatal(err)
	}
	if after := mustRunning(t, b); !reflect.DeepEqual(before, after) {
		t.Fatalf("a claim changed CONFIG_DB:\n%v\nwant\n%v", after, before)
	}
	return added
}

func ownedRows(t *testing.T, m *SonicBackend, identity string) []string {
	t.Helper()
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(state.Records[identity].Owned))
}

// changeRecords changes the network journal as another part of the operator
// would.
func changeRecords(t *testing.T, m *SonicBackend, change func(*networkJournalState)) {
	t.Helper()
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	change(state)
	if err := storeNetworkJournal(j, state); err != nil {
		t.Fatal(err)
	}
}

// An adopted VLAN and its members stay when Kubernetes drops them. Once they
// are claimed, a dropped member and then the VLAN are removed (#354).
func TestClaimedVLANIsRemovedLikeOneTheOperatorAdded(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		t.Run(map[bool]string{false: "not claimed", true: "claimed"}[claimed], func(t *testing.T) {
			b, m := adoptedVLAN(t)
			if claimed {
				if added := mustClaim(t, b, m, adoptedClaim()); !slices.Equal(added[10], []string{claimMember0, claimMember4, claimVLANRow}) {
					t.Fatalf("added %v", added)
				}
			}
			mustGeneration(t, m, adoptedVLANRequest("Ethernet0=untagged"))
			wantRows(t, b, map[string]bool{claimVLANRow: true, claimMember0: true, claimMember4: !claimed})
			mustGeneration(t, m)
			wantRows(t, b, map[string]bool{claimVLANRow: !claimed, claimMember0: !claimed, claimMember4: !claimed})
		})
	}
}

// Everything that makes the claim, the record and the switch differ refuses
// it, and changes neither a record nor CONFIG_DB. A second VLAN of the same
// claim that would be fine is not claimed either.
func TestClaimOfAVLANThatDiffersIsRefused(t *testing.T) {
	set := func(key, field, value string) func(*testing.T, *suiteBackend, *SonicBackend) {
		return func(t *testing.T, b *suiteBackend, _ *SonicBackend) {
			if err := b.db.HSet(t.Context(), key, field, value).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	del := func(key string) func(*testing.T, *suiteBackend, *SonicBackend) {
		return func(t *testing.T, b *suiteBackend, _ *SonicBackend) {
			if err := b.db.Del(t.Context(), key).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tt := range map[string]struct {
		change func(*testing.T, *suiteBackend, *SonicBackend)
		claim  NetworkVLANClaim
		text   string
	}{
		"a member added by hand":            {change: set(claimMember8, "tagging_mode", "tagged"), claim: adoptedClaim(), text: claimMember8 + " is on the switch and not in the SwitchVLAN"},
		"a member added by hand and named":  {change: set(claimMember8, "tagging_mode", "tagged"), claim: vlanClaim(10, "a", "Ethernet0=untagged", "Ethernet4=tagged", "Ethernet8=tagged"), text: "other rows than the claim names: " + claimMember8},
		"a member removed by hand":          {change: del(claimMember4), claim: adoptedClaim(), text: claimMember4 + " is not on the switch"},
		"another tagging mode":              {change: set(claimMember4, "tagging_mode", "untagged"), claim: adoptedClaim(), text: `tagging_mode "untagged" on the switch, not "tagged"`},
		"a foreign field on a member":       {change: set(claimMember4, "vendor", "x"), claim: adoptedClaim(), text: "has the field vendor"},
		"a foreign field on the VLAN":       {change: set(claimVLANRow, "dhcp_servers@", "10.0.0.1"), claim: adoptedClaim(), text: "has the field dhcp_servers@"},
		"the VLAN is gone":                  {change: del(claimVLANRow), claim: adoptedClaim(), text: claimVLANRow + " is not on the switch"},
		"a claim that misses a member":      {claim: vlanClaim(10, "a", "Ethernet0=untagged"), text: "other rows than the claim names: " + claimMember4},
		"a claim with another tagging mode": {claim: vlanClaim(10, "a", "Ethernet0=untagged", "Ethernet4=untagged"), text: "other rows than the claim names: " + claimMember4},
		"another SwitchVLAN":                {claim: vlanClaim(10, "b", "Ethernet0=untagged", "Ethernet4=tagged"), text: "no record of Vlan10"},
		"a VLAN the operator does not have": {claim: vlanClaim(30, "a"), text: "no record of Vlan30"},
		"a pending network operation": {claim: adoptedClaim(), text: "network operation VRF|VrfTest is pending", change: func(t *testing.T, _ *suiteBackend, m *SonicBackend) {
			fields := vlanChangeDB{"VRF|VrfTest": {"NULL": "NULL"}}
			changeRecords(t, m, func(state *networkJournalState) {
				state.Records["VRF|VrfTest"] = &networkRecord{Kind: "VRF", OwnerID: "uid-1", Pending: &networkPending{
					Request:    swtypes.NetworkRequest{Kind: "VRF", OwnerID: "uid-1", Spec: json.RawMessage(`{"name":"VrfTest"}`)},
					Activation: "Prepared", Before: vlanChangeDB{}, After: fields, Owned: fields, PreHash: strings.Repeat("a", 64), PostHash: strings.Repeat("b", 64),
				}}
			})
		}},
		"a pending artifact operation": {claim: adoptedClaim(), text: "finish it first", change: func(t *testing.T, _ *suiteBackend, m *SonicBackend) {
			m.artifactStateDir = filepath.Join(t.TempDir(), "artifact")
			if err := os.Mkdir(m.artifactStateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := artifactstate.Store(m.artifactStateDir, artifactstate.Reservation{Version: 1, Owner: "u", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: "Active"}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b, m := adoptedVLAN(t)
			if err := b.db.HSet(t.Context(), "VLAN|Vlan20", "vlanid", "20").Err(); err != nil {
				t.Fatal(err)
			}
			mustGeneration(t, m, adoptedVLANRequest("Ethernet0=untagged", "Ethernet4=tagged"), switchletVLAN(20, "a", networkVLANDeletionDelete))
			if tt.change != nil {
				tt.change(t, b, m)
			}
			running := mustRunning(t, b)
			_, err := claimVLANs(t, b, m, vlanClaim(20, "a"), tt.claim)
			if !errors.Is(err, ErrClaimRefused) || !strings.Contains(err.Error(), tt.text) {
				t.Fatalf("got %v, want a refusal with %q", err, tt.text)
			}
			if after := mustRunning(t, b); !reflect.DeepEqual(running, after) {
				t.Fatalf("a refused claim changed CONFIG_DB: %v", after)
			}
			for _, id := range []string{"VLAN|10", "VLAN|20"} {
				if rows := ownedRows(t, m, id); len(rows) != 0 {
					t.Fatalf("%s owns %v after a refused claim", id, rows)
				}
			}
		})
	}
}

// Nothing is claimed while a transaction is in flight, or while CONFIG_DB is
// loaded again: it may not have every foreign member yet.
func TestClaimOfAVLANWaitsForTheSwitch(t *testing.T) {
	_, m := adoptedVLAN(t)
	if _, err := m.ClaimNetworkVLANs(t.Context(), []NetworkVLANClaim{adoptedClaim()}); !errors.Is(err, ErrClaimRefused) || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("CONFIG_DB is not initialized: %v", err)
	}
	m.SetTransactionGuard(func(context.Context) error { return txn.ErrPending })
	if _, err := m.ClaimNetworkVLANs(t.Context(), []NetworkVLANClaim{adoptedClaim()}); !errors.Is(err, txn.ErrPending) {
		t.Fatalf("a transaction in flight: %v", err)
	}
	if rows := ownedRows(t, m, "VLAN|10"); len(rows) != 0 {
		t.Fatalf("owns %v", rows)
	}
}

// A member that somebody adds after the claim is theirs, and so is a claimed
// member that they changed: both stay, and block the delete of the VLAN.
func TestClaimOwnsOnlyWhatItNamed(t *testing.T) {
	b, m := adoptedVLAN(t)
	mustClaim(t, b, m, adoptedClaim())
	for key, mode := range map[string]string{claimMember8: "tagged", claimMember4: "untagged"} {
		if err := b.db.HSet(t.Context(), key, "tagging_mode", mode).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if blocked, err := switchletGeneration(txn.Within(t.Context()), m); err != nil || !blocked {
		t.Fatalf("blocked %v: %v", blocked, err)
	}
	wantRows(t, b, map[string]bool{claimVLANRow: true, claimMember0: true, claimMember4: true, claimMember8: true})
}

// The rollback of a generation that removes claimed rows puts back the rows
// and the claim, and a switchlet that starts again still has it. A repeated
// claim writes nothing.
func TestClaimSurvivesARollbackAndARestart(t *testing.T) {
	b, m := adoptedVLAN(t)
	mustClaim(t, b, m, adoptedClaim())
	all := []string{claimMember0, claimMember4, claimVLANRow}
	rolledBack(t, b, m, adoptedVLANRequest("Ethernet0=untagged"))
	rolledBack(t, b, m, switchletVLAN(20, "b", "Owned")) // deletes Vlan10
	if rows := ownedRows(t, m, "VLAN|10"); !slices.Equal(rows, all) {
		t.Fatalf("owned after the rollbacks: %v", rows)
	}

	again := b.backend(t)
	again.clientPool["APPL_DB"] = m.clientPool["APPL_DB"]
	file := filepath.Join(again.networkJournalDir, "network.json")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if added := mustClaim(t, b, again, adoptedClaim()); len(added[10]) != 0 {
		t.Fatalf("a repeated claim added %v", added)
	}
	if after, err := os.Stat(file); err != nil || !os.SameFile(before, after) {
		t.Fatalf("a repeated claim wrote the journal: %v", err)
	}
	mustGeneration(t, again)
	wantRows(t, b, map[string]bool{claimVLANRow: false, claimMember0: false, claimMember4: false})
}

// A stop before the record is replaced leaves the old record: nothing is
// owned, whatever the temporary file has, and the claim can be repeated. An
// error of the write leaves it too.
func TestClaimCutOffBeforeTheRecordIsReplaced(t *testing.T) {
	b, m := adoptedVLAN(t)
	dir := m.networkJournalDir
	old, err := os.ReadFile(filepath.Join(dir, "network.json"))
	if err != nil {
		t.Fatal(err)
	}
	// What a claim that finished would have written, cut off before the
	// rename: whole, and torn.
	mustClaim(t, b, m, adoptedClaim())
	written, err := os.ReadFile(filepath.Join(dir, "network.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tmp := range [][]byte{written, written[:len(written)/2]} {
		for name, data := range map[string][]byte{"network.json": old, "network.json.tmp": tmp} {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		again := b.backend(t)
		again.clientPool["APPL_DB"] = m.clientPool["APPL_DB"]
		if rows := ownedRows(t, again, "VLAN|10"); len(rows) != 0 {
			t.Fatalf("a claim that was cut off owns %v", rows)
		}
		if added := mustClaim(t, b, again, adoptedClaim()); len(added[10]) != 3 {
			t.Fatalf("the repeated claim added %v", added)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, "network.json"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory in the way of the temporary file fails the write.
	if err := os.MkdirAll(filepath.Join(dir, "network.json.tmp", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := claimVLANs(t, b, m, adoptedClaim()); err == nil || errors.Is(err, ErrClaimRefused) || errors.Is(err, ErrClaimUncertain) {
		t.Fatalf("a failed write: %v", err)
	}
	if now, err := os.ReadFile(filepath.Join(dir, "network.json")); err != nil || string(now) != string(old) {
		t.Fatalf("the failed write changed the journal: %v", err)
	}
}

// The journal is replaced by a rename, and the sync of its directory after it
// can still fail. The claim is in effect then, and its error says so. When the
// journal cannot be read back either, the error says that nobody knows. A
// repeated claim syncs first, and then finds the VLAN owned.
func TestClaimWhoseSyncFailsSaysThatItTookEffect(t *testing.T) {
	for name, tt := range map[string]struct {
		// after changes the journal file between the rename and the failure.
		after func(file string) error
		text  string
	}{
		"readable":   {func(string) error { return nil }, "the VLANs are recorded as the operator's"},
		"unreadable": {func(file string) error { return os.Chmod(file, 0o644) }, "may be the operator's already"}, // refused as insecure
		"gone":       {os.Remove, "may be the operator's already"},
	} {
		t.Run(name, func(t *testing.T) {
			b, m := adoptedVLAN(t)
			file := filepath.Join(m.networkJournalDir, "network.json")
			old, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			m.journalSync = func(*os.File) error {
				now, err := os.ReadFile(file)
				if err != nil || string(now) == string(old) {
					return err // the sync that comes with the lock
				}
				return errors.Join(syscall.EIO, tt.after(file))
			}
			_, err = claimVLANs(t, b, m, adoptedClaim())
			if !errors.Is(err, ErrClaimUncertain) || !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), tt.text) || !strings.Contains(err.Error(), "repeating it is safe") {
				t.Fatalf("got %v, want %q", err, tt.text)
			}
			if name == "gone" {
				// Without its record the VLAN is not the operator's to claim.
				m.journalSync = nil
				if _, err := claimVLANs(t, b, m, adoptedClaim()); !errors.Is(err, ErrClaimRefused) {
					t.Fatalf("a repeat without the record: %v", err)
				}
				return
			}
			if err := os.Chmod(file, 0o600); err != nil {
				t.Fatal(err)
			}
			// As long as the directory cannot be synced, a repeat does not
			// report success.
			if _, err := claimVLANs(t, b, m, adoptedClaim()); !errors.Is(err, syscall.EIO) {
				t.Fatalf("a repeat without a sync: %v", err)
			}
			if err := os.Chmod(file, 0o600); err != nil {
				t.Fatal(err)
			}
			m.journalSync = nil
			if added := mustClaim(t, b, m, adoptedClaim()); len(added[10]) != 0 {
				t.Fatalf("the repeated claim added %v", added)
			}
			mustGeneration(t, m)
			wantRows(t, b, map[string]bool{claimVLANRow: false, claimMember0: false, claimMember4: false})
		})
	}
}

// A field of the VLAN's row that another object of the operator holds, such as
// a DHCP relay, does not keep the VLAN from being claimed. It still blocks the
// delete until that object is gone.
func TestClaimOfAVLANWithARelayOfTheOperator(t *testing.T) {
	b, m := adoptedVLAN(t)
	changeRecords(t, m, func(state *networkJournalState) {
		// The kind does not matter here; a VLANs-only journal keeps it simple.
		other := *state.Records["VLAN|10"]
		other.Kind, other.OwnerID = "DHCPRelay", "relay"
		other.DeletionPolicy = ""
		other.Fields, other.Owned = vlanChangeDB{claimVLANRow: {"dhcp_servers@": "10.0.0.1"}}, vlanChangeDB{}
		state.Records["DHCPRelay|Vlan10"] = &other
	})
	set := func(servers string) {
		if err := b.db.HSet(t.Context(), claimVLANRow, "dhcp_servers@", servers).Err(); err != nil {
			t.Fatal(err)
		}
	}
	// Somebody changed the relay's value: that is not the operator's.
	set("10.0.0.2")
	if _, err := claimVLANs(t, b, m, adoptedClaim()); !errors.Is(err, ErrClaimRefused) || !strings.Contains(err.Error(), "has the field dhcp_servers@") {
		t.Fatalf("another value than the relay's: %v", err)
	}
	set("10.0.0.1")
	mustClaim(t, b, m, adoptedClaim())
	if err := m.DeleteNetworkClaim(txn.Within(t.Context()), networkKindVLAN, adoptedClaim().Owner); !IsDeleteBlocked(err) {
		t.Fatalf("delete with the relay: %v", err)
	}
	wantRows(t, b, map[string]bool{claimVLANRow: true, claimMember0: true, claimMember4: true})
}

// A claimed VLAN whose delete was blocked can be released: its record goes and
// its configuration stays, as for any other claim.
func TestClaimedVLANCanBeReleased(t *testing.T) {
	b, m := adoptedVLAN(t)
	mustClaim(t, b, m, adoptedClaim())
	claim := swtypes.ClaimID(networkKindVLAN, adoptedClaim().Owner)
	if released, err := m.ReleaseNetworkClaims(t.Context(), []string{claim}); err != nil || len(released[claim]) != 3 {
		t.Fatalf("released %v: %v", released, err)
	}
	mustGeneration(t, m)
	wantRows(t, b, map[string]bool{claimVLANRow: true, claimMember0: true, claimMember4: true})
	// Adopted again by a new SwitchVLAN, it is foreign until claimed again.
	mustGeneration(t, m, switchletVLAN(10, "b", networkVLANDeletionDelete, "Ethernet0=untagged", "Ethernet4=tagged"))
	if rows := ownedRows(t, m, "VLAN|10"); len(rows) != 0 {
		t.Fatalf("owns %v", rows)
	}
}
