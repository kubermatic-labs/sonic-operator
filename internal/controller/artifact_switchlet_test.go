// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// upgradeLab is a manager with two switches of one MLAG pair.
type upgradeLab struct {
	t *testing.T
	c client.Client
	r *ArtifactReconciler
}

func newUpgradeLab(t *testing.T) *upgradeLab {
	t.Helper()
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	objs := []client.Object{}
	for _, name := range []string{"leaf-a", "leaf-b"} {
		objs = append(objs,
			&api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("sw-" + name)},
				Status: api.SwitchStatus{Conditions: []metav1.Condition{{Type: api.SwitchConditionSwitchletConnected, Status: metav1.ConditionTrue}}}},
			&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace},
				Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Capabilities: []string{api.SwitchConfigCapabilitySwitchletUpgrade}}}},
			&api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace, UID: types.UID("art-" + name), Generation: 1, Annotations: map[string]string{api.SwitchArtifactMLAGGroupAnnotation: "leaf-a,leaf-b"}},
				Spec: api.SwitchArtifactSpec{SwitchName: name, ManagementPolicy: "Manage", Switchlet: &api.ArtifactSwitchletRelease{URL: "https://releases.example/s", SHA256: strings.Repeat("b", 64)}}})
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&api.Switch{}, &api.SwitchConfig{}, &api.SwitchArtifact{}).Build()
	artifactStagingGate.Lock()
	clear(artifactMarked)
	artifactStagingGate.Unlock()
	return &upgradeLab{t: t, c: c, r: &ArtifactReconciler{Client: c, APIReader: c, AllowSwitchletUpgrades: true}}
}

func (l *upgradeLab) key(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}
}

func (l *upgradeLab) get(name string) *api.SwitchArtifact {
	l.t.Helper()
	a := &api.SwitchArtifact{}
	if err := l.c.Get(l.t.Context(), l.key(name), a); err != nil {
		l.t.Fatal(err)
	}
	return a
}

// run reconciles until the object rests; two passes are enough: the first
// may only write the finalizer.
func (l *upgradeLab) run(name string) *api.SwitchArtifact {
	l.t.Helper()
	for range 2 {
		if _, err := l.r.Reconcile(l.t.Context(), ctrl.Request{NamespacedName: l.key(name)}); err != nil {
			l.t.Fatal(err)
		}
	}
	return l.get(name)
}

// release lets leaf-a go first: both wait for each other until each has said
// that it waits.
func (l *upgradeLab) release() *api.SwitchArtifact {
	l.t.Helper()
	l.run("leaf-a")
	l.run("leaf-b")
	a := l.run("leaf-a")
	if a.Status.ReleasedGeneration != 1 {
		l.t.Fatalf("not released: %+v", a.Status)
	}
	return a
}

func (l *upgradeLab) report(name string, r api.ArtifactSwitchletStatus) {
	l.t.Helper()
	a := l.get(name)
	r.SHA256 = a.Spec.Switchlet.SHA256
	a.Status.Switchlet = &r
	if err := l.c.Status().Update(l.t.Context(), a); err != nil {
		l.t.Fatal(err)
	}
}

func (l *upgradeLab) setSwitch(mod func(*api.Switch)) {
	l.t.Helper()
	sw := &api.Switch{}
	if err := l.c.Get(l.t.Context(), client.ObjectKey{Name: "leaf-a"}, sw); err != nil {
		l.t.Fatal(err)
	}
	status := sw.DeepCopy()
	mod(status)
	sw = status.DeepCopy()
	if err := l.c.Update(l.t.Context(), sw); err != nil {
		l.t.Fatal(err)
	}
	sw.Status = status.Status
	if err := l.c.Status().Update(l.t.Context(), sw); err != nil {
		l.t.Fatal(err)
	}
}

func wantReady(t *testing.T, a *api.SwitchArtifact, status metav1.ConditionStatus, reason, message string) {
	t.Helper()
	c := meta.FindStatusCondition(a.Status.Conditions, "Ready")
	if c == nil || c.Status != status || c.Reason != reason || !strings.Contains(c.Message, message) {
		t.Fatalf("Ready is %+v, want %s %s %q", c, status, reason, message)
	}
}

func TestSwitchletReleaseLifecycle(t *testing.T) {
	l := newUpgradeLab(t)
	a := l.release()
	if !controllerutil.ContainsFinalizer(a, api.SwitchArtifactFinalizer) {
		t.Fatalf("not released: %+v %v", a.Status, a.Finalizers)
	}
	wantReady(t, a, metav1.ConditionFalse, artifactReasonWaitingForSwitch, "not taken it up")
	// The MLAG peer waits, through every phase of the first.
	for _, phase := range []string{"", "Preparing", "Staged", "AwaitingConfirmation", "RollingBack"} {
		if phase != "" {
			l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: phase})
			l.run("leaf-a")
		}
		if b := l.run("leaf-b"); b.Status.ReleasedGeneration != 0 {
			t.Fatalf("%q: both members of the pair released", phase)
		} else {
			wantReady(t, b, metav1.ConditionFalse, artifactReasonWaitingForGroup, "leaf-a")
		}
	}
	l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Confirmed", Final: true, RunningSHA256: strings.Repeat("b", 64)})
	a = l.run("leaf-a")
	wantReady(t, a, metav1.ConditionTrue, "Verified", "")
	if !artifactConfirmed(a) || a.Status.ConfirmedGeneration != 1 || a.Status.RecoveryPhase != "Confirmed" {
		t.Fatalf("%+v", a.Status)
	}
	if b := l.run("leaf-b"); b.Status.ReleasedGeneration != 1 {
		t.Fatalf("the peer was not released: %+v", b.Status)
	}
	// Rolled back: why it failed is on the object, and a rollout sees it.
	l.report("leaf-b", api.ArtifactSwitchletStatus{Generation: 1, Phase: "RolledBack", Reason: "HealthUnverified", Message: "did not stay running", Final: true, RunningSHA256: strings.Repeat("a", 64)})
	b := l.run("leaf-b")
	wantReady(t, b, metav1.ConditionFalse, "HealthUnverified", "did not stay running")
	if !artifactRolledBack(b) || b.Status.RecoveryReason != "HealthUnverified" {
		t.Fatalf("%+v", b.Status)
	}
	// A reinstalled switch runs something else again.
	l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Confirmed", Final: true, RunningSHA256: strings.Repeat("a", 64)})
	wantReady(t, l.run("leaf-a"), metav1.ConditionFalse, "NotRunning", "reinstalled")
}

// declareWatchdog adds spec.watchdog to leaf-a, whose manager and switch support
// it.
func (l *upgradeLab) declareWatchdog() {
	l.t.Helper()
	a := l.get("leaf-a")
	a.Spec.Watchdog = &api.ArtifactSwitchletRelease{URL: "https://releases.example/w", SHA256: strings.Repeat("d", 64)}
	if err := l.c.Update(l.t.Context(), a); err != nil {
		l.t.Fatal(err)
	}
	l.r.AllowWatchdogUpgrades = true
	l.capabilities(api.SwitchConfigCapabilitySwitchletUpgrade, api.SwitchConfigCapabilityWatchdogUpgrade)
}

func (l *upgradeLab) capabilities(names ...string) {
	l.t.Helper()
	sc := &api.SwitchConfig{}
	if err := l.c.Get(l.t.Context(), l.key("leaf-a"), sc); err != nil {
		l.t.Fatal(err)
	}
	sc.Status.Driver.Capabilities = names
	if err := l.c.Status().Update(l.t.Context(), sc); err != nil {
		l.t.Fatal(err)
	}
}

func TestWatchdogReleaseGates(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*upgradeLab)
		want    string
	}{
		"allowed":    {func(*upgradeLab) {}, ""},
		"flag off":   {func(l *upgradeLab) { l.r.AllowWatchdogUpgrades = false }, "--allow-watchdog-upgrades"},
		"old switch": {func(l *upgradeLab) { l.capabilities(api.SwitchConfigCapabilitySwitchletUpgrade) }, "cannot replace its rollback watchdog"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newUpgradeLab(t)
			l.declareWatchdog()
			tc.prepare(l)
			l.run("leaf-a")
			l.run("leaf-b")
			a := l.run("leaf-a")
			if released := a.Status.ReleasedGeneration != 0; released != (tc.want == "") {
				t.Fatalf("released %t: %+v", released, a.Status)
			}
			if tc.want != "" {
				wantReady(t, a, metav1.ConditionFalse, "Blocked", tc.want)
			}
		})
	}
}

// The switch is Ready only with both declared programs.
func TestWatchdogReleaseOutcome(t *testing.T) {
	want := strings.Repeat("d", 64)
	for name, tc := range map[string]struct {
		status *api.ArtifactWatchdogStatus
		ready  bool
	}{
		"installed":        {&api.ArtifactWatchdogStatus{Generation: 1, SHA256: want, Phase: "Confirmed", Final: true, InstalledSHA256: want}, true},
		"not reported":     {nil, false},
		"other installed":  {&api.ArtifactWatchdogStatus{Generation: 1, SHA256: want, Phase: "Confirmed", Final: true, InstalledSHA256: strings.Repeat("e", 64)}, false},
		"other generation": {&api.ArtifactWatchdogStatus{Generation: 7, SHA256: want, Phase: "Confirmed", Final: true, InstalledSHA256: want}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newUpgradeLab(t)
			l.declareWatchdog()
			l.release()
			a := l.get("leaf-a")
			a.Status.Watchdog = tc.status
			if err := l.c.Status().Update(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Confirmed", Final: true, RunningSHA256: strings.Repeat("b", 64)})
			a = l.run("leaf-a")
			if tc.ready {
				wantReady(t, a, metav1.ConditionTrue, "Verified", "")
			} else {
				wantReady(t, a, metav1.ConditionFalse, "WatchdogNotInstalled", "another rollback watchdog")
			}
			if artifactConfirmed(a) != tc.ready {
				t.Fatalf("a rollout sees the wrong outcome: %+v", a.Status)
			}
		})
	}
}

func TestSwitchletReleaseGates(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*upgradeLab)
		reason  string
		want    string
	}{
		"flag off":     {func(l *upgradeLab) { l.r.AllowSwitchletUpgrades = false }, "Blocked", "--allow-switchlet-upgrades"},
		"observe only": {func(l *upgradeLab) { l.r.ObserveOnly = true }, "Blocked", "--observe-only"},
		"paused":       {func(l *upgradeLab) { l.setSwitch(func(s *api.Switch) { s.Spec.Paused = true }) }, reasonSwitchPaused, ""},
		"disconnected": {func(l *upgradeLab) { l.setSwitch(func(s *api.Switch) { s.Status.Conditions = nil }) }, "Blocked", "not connected"},
		"no supervisor": {func(l *upgradeLab) {
			sc := &api.SwitchConfig{}
			if err := l.c.Get(l.t.Context(), l.key("leaf-a"), sc); err != nil {
				l.t.Fatal(err)
			}
			sc.Status.Driver = nil
			if err := l.c.Status().Update(l.t.Context(), sc); err != nil {
				l.t.Fatal(err)
			}
		}, "Blocked", "--supervisor-artifact-url"},
		"second owner": {func(l *upgradeLab) {
			if err := l.c.Create(l.t.Context(), &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "other", UID: "x"}, Spec: api.SwitchArtifactSpec{SwitchName: "leaf-a", ManagementPolicy: "Manage", Switchlet: &api.ArtifactSwitchletRelease{}}}); err != nil {
				l.t.Fatal(err)
			}
		}, "Blocked", "conflicting artifact bundle owner"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newUpgradeLab(t)
			tc.prepare(l)
			a := l.run("leaf-a")
			if a.Status.ReleasedGeneration != 0 {
				t.Fatal("released")
			}
			wantReady(t, a, metav1.ConditionFalse, tc.reason, tc.want)

			// The same gate withdraws a release nobody took up, and leaves one
			// alone that the switch took up.
			for taken, want := range map[bool]int64{false: 0, true: 1} {
				l := newUpgradeLab(t)
				l.release()
				if taken {
					l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Preparing"})
				}
				tc.prepare(l)
				if a := l.run("leaf-a"); a.Status.ReleasedGeneration != want {
					t.Errorf("taken up %t: releasedGeneration %d, want %d", taken, a.Status.ReleasedGeneration, want)
				}
			}
		})
	}
}

// A SwitchArtifact yields only to a waiting marker that this process wrote for
// the object that is there now: any other may be stale, and its switch may be
// changing.
func TestSwitchletReleaseMarkers(t *testing.T) {
	marked := func(name string) bool {
		artifactStagingGate.Lock()
		defer artifactStagingGate.Unlock()
		_, ok := artifactMarked[types.NamespacedName{Namespace: api.SwitchConfigNamespace, Name: name}]
		return ok
	}
	// waiting returns a lab in which leaf-b recorded that it waits for leaf-a,
	// which is changing.
	waiting := func(t *testing.T) *upgradeLab {
		l := newUpgradeLab(t)
		l.release()
		l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Activating"})
		wantReady(t, l.run("leaf-b"), metav1.ConditionFalse, artifactReasonWaitingForGroup, "leaf-a")
		if !marked("leaf-b") {
			t.Fatal("no marker")
		}
		return l
	}
	// again declares another release for leaf-a, whose last one is confirmed.
	again := func(l *upgradeLab) {
		l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Confirmed", Final: true})
		l.run("leaf-a")
		a := l.get("leaf-a")
		a.Generation, a.Spec.Switchlet.SHA256 = 2, strings.Repeat("c", 64)
		if err := l.c.Update(l.t.Context(), a); err != nil {
			l.t.Fatal(err)
		}
	}
	t.Run("of this process", func(t *testing.T) {
		l := waiting(t)
		again(l)
		if a := l.run("leaf-a"); a.Status.ReleasedGeneration != 2 {
			t.Fatalf("leaf-a waits for one that waits for it: %+v", a.Status)
		}
	})
	t.Run("of a process that stopped", func(t *testing.T) {
		l := waiting(t)
		again(l)
		artifactStagingGate.Lock()
		clear(artifactMarked)
		artifactStagingGate.Unlock()
		if a := l.run("leaf-a"); a.Status.ReleasedGeneration == 2 {
			t.Fatal("yielded to a marker that may be stale")
		}
		// Both are known now: exactly one goes.
		l.run("leaf-b")
		a, b := l.run("leaf-a"), l.run("leaf-b")
		if a.Status.ReleasedGeneration != 2 || b.Status.ReleasedGeneration != 0 {
			t.Fatalf("leaf-a released %d, leaf-b %d", a.Status.ReleasedGeneration, b.Status.ReleasedGeneration)
		}
	})
	t.Run("of a pass that went on", func(t *testing.T) {
		l := waiting(t)
		l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Confirmed", Final: true})
		l.run("leaf-a")
		// leaf-b passes the gate, and the write of its release fails: the
		// stored status still says that it waits.
		c := l.r.Client
		l.r.Client = interceptor.NewClient(l.c.(client.WithWatch), interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return errors.New("connection reset")
			},
		})
		for range 2 { // The first pass writes the finalizer.
			_, _ = l.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: l.key("leaf-b")})
		}
		l.r.Client = c
		if !artifactWaitingForGroup(l.get("leaf-b")) || marked("leaf-b") {
			t.Fatal("the stored marker is gone, or the one in memory stays")
		}
		again(l)
		if a := l.run("leaf-a"); a.Status.ReleasedGeneration == 2 {
			t.Fatal("yielded to a release that may have been written")
		}
		l.run("leaf-b")
		a, b := l.run("leaf-a"), l.run("leaf-b")
		if a.Status.ReleasedGeneration != 2 || b.Status.ReleasedGeneration != 0 {
			t.Fatalf("leaf-a released %d, leaf-b %d", a.Status.ReleasedGeneration, b.Status.ReleasedGeneration)
		}
	})
	t.Run("of a predecessor", func(t *testing.T) {
		l := waiting(t)
		again(l)
		b := l.get("leaf-b")
		stored := b.Status
		b.Finalizers = nil
		if err := l.c.Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if err := l.c.Delete(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		b.UID, b.ResourceVersion = "another", ""
		if err := l.c.Create(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		b.Status = stored
		if err := l.c.Status().Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if !artifactWaitingForGroup(b) {
			t.Fatal("no stored marker")
		}
		if a := l.run("leaf-a"); a.Status.ReleasedGeneration == 2 {
			t.Fatal("yielded to the marker of another object")
		}
	})
	t.Run("of a deleted object", func(t *testing.T) {
		l := waiting(t)
		b := l.get("leaf-b")
		b.Finalizers = []string{"example.com/hold"}
		if err := l.c.Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if err := l.c.Delete(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		l.run("leaf-b")
		if marked("leaf-b") {
			t.Fatal("an object being deleted keeps its marker")
		}

		l = waiting(t)
		b = l.get("leaf-b")
		b.Finalizers = nil
		if err := l.c.Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if err := l.c.Delete(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if _, err := l.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: l.key("leaf-b")}); err != nil {
			t.Fatal(err)
		}
		if marked("leaf-b") {
			t.Fatal("a deleted object leaves its marker")
		}
	})
}

func TestNewReleaseWaitsForTheOneInFlight(t *testing.T) {
	l := newUpgradeLab(t)
	l.release()
	l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Activating"})
	a := l.get("leaf-a")
	a.Generation, a.Spec.Switchlet.SHA256 = 2, strings.Repeat("c", 64)
	if err := l.c.Update(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if a = l.run("leaf-a"); a.Status.ReleasedGeneration != 1 {
		t.Fatalf("released over an upgrade in flight: %+v", a.Status)
	}
	wantReady(t, a, metav1.ConditionFalse, artifactReasonWaitingForSwitch, "generation 1 is still in flight")
	l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "RolledBack", Final: true})
	if a = l.run("leaf-a"); a.Status.ReleasedGeneration != 2 || a.Status.RolledBackGeneration == 2 {
		t.Fatalf("%+v", a.Status)
	}
}

// Deleting the object while the switch changes keeps the gate of its pair,
// and does not keep the object of a switch that is gone.
func TestDeletedSwitchletReleaseHoldsTheGate(t *testing.T) {
	gone := func(l *upgradeLab, name string) bool {
		if _, err := l.r.Reconcile(l.t.Context(), ctrl.Request{NamespacedName: l.key(name)}); err != nil {
			l.t.Fatal(err)
		}
		return l.c.Get(l.t.Context(), l.key(name), &api.SwitchArtifact{}) != nil
	}
	start := func(t *testing.T, phase string) *upgradeLab {
		l := newUpgradeLab(t)
		l.release()
		if phase != "" {
			l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: phase})
		}
		l.run("leaf-a")
		a := l.get("leaf-a")
		a.Generation = 2 // As kube-apiserver does with the deletion.
		if err := l.c.Update(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		if err := l.c.Delete(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		return l
	}
	t.Run("in flight", func(t *testing.T) {
		l := start(t, "Activating")
		if gone(l, "leaf-a") {
			t.Fatal("removed while the switch changes")
		}
		if b := l.run("leaf-b"); b.Status.ReleasedGeneration != 0 {
			t.Fatal("the deletion lifted the gate")
		}
		l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: "Confirmed", Final: true})
		if !gone(l, "leaf-a") {
			t.Fatal("kept after the switch settled")
		}
		if b := l.run("leaf-b"); b.Status.ReleasedGeneration != 1 {
			t.Fatal("the gate stays closed")
		}
	})
	t.Run("not taken up", func(t *testing.T) {
		l := start(t, "")
		if gone(l, "leaf-a") {
			t.Fatal("removed before the switch said that it did not start")
		}
		l.report("leaf-a", api.ArtifactSwitchletStatus{Generation: 1, Phase: api.ArtifactSwitchletWithdrawn})
		if !gone(l, "leaf-a") {
			t.Fatal("kept")
		}
	})
	t.Run("switch deleted", func(t *testing.T) {
		l := start(t, "Activating")
		if err := l.c.Delete(t.Context(), &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-a"}}); err != nil {
			t.Fatal(err)
		}
		if !gone(l, "leaf-a") {
			t.Fatal("stuck on a deleted Switch")
		}
	})
	t.Run("switch silent", func(t *testing.T) {
		l := start(t, "Activating")
		late := l.get("leaf-a")
		long := metav1.NewTime(time.Now().Add(-artifactSettleTime - time.Minute))
		late.DeletionTimestamp = &long
		if done, err := l.r.switchletSettled(t.Context(), late); err != nil || done {
			t.Fatalf("given up on a switch that still reports: %t %v", done, err)
		}
		l.setSwitch(func(s *api.Switch) { s.Status.Conditions = nil })
		if done, err := l.r.switchletSettled(t.Context(), l.get("leaf-a")); err != nil || done {
			t.Fatalf("given up at once: %t %v", done, err)
		}
		if done, err := l.r.switchletSettled(t.Context(), late); err != nil || !done {
			t.Fatalf("stuck on a silent switch: %t %v", done, err)
		}
	})
}

func TestRolloutOfASwitchletRelease(t *testing.T) {
	ro := &api.SwitchArtifactRollout{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: api.SwitchConfigNamespace}}
	ro.Spec.Template = api.SwitchArtifactTemplateSpec{ManagementPolicy: "Manage", Switchlet: &api.ArtifactSwitchletRelease{URL: "https://releases.example/s", SHA256: strings.Repeat("b", 64)}}
	if spec := desiredArtifactSpec(ro, "leaf-a"); spec.SwitchName != "leaf-a" || spec.ManagementPolicy != "Manage" || !reflect.DeepEqual(spec.Switchlet, ro.Spec.Template.Switchlet) {
		t.Fatalf("%+v", spec)
	}
	ro.Namespace = "elsewhere"
	if _, err := (&ArtifactRolloutReconciler{}).input(t.Context(), ro); err == nil || !strings.Contains(err.Error(), api.SwitchConfigNamespace) {
		t.Fatalf("a rollout where no switch reads: %v", err)
	}
	ro.Spec.Template.Watchdog = &api.ArtifactSwitchletRelease{SHA256: strings.Repeat("d", 64)}
	if _, err := (&ArtifactRolloutReconciler{}).input(t.Context(), ro); !errors.Is(err, reconcile.TerminalError(nil)) || !strings.Contains(err.Error(), "--allow-watchdog-upgrades") {
		t.Fatalf("a rollout of a watchdog without the flag: %v", err)
	}
	if got := desiredArtifactSpec(ro, "leaf"); got.Watchdog == nil || got.Watchdog.SHA256 != ro.Spec.Template.Watchdog.SHA256 {
		t.Fatalf("the rollout drops the watchdog: %+v", got)
	}
}

// The admission policy lists every status field a switch may not write.
func TestSwitchArtifactPolicyCoversTheStatus(t *testing.T) {
	policy, err := os.ReadFile("../../config/switch-access/switch_policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	st := reflect.TypeFor[api.SwitchArtifactStatus]()
	for i := range st.NumField() {
		name, _, _ := strings.Cut(st.Field(i).Tag.Get("json"), ",")
		if listed := strings.Contains(string(policy), "oldObject.?status.?"+name+".orValue("); listed != (name != "switchlet" && name != "watchdog") {
			t.Errorf("status.%s: in the policy %t", name, listed)
		}
	}
}
