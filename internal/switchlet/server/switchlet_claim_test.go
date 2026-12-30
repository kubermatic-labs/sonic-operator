// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/kubectlsonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// claimBackend is a switch whose VLANs have the members in members; it
// records claims by owner.
type claimBackend struct {
	*vlanOwnerBackend
	claims map[string]int
	fail   error // after the claims are recorded
	before error // before they are
}

func (b *claimBackend) ClaimNetworkVLANs(ctx context.Context, claims []sonic.NetworkVLANClaim) (map[uint32][]string, error) {
	if err := b.guard(ctx); err != nil {
		return nil, err
	}
	if b.before != nil {
		return nil, b.before
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	added := map[uint32][]string{}
	for _, c := range claims {
		if len(c.Members) != len(b.members[c.ID]) {
			return nil, fmt.Errorf("%w: Vlan%d on the switch differs from its SwitchVLAN", sonic.ErrClaimRefused, c.ID)
		}
		if b.claims[c.Owner] == 0 {
			added[c.ID] = []string{fmt.Sprintf("VLAN|Vlan%d", c.ID)}
		}
	}
	for _, c := range claims {
		b.claims[c.Owner]++
	}
	if b.fail != nil {
		return nil, b.fail
	}
	return added, nil
}

func newClaimBackend(own *ownBackend) *claimBackend {
	return &claimBackend{claims: map[string]int{}, vlanOwnerBackend: &vlanOwnerBackend{ownBackend: own, members: map[uint32]map[string]string{10: {"Ethernet0": "untagged"}}}}
}

// VLANs are claimed only for the applied generation, inside the write
// ceiling, with an ownership record, and never during a transaction. The
// ownership record does not change.
func TestClaimVLANs(t *testing.T) {
	s, own, _, path := ownServer(t)
	b := newClaimBackend(own)
	s.SwitchBackend = b
	s.writes, _ = ceiling.Parse("base,network")
	a := newSwitchletApplier(s, s.writes)
	owner := swtypes.SwitchletVLANOwnerID(10, "a")
	claims := []string{"VLAN/" + owner}
	r1 := vlanGeneration(1, claims, owner)
	apply(t, s, r1)
	claim := func(gen int64, owner string, members ...string) ([]switchlet.ClaimedVLAN, error) {
		item := switchlet.VLANClaimItem{ID: 10, Owner: owner}
		for _, m := range members {
			item.Members = append(item.Members, api.SwitchCommandVLANMember{InterfaceName: m, TaggingMode: "untagged"})
		}
		return a.ClaimVLANs(t.Context(), switchlet.VLANClaim{SwitchConfigUID: r1.GetSwitchConfigUid(), Generation: gen, VLANs: []switchlet.VLANClaimItem{item}})
	}
	refused := func(name string, want error, text string, gen int64, owner string, members ...string) {
		t.Helper()
		if _, err := claim(gen, owner, members...); !errors.Is(err, want) || !strings.Contains(err.Error(), text) {
			t.Fatalf("%s: %v", name, err)
		}
		if len(b.claims) != 0 {
			t.Fatalf("%s: claimed %v", name, b.claims)
		}
	}
	refused("another generation", switchcommand.ErrNotClaimable, "generation 2", 2, owner, "Ethernet0")
	refused("another owner", switchcommand.ErrNotClaimable, "does not list VLAN 10", 1, swtypes.SwitchletVLANOwnerID(10, "b"), "Ethernet0")
	refused("other members", switchcommand.ErrNotClaimable, "differs", 1, owner)

	r2 := vlanGeneration(2, claims, owner)
	if _, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), r2); err != nil {
		t.Fatal(err)
	}
	refused("in flight", switchcommand.ErrTransactionInFlight, "Issue it again", 1, owner, "Ethernet0")
	if out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), r2); err != nil || out.GetStatus().GetCode() != 0 {
		t.Fatalf("confirm: %+v %v", out, err)
	}

	s.writes, _ = ceiling.Parse("network")
	refused("outside the ceiling", switchcommand.ErrOutsideWriteCeiling, "VLANs", 2, owner, "Ethernet0")
	s.writes, _ = ceiling.Parse("base,network")
	store := s.ownership
	s.ownership = nil
	refused("no ownership file", switchcommand.ErrNotSupported, "--switchconfig-ownership-file", 2, owner, "Ethernet0")
	s.ownership = store
	record, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	refused("lost record", switchcommand.ErrNotClaimable, swtypes.OwnershipUnknown, 2, owner, "Ethernet0")
	// The transaction journal has generation 2. The ownership record must have
	// it too, and neither is enough alone.
	older := bytes.Replace(record, []byte(`"generation":2`), []byte(`"generation":1`), 1)
	if bytes.Equal(older, record) {
		t.Fatalf("no generation in the record: %s", record)
	}
	if err := os.WriteFile(path, older, 0o600); err != nil {
		t.Fatal(err)
	}
	refused("a record of another generation", switchcommand.ErrNotClaimable, "generation 2", 2, owner, "Ethernet0")
	refused("a journal of another generation", switchcommand.ErrNotClaimable, "generation 1", 1, owner, "Ethernet0")
	if err := os.WriteFile(path, record, 0o600); err != nil {
		t.Fatal(err)
	}

	for i, added := range []int{1, 0} {
		got, err := claim(2, owner, "Ethernet0")
		if err != nil || len(got) != 1 || !slices.Equal(got[0].Keys, []string{"VLAN_MEMBER|Vlan10|Ethernet0", "VLAN|Vlan10"}) || len(got[0].Added) != added || got[0].Added == nil {
			t.Fatalf("claim %d: %+v %v", i, got, err)
		}
	}
	recorded := b.claims[owner]
	b.before = context.DeadlineExceeded
	if _, err := claim(2, owner, "Ethernet0"); !errors.Is(err, b.before) || !strings.Contains(err.Error(), "this command recorded nothing") || !strings.Contains(err.Error(), "repeating it is safe") || b.claims[owner] != recorded {
		t.Fatalf("a claim that failed before its write: %v", err)
	}
	b.before = nil
	// The deadline passes while the switch waits for the engine's lock.
	late, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.transactions.WhileIdle(t.Context(), func(txn.Status) error {
		_, err := a.ClaimVLANs(late, switchlet.VLANClaim{SwitchConfigUID: r1.GetSwitchConfigUid(), Generation: 2})
		return err
	}); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "this command recorded nothing") {
		t.Fatalf("a claim that got no lock: %v", err)
	}
	b.fail = fmt.Errorf("%w: not synced", sonic.ErrClaimUncertain)
	if _, err := claim(2, owner, "Ethernet0"); !errors.Is(err, switchcommand.ErrClaimUncertain) || errors.Is(err, switchcommand.ErrNotClaimable) || !strings.Contains(err.Error(), "not synced") {
		t.Fatalf("a failed write: %v", err)
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, record) {
		t.Fatalf("the ownership record changed: %s %v", now, err)
	}
}

// End to end through kube-apiserver: the capability, the shipped roles and the
// optional admission policy, the claim and its repetition.
func TestClaimThroughKubeAPIServer(t *testing.T) {
	var backend *claimBackend
	e := newSwitchletEnv(t, "claim-leaf", switchletEnvOptions{config: func(e *switchletEnv, c *switchlet.Config) {
		backend = newClaimBackend(&ownBackend{txBackend: e.backend, blocked: map[string]bool{}})
		e.server.SwitchBackend = backend
		e.server.writes, _ = ceiling.Parse("base,network")
		dir := filepath.Join(t.TempDir(), "own")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := configureOwnership(t.Context(), e.server, filepath.Join(dir, "ownership.json"), true); err != nil {
			t.Fatal(err)
		}
		applier := newSwitchletApplier(e.server, e.server.writes)
		c.Applier, c.Releaser, c.Claimer, c.VLANs, c.VLANDeletion = applier, applier, applier, applier, true
		c.Commander, c.MaxCommandOutput = newSwitchletCommander(e.server, e.server.writes), 64*1024
	}})
	ctx, name := t.Context(), e.sw.Name
	vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "v10"}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: name}, VLANID: 10,
		ManagementPolicy: api.VLANManagementPolicyManage, Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}}}
	if err := e.admin.Create(ctx, vlan); err != nil {
		t.Fatal(err)
	}
	id := uint32(10)
	gen := e.setSpec(api.SwitchConfigSpec{SchemaVersion: 1, VLANs: []api.SwitchConfigVLAN{{ID: 10, OwnerID: string(vlan.UID)}},
		Ports: []api.SwitchConfigPort{{Name: "Ethernet0", VLANs: &api.SwitchConfigVLANMembership{Untagged: &id}}}})
	e.run()
	eventually(t, "the VLAN", func() bool {
		sc := e.switchConfig()
		return sc.Status.AppliedGeneration == gen && sc.Status.VLANs != nil && slices.Contains(sc.Status.Driver.Capabilities, api.SwitchConfigCapabilityVLANClaim)
	})

	alice := userClient(t, e, "alice", "switchcommand_editor_role.yaml")
	var out bytes.Buffer
	claim := func() error {
		out.Reset()
		cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Client: alice, Out: &out, PollInterval: 50 * time.Millisecond})
		cmd.SetArgs([]string{"claim", name, "10", "--yes"})
		return cmd.ExecuteContext(ctx)
	}
	// Somebody added a member by hand.
	backend.members[10] = map[string]string{"Ethernet0": "untagged", "Ethernet4": "tagged"}
	if err := claim(); err == nil || !strings.Contains(err.Error(), api.SwitchCommandReasonNotClaimable) || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("a claim that differs: %v", err)
	}
	// Switch and SwitchVLAN are cluster-scoped: a RoleBinding of the editor
	// role in sonic-switches does not grant reading them. The binding of the
	// docs does, and the claim gets to the switch.
	u, err := e.env.AddUser(envtest.User{Name: "carol"}, e.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	carol, err := client.New(u.Config(), client.Options{Scheme: e.admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	carolClaims := func() string {
		cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Client: carol, Out: &bytes.Buffer{}, PollInterval: 50 * time.Millisecond})
		cmd.SetArgs([]string{"claim", name, "10", "--yes"})
		if err := cmd.ExecuteContext(ctx); err != nil {
			return err.Error()
		}
		return ""
	}
	documented := documentedClaimAccess(t, "carol")
	for _, o := range documented[:1] { // the RoleBinding
		if err := e.admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Second) // the authorizer's watch
	if got := carolClaims(); !strings.Contains(got, "forbidden") || !strings.Contains(got, "read Switch") {
		t.Fatalf("a claim with the RoleBinding only: %q", got)
	}
	for _, o := range documented[1:] {
		if err := e.admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "carol's claim reaches the switch", func() bool {
		return strings.Contains(carolClaims(), api.SwitchCommandReasonNotClaimable)
	})
	installCommandPolicy(t, e, "switchcommand-claim")
	eventually(t, "the claim policy refuses alice", func() bool {
		err := claim()
		return err != nil && strings.Contains(err.Error(), "switchcommand-claim-role")
	})
	if len(backend.claims) != 0 {
		t.Fatalf("claimed %v", backend.claims)
	}
	backend.members[10] = map[string]string{"Ethernet0": "untagged"}
	bindUser(t, e, "alice", "alice-claim", "switchcommand_claim_role.yaml")
	eventually(t, "the claim", func() bool {
		err := claim()
		if err != nil && !strings.Contains(err.Error(), "switchcommand-claim-role") {
			t.Fatalf("claim: %v", err)
		}
		return err == nil
	})
	if !strings.Contains(out.String(), "VLAN 10 for SwitchVLAN v10") || !strings.Contains(out.String(), "CONFIG_DB was not changed") || backend.claims[swtypes.SwitchletVLANOwnerID(10, string(vlan.UID))] != 1 {
		t.Fatalf("claims %v, output:\n%s", backend.claims, out.String())
	}
	if err := claim(); err != nil || !strings.Contains(out.String(), "already owned") {
		t.Fatalf("a repeated claim: %v\n%s", err, out.String())
	}
}

// documentedClaimAccess is what docs/usage/switchcommand.md applies for a user
// who may claim: a RoleBinding, a ClusterRole and a ClusterRoleBinding.
func documentedClaimAccess(t *testing.T, user string) []client.Object {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "usage", "switchcommand.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(data), "<!-- claim-access -->\n```yaml\n")
	block, _, end := strings.Cut(block, "```")
	parts := strings.Split(strings.ReplaceAll(block, "alice", user), "---\n")
	if !ok || !end || len(parts) != 3 {
		t.Fatalf("the docs do not have the three objects: %q", block)
	}
	out := []client.Object{&rbacv1.RoleBinding{}, &rbacv1.ClusterRole{}, &rbacv1.ClusterRoleBinding{}}
	for i, o := range out {
		if err := yaml.UnmarshalStrict([]byte(parts[i]), o); err != nil {
			t.Fatal(err)
		}
	}
	return out
}
