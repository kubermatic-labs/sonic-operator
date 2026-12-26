// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A generation with more EVPN entries than the switch can check one at a
// time within a transaction's deadline is sent in parts, in order (#142).
func TestSwitchConfigDeliveryLimitsEVPNEntries(t *testing.T) {
	var staged []*stagedEntry
	staged = append(staged, &stagedEntry{id: "VXLANTunnel/vtep", kind: "VXLANTunnel"})
	for i := range 10 {
		staged = append(staged, &stagedEntry{id: fmt.Sprintf("VLANVNI/v%d", i), kind: "VLANVNI"})
		staged = append(staged, &stagedEntry{id: fmt.Sprintf("VRF/r%d", i), kind: "VRF"})
	}
	d := &SwitchConfigDelivery{MaxEVPNEntries: 4}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "sc-uid", Generation: 2}}
	report := &deliveryReport{sources: map[string]sourceApply{}}
	sent := d.limitEVPNEntries(sc, staged, report)
	// The tunnel and three mappings, with the VRFs between them; the cut is
	// before the fifth EVPN entry.
	if len(sent) != 7 || sent[6].id != "VRF/r2" || !report.deferred {
		t.Fatalf("sent %d entries, deferred=%v", len(sent), report.deferred)
	}
	for _, e := range staged[7:] {
		if s, ok := report.sources[e.id]; !ok || s.status != metav1.ConditionUnknown {
			t.Fatalf("%s not reported deferred: %+v", e.id, s)
		}
	}
	for _, e := range sent {
		if _, ok := report.sources[e.id]; ok {
			t.Fatalf("%s sent and deferred", e.id)
		}
	}
	report = &deliveryReport{sources: map[string]sourceApply{}}
	if sent := d.limitEVPNEntries(sc, staged[:7], report); len(sent) != 7 || report.deferred {
		t.Fatalf("a generation within the limit was cut: %d %v", len(sent), report.deferred)
	}
	report = &deliveryReport{sources: map[string]sourceApply{}}
	if sent := (&SwitchConfigDelivery{}).limitEVPNEntries(sc, staged, report); len(sent) != 15 || !report.deferred {
		t.Fatalf("default limit: %d %v", len(sent), report.deferred)
	}
}

// The entries of the generation awaiting its confirmation are never cut
// (#180): an EVPN entry earlier in compile order that has become stageable
// since must not push one of them past the limit, or the switch would not
// receive every entry it applied, would refuse the confirmation and roll the
// generation back at its deadline.
func TestSwitchConfigDeliveryLimitKeepsTheGenerationInFlight(t *testing.T) {
	d := &SwitchConfigDelivery{MaxEVPNEntries: 2}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "sc-uid", Generation: 2}}
	entry := func(id, kind string) *stagedEntry { return &stagedEntry{id: id, kind: kind} }
	// The first round sent v1 and v2; v0 was not stageable then.
	sent := []*stagedEntry{entry("VLANVNI/v1", "VLANVNI"), entry("VLANVNI/v2", "VLANVNI")}
	awaiting := &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm"}
	answered := []agent.SwitchConfigEntryResult{{Attempted: true}, {Attempted: true}}
	d.rememberInFlight(sc, sent, &agent.SwitchConfigDelivery{}, answered, &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true}, awaiting)
	staged := []*stagedEntry{entry("VLANVNI/v0", "VLANVNI"), entry("VLANVNI/v1", "VLANVNI"), entry("VRF/r", "VRF"), entry("VLANVNI/v2", "VLANVNI"), entry("VLANVNI/v3", "VLANVNI")}
	report := &deliveryReport{sources: map[string]sourceApply{}}
	out := d.limitEVPNEntries(sc, staged, report)
	ids := map[string]bool{}
	for _, e := range out {
		ids[e.id] = true
	}
	if !ids["VLANVNI/v1"] || !ids["VLANVNI/v2"] {
		t.Fatalf("an entry of the generation in flight was cut: %v", ids)
	}
	if ids["VLANVNI/v0"] || ids["VLANVNI/v3"] || ids["VRF/r"] || !report.deferred {
		t.Fatalf("the limit does not hold for the other entries: %v deferred=%v", ids, report.deferred)
	}
	// Another generation is cut as usual.
	next := sc.DeepCopy()
	next.Generation++
	report = &deliveryReport{sources: map[string]sourceApply{}}
	if out := d.limitEVPNEntries(next, staged, report); len(out) != 3 || out[0].id != "VLANVNI/v0" || out[1].id != "VLANVNI/v1" || out[2].id != "VRF/r" {
		t.Fatalf("generation 3: %+v", out)
	}
}

// A round that applied its part of the generation is followed soon by the
// round with the rest, without growing the backoff of unapplied rounds.
func TestSwitchConfigDeliveryContinuesDeferredRounds(t *testing.T) {
	d := &SwitchConfigDelivery{}
	for range 3 {
		if retry := d.retryAfterRound("leaf", 2, false, false, true); retry != switchConfigContinueRetry {
			t.Fatalf("continued round retried after %s", retry)
		}
	}
	if retry := d.retryAfterRound("leaf", 2, false, false, false); retry != switchConfigDeliveryRetry {
		t.Fatalf("first unapplied round retried after %s", retry)
	}
	if (&deliveryReport{deferred: true, round: &sourceApply{}}).continues() {
		t.Fatal("a failed round continues")
	}
	if !(&deliveryReport{deferred: true}).continues() {
		t.Fatal("a deferred round does not continue")
	}
}

// When the switch rolls back a part of a generation sent in parts, the
// status names the objects that an earlier part applied and that stay in
// place, instead of implying that the whole generation was undone (#180).
func TestSwitchConfigDeliveryRollbackOfAPartNamesWhatStays(t *testing.T) {
	report := &deliveryReport{sources: map[string]sourceApply{
		"VLANVNI/v1": {applied: true, configured: true, running: true, persisted: true},
		"VLANVNI/v9": failedApply(appliedReasonRolledBack, "generation 2 rolled back: verification failed"),
		// Written by the per-kind reconciler, not by a SwitchConfig part.
		"Breakout/Ethernet0": {applied: true, configured: true, running: true, persisted: true, perKind: true},
	}, rolledBack: true}
	report.failRound(nil, failedApply(appliedReasonRolledBack, "generation 2 rolled back: verification failed"))
	st := &api.SwitchConfigStatus{AppliedGeneration: 1}
	report.summarize(2, st)
	if st.FailedGeneration != 2 {
		t.Fatalf("failedGeneration %d", st.FailedGeneration)
	}
	c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured)
	if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "1 objects of the generation that an earlier part or generation applied stay in place (VLANVNI/v1)") {
		t.Fatalf("configured: %+v", c)
	}
	// A rollback with nothing left in place says nothing about it.
	report = &deliveryReport{sources: map[string]sourceApply{"VLANVNI/v9": failedApply(appliedReasonRolledBack, "rolled back")}, rolledBack: true}
	report.failRound(nil, failedApply(appliedReasonRolledBack, "rolled back"))
	st = &api.SwitchConfigStatus{}
	report.summarize(2, st)
	if c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured); strings.Contains(c.Message, "stay in place") {
		t.Fatalf("configured: %+v", c)
	}
}

// vlanVNIBatchFixture returns the entries of a switch with n VLANVNI entries
// in compile order: a tunnel, a VRF, the VLANVNI entries, EVPN and a peer.
func vlanVNIBatchFixture(n int) (*api.Switch, *api.SwitchConfig, []*stagedEntry) {
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "leaf-uid"}, Spec: api.SwitchSpec{Management: api.Management{Host: "192.0.2.10", Port: "50051"}}}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "sc-uid", Generation: 2}}
	staged := []*stagedEntry{{id: "VXLANTunnel/vtep", kind: "VXLANTunnel", sw: sw}, {id: "VRF/r", kind: "VRF", sw: sw}}
	for i := range n {
		staged = append(staged, &stagedEntry{id: fmt.Sprintf("VLANVNI/v%d", i), kind: "VLANVNI", sw: sw})
	}
	return sw, sc, append(staged, &stagedEntry{id: "EVPN/e", kind: "EVPN", sw: sw}, &stagedEntry{id: "EVPNPeer/p", kind: "EVPNPeer", sw: sw})
}

func countKinds(entries []*stagedEntry) map[string]int {
	out := map[string]int{}
	for _, e := range entries {
		out[e.kind]++
	}
	return out
}

// An agent whose last answer said that it handles VLANVNI entries together
// gets a few hundred of them in one delivery (#221); what does not fit is cut
// in compile order, with everything after it.
func TestSwitchConfigDeliveryLimitWithVLANVNIBatches(t *testing.T) {
	batches := &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true, VLANVNIBatchSupported: true}
	limit := func(d *SwitchConfigDelivery, sc *api.SwitchConfig, staged []*stagedEntry) ([]*stagedEntry, *deliveryReport) {
		report := &deliveryReport{sources: map[string]sourceApply{}}
		return d.limitEVPNEntries(sc, staged, report), report
	}
	t.Run("a few hundred in one delivery", func(t *testing.T) {
		sw, sc, staged := vlanVNIBatchFixture(switchConfigMaxVLANVNIEntries)
		d := &SwitchConfigDelivery{}
		d.rememberVLANVNIBatch(sw, batches)
		if sent, report := limit(d, sc, staged); len(sent) != len(staged) || report.deferred {
			t.Fatalf("sent %v of %d, deferred=%v", countKinds(sent), len(staged), report.deferred)
		}
	})
	t.Run("the rest waits, in compile order", func(t *testing.T) {
		sw, sc, staged := vlanVNIBatchFixture(switchConfigMaxVLANVNIEntries + 1)
		d := &SwitchConfigDelivery{}
		d.rememberVLANVNIBatch(sw, batches)
		sent, report := limit(d, sc, staged)
		if len(sent) != len(staged)-3 || !report.deferred || sent[len(sent)-1].id != fmt.Sprintf("VLANVNI/v%d", switchConfigMaxVLANVNIEntries-1) {
			t.Fatalf("sent %v, deferred=%v", countKinds(sent), report.deferred)
		}
		for _, id := range []string{fmt.Sprintf("VLANVNI/v%d", switchConfigMaxVLANVNIEntries), "EVPN/e", "EVPNPeer/p"} {
			if s := report.sources[id]; s.status != metav1.ConditionUnknown || !strings.Contains(s.message, "at most 256 VLANVNI entries") {
				t.Fatalf("%s: %+v", id, s)
			}
		}
	})
	t.Run("the other kinds keep their limit", func(t *testing.T) {
		sw, sc, staged := vlanVNIBatchFixture(100)
		for i := range 10 {
			staged = append(staged, &stagedEntry{id: fmt.Sprintf("EVPNPeer/p%d", i), kind: "EVPNPeer", sw: sw})
		}
		d := &SwitchConfigDelivery{}
		d.rememberVLANVNIBatch(sw, batches)
		sent, report := limit(d, sc, staged)
		if got := countKinds(sent); got["VLANVNI"] != 100 || got["VXLANTunnel"]+got["EVPN"]+got["EVPNPeer"] != 4 || !report.deferred {
			t.Fatalf("sent %v, deferred=%v", got, report.deferred)
		}
	})
	t.Run("the generation in flight is kept without the report", func(t *testing.T) {
		_, sc, staged := vlanVNIBatchFixture(100)
		d := &SwitchConfigDelivery{}
		answered := make([]agent.SwitchConfigEntryResult, 100)
		for i := range answered {
			answered[i].Attempted = true
		}
		d.rememberInFlight(sc, staged[2:102], &agent.SwitchConfigDelivery{}, answered, batches, &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm"})
		sent, report := limit(d, sc, staged)
		if got := countKinds(sent); got["VLANVNI"] != 100 || len(sent) != 100 || !report.deferred {
			t.Fatalf("sent %v, deferred=%v", got, report.deferred)
		}
	})

	// Everything else gets today's limit.
	for name, prepare := range map[string]func(*SwitchConfigDelivery, *api.Switch){
		"first delivery": func(*SwitchConfigDelivery, *api.Switch) {},
		"older agent": func(d *SwitchConfigDelivery, sw *api.Switch) {
			d.rememberVLANVNIBatch(sw, batches)
			d.rememberVLANVNIBatch(sw, &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true})
		},
		"no answer": func(d *SwitchConfigDelivery, sw *api.Switch) {
			d.rememberVLANVNIBatch(sw, batches)
			d.rememberVLANVNIBatch(sw, nil)
		},
		"another endpoint": func(d *SwitchConfigDelivery, sw *api.Switch) {
			other := sw.DeepCopy()
			other.Spec.Management.Host = "192.0.2.11"
			d.rememberVLANVNIBatch(other, batches)
		},
		"an old answer": func(d *SwitchConfigDelivery, sw *api.Switch) {
			d.rememberVLANVNIBatch(sw, batches)
			r := d.vlanVNIBatch[sw.Name]
			r.until = time.Now().Add(-time.Second)
			d.vlanVNIBatch[sw.Name] = r
		},
		"forgotten switch": func(d *SwitchConfigDelivery, sw *api.Switch) {
			d.rememberVLANVNIBatch(sw, batches)
			d.forget(sw.Name)
		},
	} {
		t.Run(name, func(t *testing.T) {
			sw, sc, staged := vlanVNIBatchFixture(100)
			d := &SwitchConfigDelivery{}
			prepare(d, sw)
			sent, report := limit(d, sc, staged)
			if got := countKinds(sent); got["VXLANTunnel"]+got["VLANVNI"] != switchConfigMaxEVPNEntries || got["EVPN"] != 0 || !report.deferred {
				t.Fatalf("sent %v, deferred=%v", got, report.deferred)
			}
		})
	}
}

// The delivery learns from the last answer of the switch whether its agent
// handles VLANVNI entries together, and forgets it when a later send is
// answered without the report (an older agent) or not at all (a restart).
func TestSwitchConfigDeliveryLearnsVLANVNIBatchFromTheLastAnswer(t *testing.T) {
	t.Parallel()
	for name, later := range map[string]func(*reportTestAgent){
		"older agent":         func(a *reportTestAgent) { a.report = &agent.SwitchConfigReport{Transactional: true} },
		"agent not answering": func(a *reportTestAgent) { a.err = grpcstatus.Error(codes.Unavailable, "connection refused") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, a, c, sources, result, _ := deliveryRefusalFixture(t)
			sw := &api.Switch{}
			if err := c.Get(t.Context(), client.ObjectKey{Name: sources[0].Obj.(*api.SwitchVRF).Spec.SwitchRef.Name}, sw); err != nil {
				t.Fatal(err)
			}
			if d.batchesVLANVNIs(sw) {
				t.Fatal("known before the first answer")
			}
			// The entry fails, so that later rounds send it again.
			a.err, a.failSource = nil, sourceID("VRF", sources[0].Obj.GetName())
			a.report = &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true, VLANVNIBatchSupported: true}
			if _, err := deliverRound(t, d, a, c, sources, result); err != nil {
				t.Fatal(err)
			}
			if !d.batchesVLANVNIs(sw) {
				t.Fatal("the answer's report is not remembered")
			}
			later(a)
			if _, err := deliverRound(t, d, a, c, sources, result); err != nil {
				t.Fatal(err)
			}
			if d.batchesVLANVNIs(sw) {
				t.Fatal("the report of an earlier answer is still trusted")
			}
		})
	}
}
