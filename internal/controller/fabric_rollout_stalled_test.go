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

// A switchlet switch that applies a generation out of order while the batch
// already lists maxBatchListed entries is listed as stalled, and reported:
// its MLAG peer in the batch and it change at once, and more switches than
// batchSize are in flight.
func TestRolloutReportsAJoinThatDoesNotFitTheBatch(t *testing.T) {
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
	f.written("x", "R1", false) // written before the rollout tracked it; the switchlet applies it
	f.pending("x", "R2")
	st := f.step(prev)
	if !slices.Contains(st.Stalled, "x") || inBatch(st, "x") {
		t.Fatalf("want x listed as stalled, not in the full batch: stalled %v", st.Stalled)
	}
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer in-000 of x") ||
		!strings.Contains(st.Message, fmt.Sprintf("%d switches in flight", maxBatchListed+1)) {
		t.Fatalf("x is not reported: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	// Reported once: after a resume the next step does not pause again.
	f.in.spec.Resume = "r1"
	st = f.step(st)
	if st.Phase == api.FabricRolloutPaused {
		t.Fatalf("x was reported; after the resume the rollout continues: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A stalled switchlet switch whose written generation has not converged is
// changing although a newer revision is held for it: its switchlet applies
// whatever the SwitchConfig carries. Its MLAG peer is not released as a
// repair next to it, whatever the name order.
func TestRolloutDoesNotReleaseThePeerOfAStalledSwitchletSwitch(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("b", nil)
	f.mlag("a", "b")
	f.written("a", "R1", true)
	f.failed("a")
	f.pending("a", "R2")        // a rolled back; its repair is pending
	f.written("b", "R1", false) // b's switchlet applies R1
	f.pending("b", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"b"}, Failed: []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("R1")}}})
	if inBatch(st, "a") {
		t.Fatalf("a is released while its MLAG peer b's switchlet applies a generation: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}
