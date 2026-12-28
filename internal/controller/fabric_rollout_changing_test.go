// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// a rolled back and its repair is pending; its MLAG peer b
// may be applying R1 and is stalled with R2 held. a goes
// only after b: b's repair is released first.
func TestRolloutReleasesAnUnappliedPeerFirst(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("b", nil)
	f.mlag("a", "b")
	f.written("a", "R1", true)
	f.failed("a")
	f.pending("a", "R2")
	f.written("b", "R1", true)
	f.pending("b", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, Stalled: []string{"b"},
		Failed: []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("R1")}}})
	if !slices.Equal(releaseNames(st.Batch), []string{"b"}) {
		t.Fatalf("want b released alone first, as it may still be applying R1: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// A switchlet switch rejoins with a written generation it has not applied
// and no newer revision held, while its MLAG peer is in the batch: its
// switchlet applies the generation, which cannot be prevented, so it is
// reported once.
func TestRolloutReportsASwitchletRejoinWithoutAHeldRevision(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R1", false)
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer p of s") || !slices.Contains(st.Stalled, "s") {
		t.Fatalf("s's switchlet applies R1 while its MLAG peer p is in flight; want it listed and reported: batch %v stalled %v %s/%s: %s",
			releaseNames(st.Batch), st.Stalled, st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "r1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("reported once: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// The overflowed join is reported once and resumed past; once another
// switch of the full batch converges, x (whose peer in-000 is still in the
// batch) is not reported again.
func TestRolloutDoesNotReportAnOverflowedJoinAgainWhenTheBatchShrinks(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{BatchSize: maxBatchListed})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	for i := range maxBatchListed {
		n := fmt.Sprintf("in-%03d", i)
		f.converged(n, nil)
		f.pending(n, "R1")
		prev.Batch = append(prev.Batch, api.FabricRolloutRelease{Switch: n, Revision: unitRevision("R1")})
	}
	f.converged("x", nil)
	f.mlag("x", "in-000")
	f.written("x", "R1", false)
	f.pending("x", "R2")
	st := f.step(prev)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply {
		t.Fatalf("setup: %s/%s", st.Phase, st.Reason)
	}
	f.in.spec.Resume = "r1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("setup: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.written("in-499", "R1", true)
	f.applied("in-499")
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("x's out-of-order apply was reported and resumed past; it is reported again once the batch has room: %s/%s: %.300s", st.Phase, st.Reason, st.Message)
	}
}

// When both the batch and the stalled list are full, a switch a switchlet
// applies out of order cannot be tracked, and the rollout cannot record
// that it reported it; every step's message names it instead.
func TestRolloutNamesAJoinThatFitsNeitherList(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{BatchSize: maxBatchListed})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	for i := range maxBatchListed {
		n := fmt.Sprintf("in-%03d", i)
		f.converged(n, nil)
		f.pending(n, "R1")
		prev.Batch = append(prev.Batch, api.FabricRolloutRelease{Switch: n, Revision: unitRevision("R1")})
		m := fmt.Sprintf("st-%03d", i)
		f.converged(m, nil)
		f.written(m, "R1", true)
		prev.Stalled = append(prev.Stalled, m)
	}
	f.converged("x", nil)
	f.mlag("x", "in-000")
	// in-000 has its release already: a release not written yet would be
	// withdrawn next to x (see withdrawUnsent), making room in the batch.
	f.written("in-000", "R1", true)
	f.written("x", "R1", false)
	f.pending("x", "R2")
	for i := 0; i < 2; i++ {
		st := f.step(prev)
		if !strings.Contains(st.Message, "x may be applying") || st.StalledNotListed != 1 {
			t.Fatalf("step %d: want x named and counted: stalledNotListed %d, %s/%s: %.400s", i, st.StalledNotListed, st.Phase, st.Reason, st.Message)
		}
		prev = st
	}
}

// While the rollout is aborted, a switch that rejoins with a generation it
// has not applied, next to a changing MLAG peer, is listed and
// reported all the same; the resume ends the pause and the abort.
func TestRolloutReportsARejoinWhileAborted(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R1", true)
	f.written("p", "R1", true)
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutAborted, Reason: api.FabricRolloutReasonAborted, Aborted: true, BatchNumber: 2, Stalled: []string{"p"}})
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer p of s") || !slices.Contains(st.Stalled, "s") {
		t.Fatalf("want s listed and reported while aborted: stalled %v %s/%s: %s", st.Stalled, st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "r1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused || st.Aborted {
		t.Fatalf("the resume ends the pause and the abort: aborted %t %s/%s: %s", st.Aborted, st.Phase, st.Reason, st.Message)
	}
}
