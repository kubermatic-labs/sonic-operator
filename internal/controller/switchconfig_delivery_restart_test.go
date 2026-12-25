// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// restartConn is a connection to an agent with the transaction engine: as
// switchConfigTxnConn, with confirm-only requests and the capabilities.
type restartConn struct {
	*switchConfigTxnConn
	batches bool
}

func (c *restartConn) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	report := &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true, VLANVNIBatchSupported: c.batches}
	if !d.ConfirmOnly {
		out, err := c.ApplySwitchConfig(ctx, d)
		return out, report, err
	}
	t := c.txn
	notInFlight := &agentclient.SwitchConfigStatusError{Code: agenterrors.NOT_IN_FLIGHT, Message: "confirm-only"}
	refused := agent.SwitchConfigEntryResult{Status: &agent.Status{Code: agenterrors.NOT_IN_FLIGHT, Message: "not attempted"}}
	if t.inflight == nil || !t.contains(d) {
		c.deliveries = append(c.deliveries, *d)
		out := make([]agent.SwitchConfigEntryResult, len(d.Entries))
		for i, e := range d.Entries {
			out[i] = refused
			out[i].Source = e.Source
		}
		return out, report, notInFlight
	}
	prior := *t.inflight
	if len(prior.Entries) == len(d.Entries) {
		out, err := c.ApplySwitchConfig(ctx, d)
		return out, report, err
	}
	// It contains more: the agent confirms the transaction in flight and
	// applies nothing else.
	confirmed := map[string]bool{}
	for _, e := range prior.Entries {
		confirmed[e.Source] = true
	}
	c.deliveries = append(c.deliveries, *d)
	for _, e := range prior.Entries {
		t.saved[e.Network.OwnerID] = true
	}
	t.inflight = nil
	out := t.results(d)
	for i := range out {
		if !confirmed[out[i].Source] {
			source := out[i].Source
			out[i] = refused
			out[i].Source = source
		}
	}
	return out, report, notInFlight
}

// A manager that restarts, or another one that takes over as leader, while a
// batch of VLANVNI entries awaits its confirmation has lost the batch and the
// agent's capability. It confirms the batch all the same in its first round:
// otherwise the switch rolls it back at the deadline and latches the
// generation (#221).
func TestSwitchConfigDeliveryConfirmsABatchAfterAManagerRestart(t *testing.T) {
	t.Parallel()
	const entries = 20
	for name, tc := range map[string]struct {
		// late objects, the first in compile order, are not in the round
		// that applied the batch.
		late, maxVNI int
		// older: the agent that awaits the confirmation does not report the
		// capability (it was replaced meanwhile).
		older bool
	}{
		"same entries":                          {},
		"another entry became stageable":        {late: 1},
		"more entries than a delivery may take": {late: 3, maxVNI: entries - 3},
		"the agent does not report batches":     {older: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, sw, base, network, _ := networkFixture(t, "VLANVNI", `{"tunnel":"vtep1","vlanID":1,"vni":1,"routeDistinguisher":"65001:1","importRouteTargets":["65001:1"],"exportRouteTargets":["65001:1"]}`)
			sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", UID: "sc-uid", Generation: 1}}
			objects := []client.Object{sw, sc}
			var sources []compileSource
			result := compileResult{Outcomes: map[string]compileOutcome{}}
			for i := range entries {
				id := 100 + i
				rt := api.RouteIdentifier(fmt.Sprintf("65001:%d", id))
				obj := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("v%d", id), UID: types.UID(fmt.Sprintf("uid-%d", id)), Generation: 1}, Spec: api.SwitchVLANVNISpec{
					NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "leaf"}, ManagementPolicy: api.NetworkManagementPolicyManage},
					Tunnel:              "vtep1", VLANID: uint32(id), VNI: uint32(10000 + id), RouteDistinguisher: rt, ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
				objects = append(objects, obj)
				sources = append(sources, compileSource{Kind: "VLANVNI", Obj: obj})
				result.Outcomes[sourceID("VLANVNI", obj.Name)] = compileOutcome{Compiled: true}
			}
			c := fake.NewClientBuilder().WithScheme(network.Scheme()).WithStatusSubresource(&api.SwitchVLANVNI{}, sc).WithObjects(objects...).Build()
			a := &switchConfigTestAgent{networkTestAgent: base, txn: &txnAgent{applied: map[string]bool{}, saved: map[string]bool{}}}
			batches, reachable := true, 1
			manager := func() *SwitchConfigDelivery {
				return &SwitchConfigDelivery{ConfirmInterval: time.Millisecond, MaxVLANVNIEntries: tc.maxVNI, Network: NetworkReconciler{Client: c, APIReader: c, AllowNetworkConfig: true, AllowRedundancy: true, RecoveryOnSwitch: true,
					NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
						if a.txn.inflight != nil && reachable == 0 {
							return nil, errors.New("the manager stopped")
						}
						a.txn.connections++
						return &restartConn{switchConfigTxnConn: &switchConfigTxnConn{switchConfigTestAgent: a, id: a.txn.connections}, batches: batches}, nil
					}}}
			}
			round := func(d *SwitchConfigDelivery, sources []compileSource) *deliveryReport {
				t.Helper()
				for _, s := range sources {
					if err := c.Get(t.Context(), client.ObjectKeyFromObject(s.Obj), s.Obj); err != nil {
						t.Fatal(err)
					}
				}
				report, err := d.deliver(t.Context(), getLeafConfig(t, c), sources, result)
				if err != nil {
					t.Fatal(err)
				}
				return report
			}

			// The first manager applies a batch and stops before it confirms.
			reachable = 0
			first := manager()
			for range 5 {
				first.rememberVLANVNIBatch(sw, &agent.SwitchConfigReport{VLANVNIBatchSupported: true})
				if round(first, sources[tc.late:]); a.txn.inflight != nil {
					break
				}
			}
			if a.txn.inflight == nil || len(a.txn.inflight.Entries) != entries-tc.late {
				t.Fatalf("no batch in flight: %+v", a.txn.inflight)
			}
			batch := a.txn.inflight.Entries
			reachable, batches = 1, !tc.older
			a.deliveries = nil

			// The next one knows nothing of it. The switch rolls back soon, so
			// the rounds up to its first send have to confirm the batch.
			second := manager()
			for range 5 {
				if round(second, sources); len(a.deliveries) > 0 {
					break
				}
			}
			if tc.older {
				if len(a.deliveries) != 1 || len(a.deliveries[0].Entries) != switchConfigMaxEVPNEntries {
					t.Fatalf("an agent without the capability was sent %d deliveries, the last with %d entries", len(a.deliveries), len(a.deliveries[len(a.deliveries)-1].Entries))
				}
				return
			}
			for _, e := range batch {
				if !a.txn.saved[e.Network.OwnerID] {
					t.Fatalf("%s is not confirmed after %d deliveries; the switch rolls the batch back and latches the generation", e.Source, len(a.deliveries))
				}
			}
			for i, d := range a.deliveries {
				if len(d.Entries) > switchConfigMaxEVPNEntries && !d.ConfirmOnly {
					t.Fatalf("delivery %d carries %d entries and could start a transaction", i, len(d.Entries))
				}
			}
			for _, s := range sources[:tc.late] {
				if a.txn.applied[string(s.Obj.GetUID())] {
					t.Fatalf("%s was applied by a confirmation", s.Obj.GetName())
				}
			}
			// The rest follows as usual.
			for range 5 {
				if report := round(second, sources); report.settled() {
					break
				}
			}
			for _, s := range sources {
				if !a.txn.saved[string(s.Obj.GetUID())] {
					t.Fatalf("%s is not applied", s.Obj.GetName())
				}
			}
		})
	}
}
