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
	"syscall"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// releaseBackend adds releases to ownBackend. extra are records of other
// kinds, by claim. released counts the calls that changed records.
type releaseBackend struct {
	*ownBackend
	extra    map[string][]string
	released int
	refuse   error // before the records are dropped
	fail     error // after they are dropped
}

func (b *releaseBackend) NetworkClaimKeys(ctx context.Context) (map[string][]string, error) {
	claims, err := b.NetworkClaims(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for c := range claims {
		out[c] = []string{"VRF|" + c}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for c, keys := range b.extra {
		out[c] = keys
	}
	return out, nil
}

func (b *releaseBackend) ReleaseNetworkClaims(ctx context.Context, claims []string) (map[string][]string, error) {
	if err := b.guard(ctx); err != nil {
		return nil, err
	}
	if b.refuse != nil {
		return nil, b.refuse
	}
	held, err := b.NetworkClaimKeys(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released++
	out := map[string][]string{}
	for _, c := range claims {
		if keys, ok := held[c]; ok {
			out[c] = keys
			delete(b.extra, c)
			delete(b.applied, strings.TrimPrefix(c, "VRF/"))
		}
	}
	if b.fail != nil {
		return nil, b.fail
	}
	return out, nil
}

// A dropped port is not reported as kept configuration: a port is never
// deleted, so nothing was blocked. The record of one that an earlier
// switchlet adopted stays under the kind claim while the switchlet writes no ports.
func TestDroppedClaimsLeavesOutPorts(t *testing.T) {
	s, own, _, _ := ownServer(t)
	s.SwitchBackend = &releaseBackend{ownBackend: own, extra: map[string][]string{"Port/p": {"PORT|Ethernet124"}, "MLAG/m": {"MCLAG_DOMAIN|1"}}}
	apply(t, s, ownedRequest(1, []string{"VRF/a", "Port/*", "MLAG/*"}, "a"))
	dropped, err := newSwitchletApplier(s, s.writes).DroppedClaims(t.Context(), []string{"VRF/a"})
	if err != nil || len(dropped) != 1 || dropped[0].Claim != "MLAG/m" {
		t.Fatalf("dropped %+v %v", dropped, err)
	}
}

// A release drops the record of a claim that the applied generation no
// longer wants, and nothing else; every other release is refused without a
// change.
func TestReleaseClaims(t *testing.T) {
	s, own, _, path := ownServer(t)
	b := &releaseBackend{ownBackend: own, extra: map[string][]string{"MLAG/m": {"MCLAG_DOMAIN|1"}, "FRRMigration/f": nil}}
	s.SwitchBackend = b
	a := newSwitchletApplier(s, s.writes)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b"}, "a", "b"))
	b.blocked["b"] = true
	r2 := ownedRequest(2, []string{"VRF/a", "MLAG/*"}, "a")
	apply(t, s, r2)
	uid := r2.GetSwitchConfigUid()
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/b"}) {
		t.Fatalf("recorded %v", got)
	}

	// Both the blocked delete and the MLAG record, which the kind claim
	// keeps, are reported; the migration's record is not.
	dropped, err := a.DroppedClaims(t.Context(), []string{"VRF/a"})
	if err != nil || len(dropped) != 2 || dropped[0].Claim != "MLAG/m" || dropped[1].Claim != "VRF/b" {
		t.Fatalf("dropped %+v %v", dropped, err)
	}
	if !strings.Contains(dropped[0].Reason, "MLAG configuration is not deleted") || !strings.Contains(dropped[1].Reason, "blocked") {
		t.Fatalf("reasons %+v", dropped)
	}

	release := func(gen int64, claims ...string) error {
		_, err := a.ReleaseClaims(t.Context(), switchlet.ClaimRelease{SwitchConfigUID: uid, Generation: gen, Wanted: []string{"VRF/a"}, Claims: claims})
		return err
	}
	for _, tt := range []struct {
		name   string
		gen    int64
		claims []string
		want   error
		text   string
	}{
		{"wanted", 2, []string{"VRF/a"}, switchcommand.ErrNotReleasable, "still wants VRF/a"},
		{"one of two is wanted", 2, []string{"VRF/b", "VRF/a"}, switchcommand.ErrNotReleasable, "still wants VRF/a"},
		{"not held", 2, []string{"VRF/c"}, switchcommand.ErrNotReleasable, "does not hold VRF/c"},
		{"wildcard", 2, []string{"VRF/*"}, switchcommand.ErrNotReleasable, "not a claim"},
		{"migration", 2, []string{"FRRMigration/f"}, switchcommand.ErrNotReleasable, "not a claim"},
		{"none", 2, nil, switchcommand.ErrNotReleasable, "no claims"},
		{"another generation", 3, []string{"VRF/b"}, switchcommand.ErrNotReleasable, "generation 3"},
		{"kind outside the ceiling", 2, []string{"VRF/b", "MLAG/m"}, switchcommand.ErrOutsideWriteCeiling, "MLAG/m"},
	} {
		if err := release(tt.gen, tt.claims...); !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.text) {
			t.Fatalf("%s: %v", tt.name, err)
		}
	}
	b.refuse = sonic.ErrReleaseRefused
	if err := release(2, "VRF/b"); !errors.Is(err, switchcommand.ErrNotReleasable) {
		t.Fatalf("refused by the backend: %v", err)
	}
	b.refuse = nil

	// In flight: applied, waiting for its confirmation.
	r3 := ownedRequest(3, []string{"VRF/a", "MLAG/*"}, "a")
	if _, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), r3); err != nil {
		t.Fatal(err)
	}
	if err := release(2, "VRF/b"); !errors.Is(err, switchcommand.ErrTransactionInFlight) {
		t.Fatalf("in flight: %v", err)
	}
	if b.released != 0 || !slices.Equal(recordedClaims(t, path), []string{"VRF/a", "VRF/b"}) {
		t.Fatalf("a refused release changed the records: %d %v", b.released, recordedClaims(t, path))
	}
	if out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), r3); err != nil || out.GetStatus().GetCode() != 0 {
		t.Fatalf("confirm: %+v %v", out, err)
	}

	deletes := len(b.deletes)
	if err := release(3, "VRF/b"); err != nil {
		t.Fatal(err)
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a"}) || !b.applied["a"] || b.applied["b"] {
		t.Fatalf("after the release: %v %v", got, b.applied)
	}
	// The next generation neither deletes nor reports it.
	first, _ := apply(t, s, ownedRequest(4, []string{"VRF/a", "MLAG/*"}, "a"))
	if len(b.deletes) != deletes || len(first.GetDeleteBlocked()) != 0 {
		t.Fatalf("deletes %v, blocked %v", b.deletes[deletes:], first.GetDeleteBlocked())
	}

	s.writes, _ = ceiling.Parse("network,redundancy")
	if err := release(4, "MLAG/m"); err != nil {
		t.Fatalf("MLAG inside the ceiling: %v", err)
	}

	// Without its record of ownership the switch releases nothing.
	b.extra["MLAG/m"] = nil
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := release(4, "MLAG/m"); !errors.Is(err, switchcommand.ErrNotReleasable) || !strings.Contains(err.Error(), swtypes.OwnershipUnknown) {
		t.Fatalf("lost record: %v", err)
	}
	if dropped, err := a.DroppedClaims(t.Context(), nil); err != nil || dropped != nil {
		t.Fatalf("lost record: %v %v", dropped, err)
	}
}

// droppedClaims is a switch whose applied generation 2 dropped the claims
// VRF/b and VRF/c, which it still holds. release releases claims.
func droppedClaims(t *testing.T) (s *proxyServer, b *releaseBackend, path string, release func(claims ...string) ([]switchlet.DroppedClaim, error)) {
	t.Helper()
	s, own, _, path := ownServer(t)
	b = &releaseBackend{ownBackend: own}
	s.SwitchBackend = b
	b.blocked["b"], b.blocked["c"] = true, true
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b", "VRF/c"}, "a", "b", "c"))
	r := ownedRequest(2, []string{"VRF/a"}, "a")
	apply(t, s, r)
	a := newSwitchletApplier(s, s.writes)
	return s, b, path, func(claims ...string) ([]switchlet.DroppedClaim, error) {
		return a.ReleaseClaims(t.Context(), switchlet.ClaimRelease{SwitchConfigUID: r.GetSwitchConfigUid(), Generation: 2, Wanted: []string{"VRF/a"}, Claims: claims})
	}
}

func wantError(t *testing.T, err, want error, texts ...string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
	for _, text := range texts {
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("got %v, want %q", err, text)
		}
	}
}

// A release whose write of the network journal failed says whether the claims
// may be released, and repeating it finishes it.
func TestReleaseReportsAFailedJournalWrite(t *testing.T) {
	_, b, path, release := droppedClaims(t)
	b.refuse = errors.New("no space left")
	_, err := release("VRF/b", "VRF/c")
	wantError(t, err, b.refuse, "this command released nothing", "repeating it is safe")
	if errors.Is(err, switchcommand.ErrReleaseUncertain) || errors.Is(err, switchcommand.ErrNotReleasable) {
		t.Fatal(err)
	}
	b.refuse, b.fail = nil, fmt.Errorf("%w: not synced", sonic.ErrReleaseUncertain)
	_, err = release("VRF/b")
	wantError(t, err, switchcommand.ErrReleaseUncertain, "not synced")
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/b", "VRF/c"}) {
		t.Fatalf("recorded %v", got)
	}
	b.fail = nil
	// Of VRF/b only the entry in the ownership record is left.
	out, err := release("VRF/b", "VRF/c")
	if err != nil || len(out) != 2 || len(out[0].Keys) != 0 || out[0].Keys == nil || len(out[1].Keys) != 1 {
		t.Fatalf("the repeated release: %+v %v", out, err)
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a"}) {
		t.Fatalf("recorded %v", got)
	}
}

// A release whose deadline passes while it waits for the engine's lock says that
// it released nothing.
func TestReleaseThatGetsNoLock(t *testing.T) {
	s, b, _, _ := droppedClaims(t)
	late, cancel := context.WithCancel(t.Context())
	cancel()
	err := s.transactions.WhileIdle(t.Context(), func(txn.Status) error {
		_, err := newSwitchletApplier(s, s.writes).ReleaseClaims(late, switchlet.ClaimRelease{Generation: 2, Claims: []string{"VRF/b"}})
		return err
	})
	wantError(t, err, context.Canceled, "this command released nothing")
	if b.released != 0 {
		t.Fatalf("released %d", b.released)
	}
}

// The ownership record goes second. When its write fails, the claims are
// released already, and the error says so and what is left.
func TestReleaseReportsAFailedOwnershipWrite(t *testing.T) {
	for name, tt := range map[string]struct {
		// after changes the record between the rename and the failed sync.
		after func(path string) error
		text  string
		// repeat is what the repeated release says; empty when it succeeds.
		repeat string
	}{
		"in place":   {func(string) error { return nil }, "the ownership record could not be synced to disk", "does not hold VRF/b: released already"},
		"unreadable": {func(p string) error { return os.Chmod(p, 0o644) }, "cannot be read back", swtypes.OwnershipUnknown},
		"gone":       {os.Remove, "it is missing", swtypes.OwnershipUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			s, b, path, release := droppedClaims(t)
			old, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s.ownership.syncDir = func(*os.File) error {
				if now, err := os.ReadFile(path); err != nil || bytes.Equal(now, old) {
					return err // the sync before the checks
				}
				return errors.Join(syscall.EIO, tt.after(path))
			}
			_, err = release("VRF/b")
			wantError(t, err, switchcommand.ErrReleaseUncertain, "the claims are released", tt.text, "repeating it is safe")
			wantError(t, err, syscall.EIO)
			if b.applied["b"] || b.released != 1 {
				t.Fatalf("applied %v, released %d", b.applied, b.released)
			}
			s.ownership.syncDir = nil
			_, err = release("VRF/b")
			wantError(t, err, switchcommand.ErrNotReleasable, tt.repeat)
		})
	}

	t.Run("not replaced", func(t *testing.T) {
		s, _, path, release := droppedClaims(t)
		// A directory in the way of the temporary file fails the write.
		if err := os.MkdirAll(filepath.Join(path+".tmp", "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := release("VRF/b")
		wantError(t, err, switchcommand.ErrReleaseUncertain, "the claims are released", "still lists them", "repeating it is safe")
		if err := os.RemoveAll(path + ".tmp"); err != nil {
			t.Fatal(err)
		}
		// Without a sync a repeat reports nothing but that.
		s.ownership.syncDir = func(*os.File) error { return syscall.EIO }
		_, err = release("VRF/b")
		wantError(t, err, syscall.EIO, "this command released nothing", "repeating it is safe")
		s.ownership.syncDir = nil
		if _, err := release("VRF/b"); err != nil {
			t.Fatal(err)
		}
		if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/c"}) {
			t.Fatalf("recorded %v", got)
		}
	})
}

// A release that names claims the switch no longer holds releases none of the
// others, and names all that are gone, so that the rest can be released.
func TestReleaseOfSomeClaimsThatAreGone(t *testing.T) {
	_, b, _, release := droppedClaims(t)
	if _, err := release("VRF/b"); err != nil {
		t.Fatal(err)
	}
	_, err := release("VRF/b", "VRF/c", "VRF/d")
	wantError(t, err, switchcommand.ErrNotReleasable, "does not hold VRF/b, VRF/d: released already, or never held", "released nothing", "issue the release for them alone")
	if b.released != 1 || !b.applied["c"] {
		t.Fatalf("applied %v, released %d", b.applied, b.released)
	}
	if _, err := release("VRF/c"); err != nil {
		t.Fatal(err)
	}
	if _, err = release("VRF/c"); err == nil || strings.Contains(err.Error(), "for them alone") {
		t.Fatalf("a repeated release: %v", err)
	}
}

// End to end: the switch keeps the configuration of a dropped VRF, the
// SwitchConfig says so, also after the generation is long applied, and
// kubectl sonic release ends it. With the optional admission policy, the
// editor role alone may not release.
func TestBlockedDeleteIsReportedAndReleased(t *testing.T) {
	var backend *releaseBackend
	var record string
	e := newSwitchletEnv(t, "rel-leaf", switchletEnvOptions{config: func(e *switchletEnv, c *switchlet.Config) {
		backend = &releaseBackend{ownBackend: &ownBackend{txBackend: e.backend, blocked: map[string]bool{switchlet.OwnerID("VRF", "Vrf-blue"): true}}}
		e.server.SwitchBackend = backend
		e.server.writes, _ = ceiling.Parse("network")
		dir := filepath.Join(t.TempDir(), "own")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		record = filepath.Join(dir, "ownership.json")
		if err := configureOwnership(t.Context(), e.server, record, true); err != nil {
			t.Fatal(err)
		}
		applier := newSwitchletApplier(e.server, e.server.writes)
		c.Applier, c.Releaser = applier, applier
		c.Commander, c.MaxCommandOutput = newSwitchletCommander(e.server, e.server.writes), 64*1024
	}})
	ctx, name := t.Context(), e.sw.Name
	red, blue := swtypes.ClaimID("VRF", switchlet.OwnerID("VRF", "Vrf-red")), swtypes.ClaimID("VRF", switchlet.OwnerID("VRF", "Vrf-blue"))
	gen := e.setSpec(vrfs("Vrf-red", "Vrf-blue"))
	e.run()
	configured := func(status metav1.ConditionStatus, reason string) func() bool {
		return func() bool {
			sc := e.switchConfig()
			c := condition(sc, api.SwitchConfigConditionConfigured)
			return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == gen && sc.Status.AppliedGeneration == gen
		}
	}
	eventually(t, "generation 1", configured(metav1.ConditionTrue, switchlet.ReasonApplied))
	gen = e.setSpec(vrfs("Vrf-red"))
	eventually(t, "the blocked delete", configured(metav1.ConditionFalse, switchlet.ReasonDeleteBlocked))
	sc := e.switchConfig()
	msg := condition(sc, api.SwitchConfigConditionConfigured).Message
	if !strings.Contains(msg, blue) || !strings.Contains(msg, "still referenced") || strings.Contains(msg, red) || !strings.Contains(msg, "kubectl sonic release "+name) {
		t.Fatalf("message: %s", msg)
	}
	for _, c := range []string{api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		if condition(sc, c).Status != metav1.ConditionTrue {
			t.Fatalf("%s: %+v", c, condition(sc, c))
		}
	}
	// The report is stable: nothing writes status in a loop.
	time.Sleep(time.Second)
	if now := e.switchConfig(); now.ResourceVersion != sc.ResourceVersion {
		t.Fatal("status is written again and again")
	}

	alice := userClient(t, e, "alice", "switchcommand_editor_role.yaml")
	var out bytes.Buffer
	plugin := func(args ...string) error {
		out.Reset()
		cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Client: alice, Out: &out, PollInterval: 50 * time.Millisecond})
		cmd.SetArgs(args)
		return cmd.ExecuteContext(ctx)
	}
	if err := plugin("release", name, red, "--yes"); err == nil || !strings.Contains(err.Error(), api.SwitchCommandReasonNotReleasable) || !strings.Contains(err.Error(), "still wants") {
		t.Fatalf("release of a wanted claim: %v", err)
	}
	if err := plugin("release", name, blue); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("release without --yes: %v", err)
	}

	installCommandPolicy(t, e, "switchcommand-release")
	eventually(t, "the release policy refuses alice", func() bool {
		// red is still wanted, so a release admitted before the policy
		// takes effect changes nothing.
		err := plugin("release", name, red, "--yes")
		return err != nil && strings.Contains(err.Error(), "switchcommand-release-role")
	})
	if backend.released != 0 {
		t.Fatal("released before the release")
	}
	bindUser(t, e, "alice", "alice-release", "switchcommand_release_role.yaml")
	eventually(t, "the release", func() bool {
		err := plugin("release", name, blue, "--yes")
		if err != nil && !strings.Contains(err.Error(), "switchcommand-release-role") {
			t.Fatalf("release: %v", err)
		}
		return err == nil
	})
	if !strings.Contains(out.String(), `"claim": "`+blue+`"`) || !strings.Contains(out.String(), "CONFIG_DB was not changed") {
		t.Fatalf("output:\n%s", out.String())
	}
	eventually(t, "the report to go", configured(metav1.ConditionTrue, switchlet.ReasonApplied))
	if got := recordedClaims(t, record); !slices.Equal(got, []string{red}) {
		t.Fatalf("recorded %v", got)
	}
}

// installCommandPolicy creates the shipped admission policy of config/dir, which
// separates one command from the others.
func installCommandPolicy(t *testing.T, e *switchletEnv, dir string) {
	t.Helper()
	read := func(file string, into any) {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.UnmarshalStrict(data, into); err != nil {
			t.Fatal(err)
		}
	}
	policy, binding := &admissionregistrationv1.ValidatingAdmissionPolicy{}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	read("policy.yaml", policy)
	read("binding.yaml", binding)
	if err := errors.Join(e.admin.Create(t.Context(), policy), e.admin.Create(t.Context(), binding)); err != nil {
		t.Fatal(err)
	}
}

// bindUser binds user to a ClusterRole of the shipped manifests.
func bindUser(t *testing.T, e *switchletEnv, user, binding, roleFile string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "rbac", roleFile))
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.UnmarshalStrict(data, role); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(e.admin.Create(t.Context(), role), e.admin.Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: binding},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
	})); err != nil {
		t.Fatal(err)
	}
}
