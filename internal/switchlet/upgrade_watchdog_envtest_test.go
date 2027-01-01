// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func (f *fakeSupervisor) WatchdogState(context.Context) (*WatchdogState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.watchdog
	return &st, f.watchdogErr
}

func (f *fakeSupervisor) InstallWatchdog(_ context.Context, r UpgradeRequest) (*WatchdogState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watchdogs = append(f.watchdogs, r)
	f.watchdog.Owner, f.watchdog.Generation, f.watchdog.SHA256 = r.Owner, r.Generation, r.SHA256
	f.watchdog.Phase, f.watchdog.Reason, f.watchdog.Settled, f.watchdog.Final = "Staged", "", false, false
	st := f.watchdog
	return &st, nil
}

// watchdogEnv is a switch with the switchlet a and the watchdog c.
func watchdogEnv(t *testing.T) (*commandEnv, *fakeSupervisor) {
	return newCommandEnv(t), &fakeSupervisor{running: sha("a"), state: UpgradeState{Enabled: true, Settled: true},
		watchdog: WatchdogState{Enabled: true, Settled: true, Installed: sha("c")}}
}

// declareBoth declares and releases a switchlet and a watchdog.
func (e *commandEnv) declareBoth(switchlet, watchdog string) {
	e.t.Helper()
	e.declare(switchlet)
	a := e.artifact()
	a.Spec.Watchdog = &api.ArtifactSwitchletRelease{URL: "https://releases.example/watchdog", SHA256: watchdog}
	if err := e.admin.Update(e.t.Context(), a); err != nil {
		e.t.Fatal(err)
	}
	e.release()
}

func (e *commandEnv) waitWatchdog(what string, ok func(*api.ArtifactWatchdogStatus) bool) *api.SwitchArtifact {
	e.t.Helper()
	var a *api.SwitchArtifact
	for range 200 {
		if a = e.artifact(); a.Status.Watchdog != nil && ok(a.Status.Watchdog) {
			return a
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Fatalf("%s: last report %+v, switchlet %+v", what, a.Status.Watchdog, a.Status.Switchlet)
	return nil
}

func (f *fakeSupervisor) watchdogRequests() []UpgradeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.watchdogs)
}

// The switchlet is requested only after its watchdog is confirmed, and the
// generation is claimed all the time.
func TestWatchdogIsReplacedFirst(t *testing.T) {
	e, f := watchdogEnv(t)
	stop := e.startUpgrades(f)
	e.declareBoth(sha("b"), sha("d"))
	for _, phase := range []string{"Staged", "Rehearsing", "Proving"} {
		f.set(func(f *fakeSupervisor) {
			if f.watchdog.Owner != "" {
				f.watchdog.Phase = phase
			}
		})
		a := e.waitWatchdog(phase, func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == phase })
		if r := a.Status.Switchlet; r == nil || r.Phase != api.ArtifactSwitchletPreparing || r.Reason != UpgradeReasonWatchdog || r.Settled() {
			t.Fatalf("%s: the generation is not claimed: %+v", phase, r)
		}
		wantInstalls(t, f, 0)
	}
	// A restart of the switchlet goes on.
	stop()
	stop = e.startUpgrades(f)
	f.set(func(f *fakeSupervisor) {
		f.watchdog.Phase, f.watchdog.Installed, f.watchdog.Settled, f.watchdog.Final = "Confirmed", sha("d"), true, true
	})
	e.waitReport("staged", phase("Staged"))
	a := e.artifact()
	if w := a.Status.Watchdog; w.Phase != "Confirmed" || !w.Final || w.InstalledSHA256 != sha("d") || w.Generation != a.Generation {
		t.Fatalf("%+v", w)
	}
	if got := f.watchdogRequests(); len(got) != 1 || got[0] != (UpgradeRequest{Owner: string(a.UID), Target: "leaf", Generation: a.Generation, SHA256: sha("d")}) {
		t.Fatalf("%+v", got)
	}
	f.set(func(f *fakeSupervisor) {
		f.running, f.state.Phase, f.state.Settled, f.state.Final = sha("b"), "Confirmed", true, true
	})
	e.waitReport("confirmed", phase("Confirmed"))
	// Restarted, also without the journals: nothing is done again.
	stop()
	f.set(func(f *fakeSupervisor) {
		f.state, f.watchdog = UpgradeState{Enabled: true, Settled: true}, WatchdogState{Enabled: true, Settled: true, Installed: sha("c")}
	})
	e.startUpgrades(f)
	e.waitWatchdog("another one is installed now", func(w *api.ArtifactWatchdogStatus) bool { return w.InstalledSHA256 == sha("c") })
	wantInstalls(t, f, 1)
	if got := f.watchdogRequests(); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}

// A failed watchdog ends the generation: neither it nor the switchlet is
// installed, also after a restart and without the journal.
func TestFailedWatchdogEndsTheRelease(t *testing.T) {
	e, f := watchdogEnv(t)
	stop := e.startUpgrades(f)
	e.declareBoth(sha("b"), sha("d"))
	e.waitWatchdog("staged", func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == "Staged" })
	// Not started, for example because another SONiC image runs now, is no failure:
	// it is requested again, and the switchlet still waits.
	f.set(func(f *fakeSupervisor) {
		f.watchdog.Phase, f.watchdog.Reason, f.watchdog.Settled = "RolledBack", "NotStarted", true
	})
	for range 100 {
		if len(f.watchdogRequests()) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.set(func(f *fakeSupervisor) {
		f.watchdog.Phase, f.watchdog.Reason, f.watchdog.Detail, f.watchdog.Settled, f.watchdog.Final = "RolledBack", "ProofFailed", "a pass failed", true, true
	})
	r := e.waitReport("failed", phase("RolledBack"))
	if !r.Final || r.Reason != UpgradeReasonWatchdogFailed || !strings.Contains(r.Message, "a pass failed") || r.RunningSHA256 != sha("a") {
		t.Fatalf("%+v", r)
	}
	if w := e.artifact().Status.Watchdog; w == nil || w.Phase != "RolledBack" || w.Reason != "ProofFailed" || !w.Final || w.InstalledSHA256 != sha("c") {
		t.Fatalf("%+v", w)
	}
	stop()
	f.set(func(f *fakeSupervisor) {
		f.watchdog = WatchdogState{Enabled: true, Settled: true, Installed: sha("c")}
	})
	e.startUpgrades(f)
	wantInstalls(t, f, 0)
	if got := f.watchdogRequests(); len(got) != 2 {
		t.Fatalf("%+v", got)
	}
}

// What is there already is not replaced, and the generation ends Confirmed.
func TestInstalledWatchdogIsKept(t *testing.T) {
	e, f := watchdogEnv(t)
	e.startUpgrades(f)
	e.declareBoth(sha("a"), sha("c"))
	if r := e.waitReport("confirmed", phase("Confirmed")); !r.Final || r.Reason != UpgradeReasonAlreadyRunning {
		t.Fatalf("%+v", r)
	}
	if w := e.artifact().Status.Watchdog; w == nil || w.Phase != "Confirmed" || w.Reason != UpgradeReasonAlreadyInstalled || w.InstalledSHA256 != sha("c") {
		t.Fatalf("%+v", w)
	}
	wantInstalls(t, f, 0)
	if got := f.watchdogRequests(); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Without an answer about the watchdog the switchlet is not replaced.
func TestReleaseWaitsForTheWatchdogState(t *testing.T) {
	e, f := watchdogEnv(t)
	f.watchdogErr = errors.New("the journal is damaged")
	e.startUpgrades(f)
	e.declareBoth(sha("b"), sha("d"))
	e.waitWatchdog("refused", func(w *api.ArtifactWatchdogStatus) bool {
		return w.Reason == UpgradeReasonRefused && strings.Contains(w.Message, "damaged")
	})
	f.set(func(f *fakeSupervisor) { f.watchdogErr, f.watchdog.Enabled = nil, false })
	e.waitWatchdog("old supervisor", func(w *api.ArtifactWatchdogStatus) bool { return strings.Contains(w.Message, "run ZTP again") })
	f.set(func(f *fakeSupervisor) { f.watchdog.Enabled, f.fetchErr = true, ErrUpgradeDigest })
	e.waitWatchdog("digest", func(w *api.ArtifactWatchdogStatus) bool { return w.Reason == UpgradeReasonDigestMismatch })
	if r := e.artifact().Status.Switchlet; r.Settled() || !strings.Contains(r.Message, "digest") {
		t.Fatalf("%+v", r)
	}
	wantInstalls(t, f, 0)
}

// A withdrawn release is reported until the watchdog has settled, and its
// switchlet is not installed.
func TestDeletedReleaseIsReportedUntilTheWatchdogSettles(t *testing.T) {
	e, f := watchdogEnv(t)
	e.startUpgrades(f)
	e.declareBoth(sha("b"), sha("d"))
	e.waitWatchdog("staged", func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == "Staged" })
	if err := e.admin.Delete(t.Context(), e.artifact()); err != nil {
		t.Fatal(err)
	}
	f.set(func(f *fakeSupervisor) { f.watchdog.Phase = "Proving" })
	if a := e.waitWatchdog("proving", func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == "Proving" }); a.Status.Switchlet.Settled() {
		t.Fatalf("%+v", a.Status.Switchlet)
	}
	f.set(func(f *fakeSupervisor) {
		f.watchdog.Phase, f.watchdog.Settled, f.watchdog.Final, f.watchdog.Installed = "Confirmed", true, true, sha("d")
	})
	if r := e.waitReport("withdrawn", phase(api.ArtifactSwitchletWithdrawn)); !r.Settled() {
		t.Fatalf("%+v", r)
	}
	wantInstalls(t, f, 0)
	a := e.artifact()
	a.Finalizers = nil
	if err := e.admin.Update(t.Context(), a); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
}

// A release that is withdrawn with Observe while its watchdog is proven: the last
// report says what became of the watchdog.
func TestWithdrawnReleaseReportsItsWatchdog(t *testing.T) {
	for _, tc := range []struct {
		name, phase, reason, installed, message string
		final                                   bool
	}{
		{"kept", "Confirmed", "", "d", "which stays", true},
		{"rolled back", "RolledBack", "ProofFailed", "c", "is not installed", true},
		{"not started", "RolledBack", "NotStarted", "c", "nothing was installed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := watchdogEnv(t)
			e.startUpgrades(f)
			e.declareBoth(sha("b"), sha("d"))
			e.waitWatchdog("staged", func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == "Staged" })
			f.set(func(f *fakeSupervisor) { f.watchdog.Phase, f.watchdog.Installed = "Proving", sha("d") })
			a := e.waitWatchdog("proving", func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == "Proving" })
			a.Spec.ManagementPolicy = "Observe"
			if err := e.admin.Update(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			f.set(func(f *fakeSupervisor) {
				f.watchdog.Phase, f.watchdog.Reason, f.watchdog.Installed = tc.phase, tc.reason, sha(tc.installed)
				f.watchdog.Settled, f.watchdog.Final = true, tc.final
			})
			r := e.waitReport("withdrawn", phase(api.ArtifactSwitchletWithdrawn))
			if !strings.Contains(r.Message, tc.message) || strings.Contains(r.Message, "before anything") {
				t.Errorf("%s", r.Message)
			}
			if w := e.artifact().Status.Watchdog; w.Phase != tc.phase || w.Reason != tc.reason || w.Final != tc.final || w.InstalledSHA256 != sha(tc.installed) || strings.Contains(w.Message, "tried again") {
				t.Errorf("%+v", w)
			}
			wantInstalls(t, f, 0)
			if got := f.watchdogRequests(); len(got) != 1 {
				t.Errorf("%+v", got)
			}
		})
	}
}

// The watch may deliver a withdrawal late. The end of the watchdog must not be
// reported as the final failure of the release then.
func TestLateWithdrawalIsNotReportedAsFailed(t *testing.T) {
	e, f := watchdogEnv(t)
	stop := e.startUpgrades(f)
	e.declareBoth(sha("b"), sha("d"))
	seen := e.waitWatchdog("staged", func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == "Staged" })
	stop()
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: nopApplier{}, Upgrader: f, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	withdrawn := seen.DeepCopy()
	withdrawn.Spec.ManagementPolicy = "Observe"
	if err := e.admin.Update(t.Context(), withdrawn); err != nil {
		t.Fatal(err)
	}
	f.set(func(f *fakeSupervisor) {
		f.watchdog.Phase, f.watchdog.Reason, f.watchdog.Settled, f.watchdog.Final = "RolledBack", "ProofFailed", true, true
	})
	wd, _ := f.WatchdogState(t.Context())
	if done, after := s.syncWatchdog(t.Context(), seen, wd, nil); done || after <= 0 {
		t.Errorf("done %t, after %s", done, after)
	}
	if r := e.artifact().Status.Switchlet; r.Phase != api.ArtifactSwitchletPreparing || r.Final {
		t.Errorf("%+v", r)
	}
}

func TestWithdrawnWatchdog(t *testing.T) {
	status := func(phase string, final bool) *api.ArtifactWatchdogStatus {
		return &api.ArtifactWatchdogStatus{Generation: 2, Phase: phase, Final: final}
	}
	for name, tc := range map[string]struct {
		cur     *api.ArtifactWatchdogStatus
		err     error
		phase   string
		message string
		unknown bool
	}{
		"none":                    {nil, nil, "", "before anything", false},
		"none, no answer":         {nil, errors.New("x"), "", "before anything", false},
		"not requested":           {status("Preparing", false), nil, "Withdrawn", "before anything", false},
		"perhaps requested":       {status("Preparing", false), errors.New("x"), "", "", true},
		"installed, no answer":    {status("Proving", false), errors.New("x"), "", "", true},
		"installed, journal lost": {status("Proving", false), nil, "Withdrawn", "see status.watchdog", false},
		"reported before":         {status("Confirmed", true), errors.New("x"), "Confirmed", "which stays", false},
	} {
		a := &api.SwitchArtifact{Status: api.SwitchArtifactStatus{Watchdog: tc.cur}}
		wd := &WatchdogState{Installed: sha("c"), Owner: "other"}
		if tc.err != nil {
			wd = nil
		}
		w, message, known := withdrawnWatchdog(a, 2, wd, tc.err)
		if known == tc.unknown || !strings.Contains(message, tc.message) || (w != nil) != (tc.phase != "") || w != nil && w.Phase != tc.phase {
			t.Errorf("%s: %+v %q %t", name, w, message, known)
		}
	}
}

// An upgrade that began in another SONiC image is reported with the image to
// boot, not as one that goes on.
func TestWatchdogOfAnotherImage(t *testing.T) {
	e, f := watchdogEnv(t)
	e.startUpgrades(f)
	e.declareBoth(sha("b"), sha("d"))
	e.waitWatchdog("staged", func(w *api.ArtifactWatchdogStatus) bool { return w.Phase == "Staged" })
	f.set(func(f *fakeSupervisor) {
		f.watchdog.Phase, f.watchdog.Reason, f.watchdog.Detail = "Proving", WatchdogOtherImage, "boot SONiC-OS-one"
	})
	a := e.waitWatchdog("other image", func(w *api.ArtifactWatchdogStatus) bool { return w.Reason == WatchdogOtherImage })
	if w := a.Status.Watchdog; !strings.Contains(w.Message, "boot SONiC-OS-one") || strings.Contains(w.Message, "three good passes") {
		t.Fatalf("%+v", w)
	}
	if r := a.Status.Switchlet; r.Settled() || !strings.Contains(r.Message, "boot SONiC-OS-one") {
		t.Fatalf("%+v", r)
	}
}

// Confirmed in one SONiC image is not installed in the other: the switchlet
// must not go on without it. A failed version stays failed.
func TestConfirmedWatchdogMustBeInstalled(t *testing.T) {
	a := &api.SwitchArtifact{Spec: api.SwitchArtifactSpec{Watchdog: &api.ArtifactSwitchletRelease{SHA256: sha("d")}}}
	a.Generation = 2
	for _, tc := range []struct{ reported, installed, want string }{
		{"Confirmed", "d", "Confirmed"}, {"Confirmed", "c", ""}, {"RolledBack", "c", "RolledBack"},
	} {
		a.Status.Watchdog = &api.ArtifactWatchdogStatus{Generation: 2, Phase: tc.reported, Final: true}
		if got := watchdogVerdict(a, &WatchdogState{Settled: true, Installed: sha(tc.installed)}); got.Phase != tc.want {
			t.Errorf("%+v: %+v", tc, got)
		}
	}
}

func TestWatchdogCapabilityFollowsTheSupervisor(t *testing.T) {
	f := &fakeSupervisor{watchdog: WatchdogState{Enabled: true, Settled: true}}
	s := &Switchlet{cfg: Config{Upgrader: f}, upgrades: &upgradeRunner{}}
	s.upgrades.enabled.Store(true)
	has := func() bool {
		st := &api.SwitchConfigStatus{}
		s.base(st)
		return slices.Contains(st.Driver.Capabilities, api.SwitchConfigCapabilityWatchdogUpgrade)
	}
	for _, step := range []struct {
		change func()
		want   bool
	}{
		{func() {}, true},
		{func() { f.watchdogErr = errors.New("damaged") }, false},
		{func() { f.watchdogErr = nil }, true},
		{func() { f.watchdog.Enabled = false }, false},
	} {
		step.change()
		if _, _ = s.syncWatchdogState(t.Context()); has() != step.want {
			t.Fatalf("capability %t, want %t", has(), step.want)
		}
	}
}
