// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// pauseApplier is an engine: it knows what it applied and what it rolled back,
// and an apply ends only when the test lets it.
type pauseApplier struct {
	nopApplier
	mu               sync.Mutex
	status           txn.Status
	started          []int64
	gate             chan struct{}
	code             uint32
	ownershipUnknown bool
}

func (a *pauseApplier) ApplySwitchConfig(_ context.Context, d *swtypes.SwitchConfigDelivery) (ApplyResult, error) {
	a.mu.Lock()
	a.started = append(a.started, d.Generation)
	gate, code := a.gate, a.code
	a.mu.Unlock()
	if gate != nil {
		<-gate
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	g := txn.Generation{UID: d.SwitchConfigUID, Number: d.Generation}
	if code == swerrors.ROLLED_BACK {
		a.status.Failed = &txn.Failure{Generation: g, Reason: "not confirmed"}
		return ApplyResult{Code: code, Message: "not confirmed"}, nil
	}
	a.status.Applied = &g
	return ApplyResult{Ownership: swtypes.OwnershipKnown}, nil
}

func (a *pauseApplier) EngineStatus(context.Context) (txn.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status, nil
}

func (a *pauseApplier) OwnershipUnknown(context.Context) (bool, error) {
	return a.ownershipUnknown, nil
}

func (a *pauseApplier) generations() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.started)
}

// changeConfig changes the SwitchConfig in one write, as the compiler does.
func (e *commandEnv) changeConfig(mod func(*api.SwitchConfig)) {
	e.t.Helper()
	sc := getSwitchConfig(e.t, e.admin)
	base := sc.DeepCopy()
	mod(sc)
	if err := e.admin.Patch(e.t.Context(), sc, client.MergeFrom(base)); err != nil {
		e.t.Fatal(err)
	}
}

func pause(sc *api.SwitchConfig) {
	sc.Annotations = map[string]string{api.SwitchConfigAnnotationPaused: "true", api.SwitchConfigAnnotationPauseReason: "CHG-7"}
}

func resume(sc *api.SwitchConfig) { sc.Annotations = nil }

func withVRF(name string) func(*api.SwitchConfig) {
	return func(sc *api.SwitchConfig) { sc.Spec.VRFs = append(sc.Spec.VRFs, api.SwitchConfigVRF{Name: name}) }
}

// newSyncer starts the watch of a switchlet and returns a function that waits
// until the watch shows the current SwitchConfig and makes one pass.
func (e *commandEnv) newSyncer(a Applier) func() *api.SwitchConfig {
	e.t.Helper()
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a, RequestTimeout: 5 * time.Second, Logf: e.t.Logf})
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.t.Context())
	e.t.Cleanup(cancel)
	go s.informer.Run(ctx.Done())
	return func() *api.SwitchConfig {
		e.t.Helper()
		want := getSwitchConfig(e.t, e.admin).ResourceVersion
		waitFor(e.t, "the watch shows the SwitchConfig", func() bool { c := s.current(); return c != nil && c.ResourceVersion == want })
		s.Sync(e.t.Context())
		return getSwitchConfig(e.t, e.admin)
	}
}

func configured(sc *api.SwitchConfig) metav1.Condition {
	if c := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured); c != nil {
		return *c
	}
	return metav1.Condition{}
}

// A pause changes nothing about the applied generation. A generation written
// before the pause but not started is held, also by a switchlet that started
// during the pause, and after the resume only the newest one is applied.
func TestPauseHoldsAGeneration(t *testing.T) {
	e := newCommandEnv(t)
	createSwitchConfig(t, e.admin)
	a := &pauseApplier{}
	pass := e.newSyncer(a)
	first := pass()
	if first.Status.AppliedGeneration != 1 || !slices.Contains(first.Status.Driver.Capabilities, api.SwitchConfigCapabilityPause) {
		t.Fatalf("%+v", first.Status)
	}

	e.changeConfig(pause)
	sc := pass()
	if sc.Generation != 1 || !reflect.DeepEqual(sc.Status, first.Status) || !slices.Equal(a.generations(), []int64{1}) {
		t.Fatalf("the pause changed the report of an applied generation: generation %d, applies %v\n%+v\nwant\n%+v", sc.Generation, a.generations(), sc.Status, first.Status)
	}

	e.changeConfig(withVRF("Vrf-a"))
	restarted := e.newSyncer(a)
	for _, pass := range []func() *api.SwitchConfig{pass, pass, restarted} {
		sc = pass()
		c := configured(sc)
		if sc.Status.AppliedGeneration != 1 || sc.Status.FailedGeneration != 0 || c.Status != metav1.ConditionFalse || c.Reason != ReasonSwitchPaused || c.ObservedGeneration != 2 || !strings.Contains(c.Message, "CHG-7") {
			t.Fatalf("held generation: %+v", sc.Status)
		}
	}
	if !slices.Equal(a.generations(), []int64{1}) {
		t.Fatalf("applied while paused: %v", a.generations())
	}

	e.changeConfig(func(sc *api.SwitchConfig) { withVRF("Vrf-b")(sc); resume(sc) })
	sc = pass()
	if sc.Status.AppliedGeneration != 3 || configured(sc).Status != metav1.ConditionTrue || !slices.Equal(a.generations(), []int64{1, 3}) {
		t.Fatalf("after the resume: applies %v, %+v", a.generations(), sc.Status)
	}
}

// A pause that the watch does not show yet holds the generation as well.
func TestPauseIsReadBeforeAGenerationStarts(t *testing.T) {
	e := newCommandEnv(t)
	before := createSwitchConfig(t, e.admin)
	e.changeConfig(pause)
	a := &pauseApplier{}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.informer.GetStore().Add(before); err != nil {
		t.Fatal(err)
	}
	if retry := s.Sync(t.Context()); retry != pauseRecheck {
		t.Fatalf("looks again after %s", retry)
	}
	if got := a.generations(); len(got) != 0 {
		t.Fatalf("applied %v", got)
	}
	if c := configured(getSwitchConfig(t, e.admin)); c.Reason != ReasonSwitchPaused {
		t.Fatalf("%+v", c)
	}
}

// A generation that is being applied when the pause arrives ends as it would
// without one, and its end is reported.
func TestPauseDoesNotInterruptAGeneration(t *testing.T) {
	for name, code := range map[string]uint32{"confirmed": 0, "rolled back": swerrors.ROLLED_BACK} {
		t.Run(name, func(t *testing.T) {
			e := newCommandEnv(t)
			createSwitchConfig(t, e.admin)
			a := &pauseApplier{gate: make(chan struct{}), code: code}
			pass := e.newSyncer(a)
			done := make(chan *api.SwitchConfig)
			go func() { done <- pass() }()
			waitFor(t, "the generation starts", func() bool { return len(a.generations()) == 1 })
			e.changeConfig(pause)
			close(a.gate)
			for _, sc := range []*api.SwitchConfig{<-done, pass()} {
				if code == 0 && (sc.Status.AppliedGeneration != 1 || configured(sc).Reason != ReasonApplied) ||
					code != 0 && (sc.Status.FailedGeneration != 1 || configured(sc).Reason != ReasonRolledBack) {
					t.Fatalf("%+v", sc.Status)
				}
			}
		})
	}
}

// Sending the applied generation again to confirm its claims is a new
// transaction: it waits for the resume, and the generation stays applied.
func TestPauseHoldsTheConfirmationOfClaims(t *testing.T) {
	e := newCommandEnv(t)
	createSwitchConfig(t, e.admin)
	a := &pauseApplier{}
	pass := e.newSyncer(a)
	pass()
	a.ownershipUnknown = true
	e.changeConfig(func(sc *api.SwitchConfig) { pause(sc); sc.Annotations[ConfirmOwnershipAnnotation] = "1" })
	sc := pass()
	if c := configured(sc); len(a.generations()) != 1 || sc.Status.AppliedGeneration != 1 || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "paused") {
		t.Fatalf("applies %v, %+v", a.generations(), sc.Status)
	}
	e.changeConfig(func(sc *api.SwitchConfig) { delete(sc.Annotations, api.SwitchConfigAnnotationPaused) })
	if pass(); len(a.generations()) != 2 {
		t.Fatalf("applies after the resume: %v", a.generations())
	}
}

// A paused switch refuses the commands that change it and runs those that
// read. A refused command does not run after the resume, also not on a
// restarted switchlet. A switch without a SwitchConfig cannot know a pause and
// refuses too.
func TestPauseRefusesCommands(t *testing.T) {
	e := newCommandEnv(t)
	fc := &fakeCommander{boot: "6f1c3c1e-0000-4000-8000-00000000000a"}
	_, stop := e.startWith(fc, nopApplier{})
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	run := func(id string, r api.SwitchCommandRequest) api.SwitchCommandStatus {
		t.Helper()
		r.ID = id
		if err := e.issue(valid(r)); err != nil {
			t.Fatal(err)
		}
		return e.waitFor(id)
	}
	reboot := api.SwitchCommandRequest{Command: api.SwitchCommandReboot}

	e.changeConfig(pause)
	if st := run("release", api.SwitchCommandRequest{Command: api.SwitchCommandReleaseClaims, Claims: []string{"VRF/x"}}); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonPaused {
		t.Fatalf("ReleaseClaims: %+v", st)
	}
	if st := run("claim", api.SwitchCommandRequest{Command: api.SwitchCommandClaimVLANs, VLANs: []api.SwitchCommandVLAN{{VLANID: 10, SwitchVLANUID: "uid-a"}}}); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonPaused {
		t.Fatalf("ClaimVLANs: %+v", st)
	}
	if st := run("read", api.SwitchCommandRequest{Command: api.SwitchCommandShowVersion}); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("ShowVersion: %+v", st)
	}
	if st := run("refused", reboot); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonPaused || !strings.Contains(st.Message, "CHG-7") || !strings.Contains(st.Message, "does not run later") {
		t.Fatalf("Reboot: %+v", st)
	}

	e.changeConfig(resume)
	time.Sleep(time.Second)
	stop()
	_, stop = e.startWith(fc, nopApplier{})
	time.Sleep(time.Second)
	if got := strings.Join(fc.runs(), ","); got != "read" {
		t.Fatalf("ran %s", got)
	}
	if st := run("resumed", reboot); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("Reboot after the resume: %+v", st)
	}
	stop()

	_, stop = e.startWith(fc, nopApplier{})
	defer stop()
	if err := e.admin.Delete(t.Context(), getSwitchConfig(t, e.admin)); err != nil {
		t.Fatal(err)
	}
	if st := run("unknown", reboot); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonPauseUnknown {
		t.Fatalf("Reboot without a SwitchConfig: %+v", st)
	}
	if got := strings.Join(fc.runs(), ","); got != "read,resumed" {
		t.Fatalf("ran %s", got)
	}
}

// A release that the switch did not take up is not started while the switch is
// paused. One that it took up goes on.
func TestPauseAndUpgrades(t *testing.T) {
	e := newCommandEnv(t)
	createSwitchConfig(t, e.admin)
	e.changeConfig(pause)
	f := &fakeSupervisor{state: UpgradeState{Enabled: true, Settled: true}, running: sha("a"), fetchErr: errors.New("no such host")}
	stop := e.startUpgrades(f)
	e.declare(sha("b"))
	e.release()
	time.Sleep(time.Second)
	if r := e.artifact().Status.Switchlet; r != nil {
		t.Fatalf("taken up while paused: %+v", r)
	}
	e.changeConfig(resume)
	e.waitReport("taken up after the resume", func(r *api.ArtifactSwitchletStatus) bool { return r.Reason == UpgradeReasonDownloadFailed })
	stop()

	e.changeConfig(pause)
	f.set(func(f *fakeSupervisor) { f.fetchErr = nil })
	e.startUpgrades(f)
	e.waitReport("goes on while paused", phase("Staged"))
	wantInstalls(t, f, 1)
}

// The pause is read from the SwitchConfig of the switch's provisioning
// generation, which does not have the name of the Switch.
func TestPauseOfTheCurrentObjectName(t *testing.T) {
	e := newCommandEnv(t)
	for _, sc := range []*api.SwitchConfig{
		{ObjectMeta: metav1.ObjectMeta{Name: "leaf"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "leaf-g2", Annotations: map[string]string{api.SwitchConfigAnnotationPaused: "true"}}},
	} {
		sc.Namespace, sc.Spec.SchemaVersion = api.SwitchConfigNamespace, 1
		if err := e.admin.Create(t.Context(), sc); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]error{"": nil, "leaf-g2": errSwitchPaused, "leaf-g3": errPauseUnknown} {
		s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", ObjectName: name, Username: e.user, Applier: nopApplier{}, RequestTimeout: 5 * time.Second, Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.checkPause(t.Context()); !errors.Is(err, want) || (want != nil && name == "leaf-g3" && !strings.Contains(err.Error(), "leaf-g3")) {
			t.Errorf("object name %q: %v, want %v", name, err, want)
		}
	}
}
