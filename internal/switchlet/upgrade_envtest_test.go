// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// fakeSupervisor is a supervisor whose journal outlives the switchlets of a
// test. A test plays the installation with set.
type fakeSupervisor struct {
	mu       sync.Mutex
	state    UpgradeState
	running  string
	fetchErr error
	onFetch  func()
	installs []UpgradeRequest

	watchdog    WatchdogState
	watchdogErr error
	watchdogs   []UpgradeRequest
}

func (f *fakeSupervisor) State(context.Context) (*UpgradeState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.state
	return &st, nil
}

func (f *fakeSupervisor) Fetch(context.Context, string, string) error {
	f.mu.Lock()
	hook, err := f.onFetch, f.fetchErr
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

func (f *fakeSupervisor) Install(_ context.Context, r UpgradeRequest) (*UpgradeState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installs = append(f.installs, r)
	attempt := 1
	if f.state.Owner == r.Owner && f.state.Generation == r.Generation {
		attempt = f.state.Attempt + 1
	}
	f.state = UpgradeState{Enabled: true, Owner: r.Owner, Generation: r.Generation, SHA256: r.SHA256, Phase: "Staged", Attempt: attempt}
	st := f.state
	return &st, nil
}

func (f *fakeSupervisor) Running() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running, nil
}

func (f *fakeSupervisor) set(mod func(*fakeSupervisor)) { f.mu.Lock(); defer f.mu.Unlock(); mod(f) }

func (f *fakeSupervisor) installed() []UpgradeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.installs)
}

func sha(c string) string { return strings.Repeat(c, 64) }

// startUpgrades runs the upgrade loop of a new switchlet, as after a restart.
func (e *commandEnv) startUpgrades(f *fakeSupervisor) (stop func()) {
	e.t.Helper()
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: nopApplier{}, Upgrader: f, UpgradePoll: 50 * time.Millisecond,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, Logf: e.t.Logf})
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.runUpgrades(ctx) }()
	stop = sync.OnceFunc(func() { cancel(); <-done })
	e.t.Cleanup(stop)
	return stop
}

func (e *commandEnv) artifact() *api.SwitchArtifact {
	e.t.Helper()
	a := &api.SwitchArtifact{}
	if err := e.admin.Get(e.t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, a); err != nil {
		e.t.Fatal(err)
	}
	return a
}

// declare creates or changes the release; the manager's part is release.
func (e *commandEnv) declare(digest string) {
	e.t.Helper()
	a := &api.SwitchArtifact{}
	err := e.admin.Get(e.t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, a)
	want := &api.ArtifactSwitchletRelease{URL: "https://releases.example/switchlet", SHA256: digest}
	if err == nil {
		a.Spec.Switchlet = want
		err = e.admin.Update(e.t.Context(), a)
	} else {
		a = &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", Finalizers: []string{api.SwitchArtifactFinalizer}},
			Spec: api.SwitchArtifactSpec{SwitchName: "leaf", ManagementPolicy: "Manage", Switchlet: want}}
		err = e.admin.Create(e.t.Context(), a)
	}
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *commandEnv) release() {
	e.t.Helper()
	a := e.artifact()
	base := a.DeepCopy()
	a.Status.ReleasedGeneration = a.Generation
	if err := e.admin.Status().Patch(e.t.Context(), a, client.MergeFrom(base)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *commandEnv) waitReport(what string, ok func(*api.ArtifactSwitchletStatus) bool) *api.ArtifactSwitchletStatus {
	e.t.Helper()
	var last *api.ArtifactSwitchletStatus
	for range 200 {
		if last = e.artifact().Status.Switchlet; last != nil && ok(last) {
			return last
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Fatalf("%s: last report %+v", what, last)
	return nil
}

func phase(p string) func(*api.ArtifactSwitchletStatus) bool {
	return func(s *api.ArtifactSwitchletStatus) bool { return s.Phase == p }
}

func wantInstalls(t *testing.T, f *fakeSupervisor, n int) {
	t.Helper()
	time.Sleep(400 * time.Millisecond)
	if got := f.installed(); len(got) != n {
		t.Fatalf("%d installations, want %d: %+v", len(got), n, got)
	}
}

func TestSwitchletRequestsItsReleaseOnce(t *testing.T) {
	e := newCommandEnv(t)
	f := &fakeSupervisor{running: sha("a"), state: UpgradeState{Enabled: true, Settled: true}}
	stop := e.startUpgrades(f)
	e.declare(sha("b"))
	wantInstalls(t, f, 0) // Not released by the manager.
	e.release()
	e.waitReport("staged", phase("Staged"))
	a := e.artifact()
	if got := f.installed()[0]; got != (UpgradeRequest{Owner: string(a.UID), Target: "leaf", Generation: a.Generation, SHA256: sha("b")}) {
		t.Fatalf("%+v", got)
	}
	// The new version starts and reports what the journal says.
	stop()
	f.set(func(f *fakeSupervisor) { f.state.Phase, f.running = "AwaitingConfirmation", sha("b") })
	stop = e.startUpgrades(f)
	e.waitReport("awaiting", phase("AwaitingConfirmation"))
	f.set(func(f *fakeSupervisor) { f.state.Phase, f.state.Settled, f.state.Final = "Confirmed", true, true })
	if r := e.waitReport("confirmed", phase("Confirmed")); !r.Final || r.RunningSHA256 != sha("b") || r.Generation != a.Generation {
		t.Fatalf("%+v", r)
	}
	// Restarted, and restarted with a lost journal: nothing runs again.
	stop()
	stop = e.startUpgrades(f)
	wantInstalls(t, f, 1)
	stop()
	f.set(func(f *fakeSupervisor) { f.state, f.running = UpgradeState{Enabled: true, Settled: true}, sha("a") })
	e.startUpgrades(f)
	if r := e.waitReport("another version runs", func(s *api.ArtifactSwitchletStatus) bool { return s.RunningSHA256 == sha("a") }); r.Phase != "Confirmed" || !r.Final {
		t.Fatalf("%+v", r)
	}
	wantInstalls(t, f, 1)
	// The next generation runs; the running version is not installed.
	e.declare(sha("a"))
	e.release()
	if r := e.waitReport("already running", func(s *api.ArtifactSwitchletStatus) bool { return s.Reason == UpgradeReasonAlreadyRunning }); r.Generation != a.Generation+1 || !r.Final {
		t.Fatalf("%+v", r)
	}
	wantInstalls(t, f, 1)
}

func TestSwitchletReportsFailedReleases(t *testing.T) {
	e := newCommandEnv(t)
	f := &fakeSupervisor{running: sha("a"), state: UpgradeState{Enabled: true, Settled: true}, fetchErr: fmt.Errorf("fetch: %w", ErrUpgradeDigest)}
	stop := e.startUpgrades(f)
	e.declare(sha("b"))
	e.release()
	if r := e.waitReport("digest", func(s *api.ArtifactSwitchletStatus) bool { return s.Reason == UpgradeReasonDigestMismatch }); r.Settled() || r.Phase != api.ArtifactSwitchletPreparing {
		t.Fatalf("%+v", r)
	}
	wantInstalls(t, f, 0)
	f.set(func(f *fakeSupervisor) { f.fetchErr = errors.New("HTTP status 503") })
	e.waitReport("download", func(s *api.ArtifactSwitchletStatus) bool { return s.Reason == UpgradeReasonDownloadFailed })
	f.set(func(f *fakeSupervisor) { f.fetchErr = nil })
	e.waitReport("staged", phase("Staged"))
	// Rolled back without a verdict: tried again, and claimed again first.
	f.set(func(f *fakeSupervisor) {
		f.state.Phase, f.state.Reason, f.state.Settled = "RolledBack", "SwitchletUnproven", true
	})
	e.waitReport("second attempt", func(s *api.ArtifactSwitchletStatus) bool { return s.Phase == "Staged" && s.Attempt == 2 })
	f.set(func(f *fakeSupervisor) {
		f.state.Phase, f.state.Reason, f.state.Settled, f.state.Final = "RolledBack", reasonHealthUnverified, true, true
	})
	if r := e.waitReport("rolled back", phase("RolledBack")); !r.Final || r.Reason != reasonHealthUnverified || r.RunningSHA256 != sha("a") {
		t.Fatalf("%+v", r)
	}
	stop()
	e.startUpgrades(f)
	wantInstalls(t, f, 2)
}

// Deleting the object during the download withdraws the release; deleting it
// during the upgrade does not hide that the upgrade goes on.
func TestDeletedSwitchArtifactIsReportedUntilItSettles(t *testing.T) {
	e := newCommandEnv(t)
	f := &fakeSupervisor{running: sha("a"), state: UpgradeState{Enabled: true, Settled: true}}
	f.onFetch = func() {
		if err := e.admin.Delete(t.Context(), e.artifact()); err != nil {
			t.Error(err)
		}
	}
	e.startUpgrades(f)
	e.declare(sha("b"))
	e.release()
	if r := e.waitReport("withdrawn", phase(api.ArtifactSwitchletWithdrawn)); !r.Settled() || r.Generation != 1 {
		t.Fatalf("%+v", r)
	}
	wantInstalls(t, f, 0)
	f.set(func(f *fakeSupervisor) { f.onFetch = nil })
	a := e.artifact()
	a.Finalizers = nil
	if err := e.admin.Update(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	e.declare(sha("b"))
	e.release()
	e.waitReport("staged", phase("Staged"))
	if err := e.admin.Delete(t.Context(), e.artifact()); err != nil {
		t.Fatal(err)
	}
	f.set(func(f *fakeSupervisor) { f.state.Phase = "Activating" })
	if r := e.waitReport("activating", phase("Activating")); r.Settled() || r.Generation != 1 {
		t.Fatalf("%+v", r)
	}
	f.set(func(f *fakeSupervisor) { f.state.Phase, f.state.Settled, f.state.Final = "Confirmed", true, true })
	if r := e.waitReport("confirmed", phase("Confirmed")); !r.Settled() || r.Generation != 1 {
		t.Fatalf("%+v", r)
	}
	wantInstalls(t, f, 1)
}

func TestUpgradeCapabilityFollowsTheSupervisor(t *testing.T) {
	f := &fakeSupervisor{}
	s := &Switchlet{cfg: Config{Upgrader: f}, upgrades: &upgradeRunner{}}
	st := &api.SwitchConfigStatus{}
	if s.base(st); slices.Contains(st.Driver.Capabilities, api.SwitchConfigCapabilitySwitchletUpgrade) {
		t.Fatal("capability without a supervisor that accepts requests")
	}
	s.upgrades.enabled.Store(true)
	if s.base(st); !slices.Contains(st.Driver.Capabilities, api.SwitchConfigCapabilitySwitchletUpgrade) {
		t.Fatal("no capability")
	}
}
