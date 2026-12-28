// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// A switchlet watches its SwitchConfig: writing it is the delivery, and the
// switchlet reports attemptedGeneration only when it confirms or reports a
// result. A switch whose released revision is superseded mid-apply still
// applies it: it stays in its batch, and the rollout neither lets it leave
// (that would release more switches than batchSize at once) nor pauses.
func TestRolloutWaitsForASwitchletSwitchWhoseRevisionIsSuperseded(t *testing.T) {
	for _, sent := range []bool{false, true} {
		name := "not reported yet"
		if sent {
			name = "confirmed, not applied"
		}
		t.Run(name, func(t *testing.T) {
			f := newStepFixture(t, api.FabricRollout{})
			f.converged("s", nil)
			f.converged("t", nil)
			f.written("s", "R1", sent)
			f.pending("s", "R2")
			f.pending("t", "R2")
			prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1,
				Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}}
			st := f.step(prev)
			want := []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}
			if !slices.Equal(st.Batch, want) {
				t.Fatalf("want the switchlet switch s to stay the only release until it converges, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
			}
			if st.Phase != api.FabricRolloutProgressing {
				t.Fatalf("want Progressing while the switchlet applies its revision, got %s/%s: %s", st.Phase, st.Reason, st.Message)
			}
		})
	}
}

// The compiler does not hold back a generation that is already written:
// writing it delivered it, so holding it after an abort would report a held
// revision the switch applies anyway.
func TestRolloutDecisionTreatsAWrittenSwitchletConfigAsDelivered(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}},
		Status: api.FabricStatus{Rollout: &api.FabricRolloutStatus{Aborted: true, Phase: api.FabricRolloutAborted}}}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: map[string]string{api.FabricLabel: "dc1"}}}
	// A change, written, not yet reported by the switch.
	current := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "s", Generation: 2}, Spec: unitSpec("R1")}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fabric, sw, current).Build()
	r := &SwitchConfigReconciler{Client: c, APIReader: c, StagedRollout: true}
	if _, held, err := r.rolloutDecision(context.Background(), sw, current.DeepCopy(), true, current.DeepCopy()); err != nil || held != "" {
		t.Fatalf("want nothing held, got %q, %v", held, err)
	}
	// A further change is held.
	next := current.DeepCopy()
	next.Spec = unitSpec("R2")
	if _, held, err := r.rolloutDecision(context.Background(), sw, current.DeepCopy(), true, next); err != nil || held != unitRevision("R2") {
		t.Fatalf("want R2 held, got %q, %v", held, err)
	}
}

// countingReader counts the Gets that reach it.
type countingReader struct {
	client.Reader
	gets int
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets++
	return c.Reader.Get(ctx, key, obj, opts...)
}

// One rollout step reads an object that the inputs of many switches refer
// to without the cache only once, and hands each caller its own copy.
func TestRolloutStepReaderReadsAnObjectOnce(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	subnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "blue"}}
	counter := &countingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(subnet).Build()}
	r := newStepReader(counter)
	for range 3 {
		got := &api.Subnet{}
		if err := r.Get(context.Background(), client.ObjectKey{Name: "blue"}, got); err != nil || got.Name != "blue" {
			t.Fatalf("got %q, %v", got.Name, err)
		}
		got.Name = "changed by the caller"
	}
	for range 2 {
		if err := r.Get(context.Background(), client.ObjectKey{Name: "missing"}, &api.Subnet{}); err == nil {
			t.Fatal("want NotFound for a missing Subnet")
		}
	}
	if counter.gets != 2 {
		t.Fatalf("want 2 reads, one per object, got %d", counter.gets)
	}
}

// outOfOrder plays a switch whose switchlet applies a generation (R1) the
// rollout tracks nowhere, while R2 is held for it. The rollout is paused
// (spec.rollout.paused) so that nothing is released at once.
func outOfOrder(f *stepFixture, name string) *api.FabricRolloutStatus {
	f.written(name, "R1", false)
	f.pending(name, "R2")
	f.in.spec.Paused = true
	return &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing}
}

// A switch whose switchlet applies a generation no batch lists is tracked as
// in flight: in the batch (counting toward batchSize, holding back its MLAG
// peer and the spines, under the progress deadline) until it converged.
func TestRolloutTracksAnOutOfOrderApply(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.converged("t", nil)
	st := outOfOrder(f, "s")
	f.pending("t", "R2")

	st = f.step(st)
	if len(st.Batch) != 1 || !containsRelease(st.Batch, "s", unitRevision("R1")) || !st.Batch[0].Joined {
		t.Fatalf("want s tracked alone in the batch with the generation its switchlet applies (R1), got %v (%s/%s: %s)", st.Batch, st.Phase, st.Reason, st.Message)
	}
	if st.BatchStartedAt == nil {
		t.Fatalf("want a started batch, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	// Nothing else is released while s applies R1 (batchSize 1).
	f.in.spec.Paused = false
	if st = f.step(st); len(st.Batch) != 1 || st.Batch[0].Switch != "s" {
		t.Fatalf("want s to stay the only switch in flight, got %v", releaseNames(st.Batch))
	}
	f.applied("s")
	if st = f.step(st); inBatch(st, "s") && containsRelease(st.Batch, "s", unitRevision("R1")) {
		t.Fatalf("s converged on R1 and leaves the batch: %v", st.Batch)
	}

	// Its MLAG peer not converged: the rollout pauses and says what to do.
	g := newStepFixture(t, api.FabricRollout{})
	g.converged("p", nil)
	g.converged("s", nil)
	g.mlag("p", "s")
	st = outOfOrder(g, "s")
	g.written("p", "R0", true) // sent, not applied, nothing newer pending
	st.Stalled = []string{"p"}
	st = g.step(st)
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonOutOfOrderApply {
		t.Fatalf("want Paused/%s, got %s/%s: %s", api.FabricRolloutReasonOutOfOrderApply, st.Phase, st.Reason, st.Message)
	}
	for _, want := range []string{"s", "MLAG peer p of s is stalled", "resume"} {
		if !strings.Contains(st.Message, want) {
			t.Fatalf("the message must contain %q: %s", want, st.Message)
		}
	}
	if !inBatch(st, "s") {
		t.Fatalf("want s tracked in the batch, got %v", st.Batch)
	}
	g.in.spec.Paused, g.in.spec.Resume = false, "1"
	if st = g.step(st); st.Phase == api.FabricRolloutPaused || !inBatch(st, "s") {
		t.Fatalf("want the resume to continue while s stays tracked, got %v %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}

	// While the rollout is aborted, the switch is listed as stalled instead.
	h := newStepFixture(t, api.FabricRollout{})
	h.converged("u", nil)
	st = outOfOrder(h, "u")
	h.in.spec.Abort = "stop"
	if st = h.step(st); len(st.Batch) != 0 || !slices.Contains(st.Stalled, "u") {
		t.Fatalf("want u listed as stalled while aborted, got batch %v stalled %v (%s)", releaseNames(st.Batch), st.Stalled, st.Message)
	}
}

// A switch that joins the batch (its switchlet applies a generation outside
// the rollout's order) never takes status.rollout.batch past its MaxItems
// of 500: the API server would reject the status write on every attempt,
// and the rollout status would never change again. A switch that does not
// fit is listed as stalled instead.
func TestRolloutListsAJoinThatDoesNotFitTheBatchAsStalled(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{BatchSize: 500})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	for i := range 500 {
		n := fmt.Sprintf("in-%03d", i)
		f.converged(n, nil)
		f.pending(n, "R1")
		prev.Batch = append(prev.Batch, api.FabricRolloutRelease{Switch: n, Revision: unitRevision("R1")})
	}
	f.converged("x", nil)
	f.written("x", "R1", false)
	f.pending("x", "R2")
	st := f.step(prev)
	if len(st.Batch) > 500 {
		t.Fatalf("status.rollout.batch has %d entries, above its MaxItems of 500: the status write is rejected", len(st.Batch))
	}
	if !slices.Contains(st.Stalled, "x") || inBatch(st, "x") {
		t.Fatalf("want x listed as stalled, got stalled %v (%s/%s: %s)", st.Stalled, st.Phase, st.Reason, st.Message)
	}
}

// A failure that happens while the rollout is in another sticky pause
// (here OutOfOrderApply) is named in that pause's message: the resume that
// ends the pause acknowledges it, so it must have been reported.
func TestRolloutReportsAFailureDuringAnOutOfOrderApplyPause(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.converged("z", nil)
	f.mlag("p", "s")
	st := outOfOrder(f, "s")
	f.written("p", "R0", true)
	st.Stalled = []string{"p"}
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply {
		t.Fatalf("setup: want OutOfOrderApply, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	// z rolls back a written revision while paused.
	f.written("z", "R9", true)
	f.failed("z")
	st = f.step(st)
	reported := strings.Contains(st.Message, "z")
	f.in.spec.Paused, f.in.spec.Resume = false, "1"
	st = f.step(st)
	reported = reported || (st.Reason == api.FabricRolloutReasonFailed && strings.Contains(st.Message, "z"))
	if !reported {
		t.Fatalf("z's rollback was never reported as a failure, yet the resume for OutOfOrderApply acknowledged it: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A switch whose switchlet starts applying a generation while its MLAG
// peer is unsettled is reported also when the rollout is already paused
// for another reason (here the peer's failure): the report is added to
// that pause's message, which the resume acknowledges. After the resume
// the MLAG rule holds on its own: nothing else is released while the
// switch is in flight, and its newer revision is not released while its
// peer is rolled back without a fix.
func TestRolloutReportsAnOutOfOrderConflictDuringAnotherPause(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	st := outOfOrder(f, "s")
	// p rolls back a revision written to it (e.g. raced release): Failed pause.
	f.written("p", "R0", true)
	f.failed("p")
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonFailed {
		t.Fatalf("setup: want Paused/Failed for p, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	st = f.step(st)
	if !inBatch(st, "s") {
		t.Fatalf("setup: s should be tracked in the batch, got %v", releaseNames(st.Batch))
	}
	seen := strings.Contains(st.Message, "outside the order of the rollout")
	f.in.spec.Paused, f.in.spec.Resume = false, "1"
	st = f.step(st)
	seen = seen || st.Reason == api.FabricRolloutReasonOutOfOrderApply || strings.Contains(st.Message, "outside the order of the rollout")
	if !seen {
		t.Fatalf("s's switchlet applies R1 while its MLAG peer p is rolled back, but the rollout never reported it (suppressed by the Failed pause, and the resume for p continued): %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if len(st.Batch) != 1 || st.Batch[0].Switch != "s" {
		t.Fatalf("after the resume, want only s in flight, got %v", releaseNames(st.Batch))
	}
	f.applied("s")
	if st = f.step(st); inBatch(st, "s") || inBatch(st, "p") {
		t.Fatalf("s's newer revision must wait while its MLAG peer p is rolled back without a fix, got batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// A switch that joins a batch which already holds batchSize switches takes
// it past batchSize: its switchlet applies the generation on its own, so
// the rollout cannot prevent it, but it pauses and says so.
func TestRolloutPausesWhenAJoinTakesTheBatchPastBatchSize(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("x", nil)
	f.pending("a", "R1")
	f.written("x", "R1", false)
	f.pending("x", "R2")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if len(st.Batch) > f.in.batchSize() && st.Phase != api.FabricRolloutPaused {
		t.Fatalf("%d switches in flight with batchSize %d and no pause or notice: %v %s/%s: %s", len(st.Batch), f.in.batchSize(), releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if !strings.Contains(st.Message, "2 switches in flight, more than batchSize 1") {
		t.Fatalf("want the message to say that the batch exceeds batchSize: %s", st.Message)
	}
}

// The pause for a switchlet that applies a generation the rollout did not
// release says what the rollout sees and which switch it conflicts with.
func TestRolloutPausesForAnOutOfOrderApplyNextToItsPeer(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R1", false) // written before the rollout tracked it, switchlet applying
	f.pending("s", "R2")
	f.written("p", "R0", true) // p sent, not applied
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"p"}})
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "s may be applying a written generation the rollout did not release") ||
		!strings.Contains(st.Message, "MLAG peer p of s is stalled") {
		t.Fatalf("want a pause that says what the rollout sees, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// The compiler writes a held revision only while the batch lists the
// revision it has just compiled: a batch that lists an older revision of the
// switch (compiled from inputs that changed since) gets the switch nothing,
// and the freshly compiled revision is held. So the rollout's compile check
// on a release only keeps such a release from taking a place in the batch;
// it is not what keeps a stale revision off the switch.
func TestRolloutDecisionWritesOnlyTheReleasedRevision(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	for _, tc := range []struct {
		name     string
		released string
		held     bool
	}{
		{"an older revision is released", "Stale", true},
		{"the compiled revision is released", "New", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}},
				Status: api.FabricStatus{Rollout: &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
					Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision(tc.released)}}}}}
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: map[string]string{api.FabricLabel: "dc1"}}}
			current := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "s", Generation: 2}, Spec: unitSpec("Old")}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fabric, sw, current).Build()
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(current), current); err != nil {
				t.Fatal(err)
			}
			r := &SwitchConfigReconciler{Client: c, APIReader: c, StagedRollout: true}
			desired := current.DeepCopy()
			desired.Spec = unitSpec("New")
			_, held, err := r.rolloutDecision(context.Background(), sw, current, true, desired)
			if err != nil {
				t.Fatal(err)
			}
			if (held != "") != tc.held || (tc.held && held != unitRevision("New")) {
				t.Fatalf("want held=%t (the freshly compiled revision), got %q", tc.held, held)
			}
		})
	}
}

// A status paused by a previous manager with the reason's earlier name,
// DeliveryChanged, stays paused until an operator resumes.
func TestRolloutKeepsAPauseWithTheEarlierReasonName(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.pending("a", "R1")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutPaused, Reason: reasonDeliveryChanged, Message: "paused by an earlier manager"}
	if st := f.step(prev); st.Phase != api.FabricRolloutPaused || st.Reason != reasonDeliveryChanged || len(st.Batch) != 0 {
		t.Fatalf("want the pause kept, got %v %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "1"
	if st := f.step(prev); !inBatch(st, "a") {
		t.Fatalf("want the resume to continue, got %v %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}
