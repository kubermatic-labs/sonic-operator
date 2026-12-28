// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The switchlet derives from a compiled SwitchConfig the ACL, QoS and buffer
// requests push delivery sends for the same device objects, in the same
// order of kinds. Only the owner and the order inside lists differ: the
// compiler sorts them, and the agent reads each of them as a set.
func TestSwitchletSendsTheTrafficPushDeliverySends(t *testing.T) {
	f, _ := trafficParityFixture()
	compiled := compileSwitchConfig(1, f.sources, fixtureResolver)
	for id, o := range compiled.Outcomes {
		if !o.Compiled {
			t.Fatalf("%s is not compiled: %s", id, o.Message)
		}
	}
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, order := map[string]pushRequest{}, []string{}
	for _, push := range recordedPushRequests(t, "traffic") {
		want[push.Source] = push
		kind, _, _ := strings.Cut(push.Source, "/")
		order = append(order, kind)
	}
	kinds := []string{}
	for _, e := range d.Entries {
		kinds = append(kinds, e.Network.Kind)
		push, ok := want[e.Source]
		if !ok {
			t.Errorf("%s: push delivery sends no such request", e.Source)
			continue
		}
		delete(want, e.Source)
		if got, want := requestAsSets(t, e.Network.Spec), requestAsSets(t, push.Spec); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", e.Source, got, want)
		}
	}
	for source := range want {
		t.Errorf("%s is not sent", source)
	}
	if !slices.Equal(kinds, order) {
		t.Errorf("order of kinds:\n got %v\nwant %v", kinds, order)
	}
}

// trafficParityFixture returns the traffic policy objects of a switch, in
// push delivery's order of kinds.
func trafficParityFixture() (*compileFixture, []parityObject) {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	u32, u64, i32 := ptrTo[uint32], ptrTo[uint64], ptrTo[int32]
	n := 0
	var objects []parityObject
	add := func(kind, target string, obj client.Object) {
		n++
		obj.SetName(fmt.Sprintf("object-%d", n))
		f.add(kind, obj)
		objects = append(objects, parityObject{Kind: kind, Source: kind + "/" + target, Obj: obj})
	}
	add("ACLPolicy", "EDGE", &api.SwitchACLPolicy{Spec: api.SwitchACLPolicySpec{NetworkResourceSpec: manage, Name: "EDGE", Family: "IPv4", DefaultAction: "Drop", Rules: []api.ACLRule{
		{Name: "ssh", Priority: 100, Action: "Permit", Source: "192.0.2.0/24", Destination: "10.0.0.0/8", Protocol: u32(6), SourcePort: u32(0), DestinationPort: u32(22)},
		{Name: "icmp", Priority: 90, Action: "Permit", Protocol: u32(1)},
	}}})
	add("ACLPolicy", "UNBOUND6", &api.SwitchACLPolicy{Spec: api.SwitchACLPolicySpec{NetworkResourceSpec: manage, Name: "UNBOUND6", Family: "IPv6", DefaultAction: "Permit", Rules: []api.ACLRule{}}})
	add("ACLBinding", "EDGE", &api.SwitchACLBinding{Spec: api.SwitchACLBindingSpec{NetworkResourceSpec: manage, Policy: "EDGE", Interfaces: []string{"PortChannel1", "Ethernet8", "Ethernet12"}}})
	for _, m := range []struct {
		typ, name string
		to        uint32
	}{{"DSCPToTC", "dscp", 5}, {"Dot1pToTC", "dot1p", 1}, {"TCToQueue", "queue", 3}, {"TCToPriorityGroup", "pg", 7}} {
		add("QoSMap", m.typ+"/"+m.name, &api.SwitchQoSMap{Spec: api.SwitchQoSMapSpec{NetworkResourceSpec: manage, Name: api.QoSPolicyName(m.name), Type: m.typ, Entries: []api.QoSMapEntry{{From: 7, To: m.to}, {From: 0, To: 0}}}})
	}
	add("Scheduler", "strict", &api.SwitchScheduler{Spec: api.SwitchSchedulerSpec{NetworkResourceSpec: manage, Name: "strict", Algorithm: "STRICT"}})
	add("Scheduler", "shaped", &api.SwitchScheduler{Spec: api.SwitchSchedulerSpec{NetworkResourceSpec: manage, Name: "shaped", Algorithm: "DWRR", Weight: u32(20), MeterType: "Packets",
		CommittedRate: u64(1000), PeakRate: u64(math.MaxInt64), CommittedBurst: u64(10), PeakBurst: u64(20)}})
	add("QoSBinding", "Ethernet0", &api.SwitchQoSBinding{Spec: api.SwitchQoSBindingSpec{NetworkResourceSpec: manage, InterfaceName: "Ethernet0", DSCPToTC: "dscp", Dot1pToTC: "dot1p", TCToQueue: "queue", TCToPriorityGroup: "pg",
		Queues: []api.QoSQueueBinding{{Index: 5, Scheduler: "strict"}, {Index: 0, Scheduler: "shaped"}}}})
	add("QoSBinding", "Ethernet4", &api.SwitchQoSBinding{Spec: api.SwitchQoSBindingSpec{NetworkResourceSpec: manage, InterfaceName: "Ethernet4", TCToPriorityGroup: "pg"}})
	add("BufferPool", "in", &api.SwitchBufferPool{Spec: api.SwitchBufferPoolSpec{NetworkResourceSpec: manage, Name: "in", Type: "ingress", Mode: "dynamic", Size: u64(math.MaxInt64), Xoff: u64(0)}})
	add("BufferPool", "out", &api.SwitchBufferPool{Spec: api.SwitchBufferPoolSpec{NetworkResourceSpec: manage, Name: "out", Type: "egress", Mode: "static", Size: u64(1)}})
	add("BufferProfile", "lossless", &api.SwitchBufferProfile{Spec: api.SwitchBufferProfileSpec{NetworkResourceSpec: manage, Name: "lossless", Pool: "in", Size: u64(0), DynamicThreshold: i32(-3), Xon: u64(1), Xoff: u64(2), XonOffset: u64(3)}})
	add("BufferProfile", "egress", &api.SwitchBufferProfile{Spec: api.SwitchBufferProfileSpec{NetworkResourceSpec: manage, Name: "egress", Pool: "out", Size: u64(1518), StaticThreshold: u64(0)}})
	add("BufferPG", "Ethernet0/3-4", &api.SwitchBufferPG{Spec: api.SwitchBufferPGSpec{NetworkResourceSpec: manage, InterfaceName: "Ethernet0", Range: "3-4", Profile: "lossless"}})
	add("BufferPG", "Ethernet4/0", &api.SwitchBufferPG{Spec: api.SwitchBufferPGSpec{NetworkResourceSpec: manage, InterfaceName: "Ethernet4", Range: "0", Profile: "lossless"}})
	add("BufferQueue", "Ethernet0/0-2", &api.SwitchBufferQueue{Spec: api.SwitchBufferQueueSpec{NetworkResourceSpec: manage, InterfaceName: "Ethernet0", Range: "0-2", Profile: "egress"}})
	add("BufferQueue", "Ethernet0/10", &api.SwitchBufferQueue{Spec: api.SwitchBufferQueueSpec{NetworkResourceSpec: manage, InterfaceName: "Ethernet0", Range: "10", Profile: "egress"}})
	return f, objects
}

// requestAsSets decodes a request and sorts its lists. Numbers keep every
// digit.
func requestAsSets(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	for name, value := range fields {
		out[name] = string(value)
		var list []json.RawMessage
		if value[0] == '[' && json.Unmarshal(value, &list) == nil {
			slices.SortFunc(list, func(a, b json.RawMessage) int { return cmp.Compare(string(a), string(b)) })
			sorted, err := json.Marshal(list)
			if err != nil {
				t.Fatal(err)
			}
			out[name] = string(sorted)
		}
	}
	return out
}
