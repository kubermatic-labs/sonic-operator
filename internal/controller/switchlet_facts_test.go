// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// factsFixture is a switchlet switch leaf with its Lease and SwitchConfig, and
// both reconcilers, which fail the test when they dial.
type factsFixture struct {
	t     *testing.T
	c     client.Client
	now   time.Time
	sw    SwitchReconciler
	iface SwitchInterfaceReconciler
	// writes counts status writes, deletes the deletes of any object.
	writes, deletes int
}

func reportedPorts(names ...string) []api.SwitchConfigInterfaceStatus {
	var out []api.SwitchConfigInterfaceStatus
	for _, n := range names {
		out = append(out, api.SwitchConfigInterfaceStatus{Name: n, AdminState: api.AdminStateUp, OperationalState: api.OperationStateUp, PhysicalPort: true})
	}
	return out
}

func newFactsFixture(t *testing.T, objs ...client.Object) *factsFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	f := &factsFixture{t: t, now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "leaf-uid", Finalizers: []string{api.SwitchFinalizer}}}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"},
		Spec: coordinationv1.LeaseSpec{RenewTime: ptr.To(metav1.NewMicroTime(f.now)), LeaseDurationSeconds: ptr.To(int32(40))}}
	sc := (&SwitchConfigReconciler{}).desiredSwitchConfig(s, api.SwitchConfigSpec{SchemaVersion: 1})
	sc.UID = "sc-uid"
	f.c = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s, sc, &api.SwitchInterface{}).WithObjects(append(objs, s, lease, sc)...).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				f.writes++
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				f.deletes++
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	f.sw = SwitchReconciler{Client: f.c, Scheme: scheme, APIReader: f.c, Now: func() time.Time { return f.now }}
	f.iface = SwitchInterfaceReconciler{Client: f.c, Scheme: scheme}
	return f
}

func (f *factsFixture) report(change func(*api.SwitchConfigStatus)) {
	f.t.Helper()
	sc := &api.SwitchConfig{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc); err != nil {
		f.t.Fatal(err)
	}
	change(&sc.Status)
	if err := f.c.Status().Update(f.t.Context(), sc); err != nil {
		f.t.Fatal(err)
	}
}

// renew lets the switchlet renew its Lease 10 seconds later.
func (f *factsFixture) renew() {
	f.t.Helper()
	f.now = f.now.Add(10 * time.Second)
	lease := &coordinationv1.Lease{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, lease); err != nil {
		f.t.Fatal(err)
	}
	lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(f.now))
	if err := f.c.Update(f.t.Context(), lease); err != nil {
		f.t.Fatal(err)
	}
}

func (f *factsFixture) reconcileSwitch() (*api.Switch, ctrl.Result) {
	f.t.Helper()
	res, err := f.sw.Reconcile(f.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "leaf"}})
	if err != nil {
		f.t.Fatal(err)
	}
	s := &api.Switch{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Name: "leaf"}, s); err != nil {
		f.t.Fatal(err)
	}
	return s, res
}

// connect takes the manager to a connected switchlet.
func (f *factsFixture) connect() *api.Switch {
	f.t.Helper()
	f.reconcileSwitch()
	f.renew()
	s, _ := f.reconcileSwitch()
	if s.Status.State != api.SwitchStateReady {
		f.t.Fatalf("not connected: %+v", s.Status)
	}
	return s
}

func (f *factsFixture) reconcileInterface(name string) *api.SwitchInterface {
	f.t.Helper()
	for range 2 { // the first pass may only add the finalizer
		if _, err := f.iface.Reconcile(f.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
			f.t.Fatal(err)
		}
	}
	i := &api.SwitchInterface{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Name: name}, i); err != nil {
		f.t.Fatal(err)
	}
	return i
}

func (f *factsFixture) interfaces() map[string]api.SwitchInterface {
	f.t.Helper()
	list := &api.SwitchInterfaceList{}
	if err := f.c.List(f.t.Context(), list); err != nil {
		f.t.Fatal(err)
	}
	out := map[string]api.SwitchInterface{}
	for _, i := range list.Items {
		out[i.Name] = i
	}
	return out
}

func wantCondition(t *testing.T, conditions []metav1.Condition, typ string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	if c := meta.FindStatusCondition(conditions, typ); c == nil || c.Status != status || c.Reason != reason {
		t.Fatalf("%s: %+v, want %s %s", typ, c, status, reason)
	}
}

func TestSwitchletFactsReachTheSwitchAndItsInterfaces(t *testing.T) {
	f := newFactsFixture(t)
	wantCondition(t, f.connect().Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionUnknown, factsReasonNotReported)

	// No generation was applied.
	f.report(func(st *api.SwitchConfigStatus) {
		st.Device = &api.SwitchConfigDeviceStatus{MACAddress: "52:54:00:00:00:01", SKU: "sku", FirmwareVersion: "202411"}
		st.Interfaces = []api.SwitchConfigInterfaceStatus{
			{Name: "Ethernet0", AdminState: api.AdminStateUp, OperationalState: api.OperationStateUp, AliasName: "Eth1", MACAddress: "52:54:00:00:00:02", PhysicalPort: true,
				Neighbor: &api.Neighbor{MacAddress: "52:54:00:00:01:01", SystemName: "spine", InterfaceHandle: "eth4-0"}},
			{Name: "Ethernet1", AdminState: api.AdminStateDown, OperationalState: api.OperationStateDown},
		}
	})
	s, _ := f.reconcileSwitch()
	if s.Status.MACAddress != "52:54:00:00:00:01" || s.Status.SKU != "sku" || s.Status.FirmwareVersion != "202411" || len(s.Status.Ports) != 1 || s.Status.Ports[0].Name != "Ethernet0" {
		t.Fatalf("status: %+v", s.Status)
	}
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionTrue, factsReasonReported)

	i := f.reconcileInterface("leaf-eth0-0")
	if i.Spec.NativeName != "Ethernet0" || i.Spec.Handle != "eth0-0" || i.Spec.AdminState != api.AdminStateUp || !metav1.IsControlledBy(i, s) {
		t.Fatalf("created %+v", i)
	}
	if st := i.Status; st.State != api.SwitchInterfaceStateReady || st.AdminState != api.AdminStateUp || st.OperationalState != api.OperationStateUp || st.AliasName != "Eth1" ||
		st.MacAddress != "52:54:00:00:00:02" || st.Neighbor != (api.Neighbor{MacAddress: "52:54:00:00:01:01", SystemName: "spine", InterfaceHandle: "eth4-0"}) {
		t.Fatalf("status %+v", st)
	}
	wantCondition(t, i.Status.Conditions, api.SwitchInterfaceConditionObserved, metav1.ConditionTrue, factsReasonReported)
	if down := f.reconcileInterface("leaf-eth0-1"); down.Status.OperationalState != api.OperationStateDown || down.Spec.AdminState != api.AdminStateDown {
		t.Fatalf("%+v", down)
	}

	// Nothing changed: no writes, so no events and no loop.
	f.writes = 0
	f.reconcileSwitch()
	f.reconcileInterface("leaf-eth0-0")
	if f.writes != 0 {
		t.Fatalf("%d status writes without a change", f.writes)
	}

	// The neighbor goes and the admin state changes; the spec stays.
	f.report(func(st *api.SwitchConfigStatus) {
		st.Interfaces[0].Neighbor, st.Interfaces[0].AdminState = nil, api.AdminStateDown
	})
	f.reconcileSwitch()
	i = f.reconcileInterface("leaf-eth0-0")
	if i.Status.Neighbor != (api.Neighbor{}) || i.Status.AdminState != api.AdminStateDown || i.Spec.AdminState != api.AdminStateUp {
		t.Fatalf("%+v", i)
	}

	// The switchlet stops: the last values stay, marked as such.
	f.now = f.now.Add(2 * time.Minute)
	s, _ = f.reconcileSwitch()
	if s.Status.State != api.SwitchStateFailed || s.Status.SKU != "sku" || len(s.Status.Ports) != 1 {
		t.Fatalf("stale: %+v", s.Status)
	}
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionUnknown, factsReasonNotConnected)
	i = f.reconcileInterface("leaf-eth0-0")
	if i.Status.State != api.SwitchInterfaceStateFailed || i.Status.OperationalState != api.OperationStateUp {
		t.Fatalf("stale: %+v", i.Status)
	}
	wantCondition(t, i.Status.Conditions, api.SwitchInterfaceConditionObserved, metav1.ConditionUnknown, factsReasonNotConnected)

	// It returns.
	f.renew()
	f.reconcileSwitch()
	wantCondition(t, f.reconcileInterface("leaf-eth0-0").Status.Conditions, api.SwitchInterfaceConditionObserved, metav1.ConditionTrue, factsReasonReported)

	// A restarted manager has seen no renewal yet. It does not rewrite every
	// interface for the seconds that takes.
	f.sw.leases = switchletLeases{} //nolint:govet // a fresh record, not a copy
	s, _ = f.reconcileSwitch()
	wantCondition(t, s.Status.Conditions, api.SwitchConditionSwitchletConnected, metav1.ConditionUnknown, switchletReasonObserving)
	f.writes = 0
	i = f.reconcileInterface("leaf-eth0-0")
	if f.writes != 0 || i.Status.State != api.SwitchInterfaceStateReady {
		t.Fatalf("%d writes, %+v", f.writes, i.Status)
	}
}

// A port that a report does not list, and an empty report, delete nothing.
func TestSwitchletReportDeletesNothing(t *testing.T) {
	declared := &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: "leaf-eth0-0", UID: "mine", Labels: map[string]string{"by": "user"}},
		Spec: api.SwitchInterfaceSpec{Handle: "eth0-0", NativeName: "Ethernet0", SwitchRef: &corev1.LocalObjectReference{Name: "leaf"}, AdminState: api.AdminStateDown}}
	f := newFactsFixture(t, declared)
	f.connect()
	f.report(func(st *api.SwitchConfigStatus) {
		st.Device, st.Interfaces = &api.SwitchConfigDeviceStatus{SKU: "sku"}, reportedPorts("Ethernet0", "Ethernet4")
	})
	s, _ := f.reconcileSwitch()
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionTrue, factsReasonReported)
	got := f.interfaces()
	if mine := got["leaf-eth0-0"]; len(got) != 2 || mine.UID != "mine" || mine.Spec.AdminState != api.AdminStateDown || len(mine.OwnerReferences) != 0 {
		t.Fatalf("%+v", got)
	}
	if i := f.reconcileInterface("leaf-eth0-0"); i.Status.State != api.SwitchInterfaceStateReady || i.Status.OperationalState != api.OperationStateUp {
		t.Fatalf("declared: %+v", i.Status)
	}
	for _, ports := range [][]api.SwitchConfigInterfaceStatus{reportedPorts("Ethernet4"), nil} {
		f.report(func(st *api.SwitchConfigStatus) { st.Interfaces = ports })
		if s, _ = f.reconcileSwitch(); len(s.Status.Ports) == 0 {
			t.Fatal("the ports were cleared")
		}
		i := f.reconcileInterface("leaf-eth0-0")
		if i.Status.State != api.SwitchInterfaceStateFailed || i.Status.OperationalState != api.OperationStateUnknown {
			t.Fatalf("missing: %+v", i.Status)
		}
		wantCondition(t, i.Status.Conditions, api.SwitchInterfaceConditionObserved, metav1.ConditionFalse, factsReasonPortMissing)
	}
	if len(f.interfaces()) != 2 || f.deletes != 0 {
		t.Fatalf("%d deletes, %d interfaces", f.deletes, len(f.interfaces()))
	}
}

// The report is input: it reaches only objects of its own switch.
func TestSwitchletReportIsConfinedToItsSwitch(t *testing.T) {
	other := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"}}
	// An object of the other switch under a name of leaf's.
	foreign := &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: "leaf-eth1-0", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(other, api.GroupVersion.WithKind("Switch"))}},
		Spec: api.SwitchInterfaceSpec{Handle: "eth1-0", NativeName: "Ethernet4", SwitchRef: &corev1.LocalObjectReference{Name: "other"}}}
	f := newFactsFixture(t, other, foreign)
	f.connect()
	bad := reportedPorts("Ethernet4", "../../other-eth0-0", "Ethernet0 other", "PortChannel1", "Ethernet8")
	bad[4].OperationalState = "Exploded"
	bad[4].Neighbor = &api.Neighbor{SystemName: "a\x00b"}
	f.report(func(st *api.SwitchConfigStatus) {
		st.Device, st.Interfaces = &api.SwitchConfigDeviceStatus{MACAddress: "not a mac"}, bad
	})
	s, res := f.reconcileSwitch()
	if s.Status.State != api.SwitchStateReady || s.Status.MACAddress != "" || res.RequeueAfter < 5*time.Second {
		t.Fatalf("%+v, %+v", s.Status, res)
	}
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionFalse, factsReasonIncomplete)
	got := f.interfaces()
	if o := got["leaf-eth1-0"]; len(got) != 2 || o.Spec.SwitchRef.Name != "other" || o.OwnerReferences[0].UID != "other-uid" {
		t.Fatalf("%+v", got)
	}
	if i := f.reconcileInterface("leaf-eth2-0"); i.Status.OperationalState != api.OperationStateUnknown || i.Status.Neighbor.SystemName != "ab" {
		t.Fatalf("%+v", i.Status)
	}
	if i := f.reconcileInterface("leaf-eth1-0"); i.Status.OperationalState != "" {
		t.Fatalf("leaf's report reached the other switch's interface: %+v", i.Status)
	}

	// A SwitchConfig of a Switch that had the same name before is not read.
	sc := &api.SwitchConfig{}
	_ = f.c.Get(t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc)
	sc.OwnerReferences[0].UID = "earlier"
	if err := f.c.Update(t.Context(), sc); err != nil {
		t.Fatal(err)
	}
	s, _ = f.reconcileSwitch()
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionUnknown, factsReasonConfigMissing)
}

// A large switch gets its objects in several passes, and a switch that keeps
// naming other ports cannot create objects without end.
func TestSwitchletReportCreatesABoundedNumberOfInterfaces(t *testing.T) {
	f := newFactsFixture(t)
	f.connect()
	ports := func(from, n int) []api.SwitchConfigInterfaceStatus {
		var names []string
		for i := range n {
			names = append(names, fmt.Sprintf("Ethernet%d", from+i))
		}
		return reportedPorts(names...)
	}
	f.report(func(st *api.SwitchConfigStatus) {
		st.Device, st.Interfaces = &api.SwitchConfigDeviceStatus{}, ports(0, 100)
	})
	s, res := f.reconcileSwitch()
	if n := len(f.interfaces()); n != switchletCreateBatch || res.RequeueAfter != time.Second {
		t.Fatalf("%d interfaces after one pass, %+v", n, res)
	}
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionFalse, factsReasonIncomplete)
	s, _ = f.reconcileSwitch()
	if n := len(f.interfaces()); n != 100 {
		t.Fatalf("%d interfaces after two passes", n)
	}
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionTrue, factsReasonReported)

	for n := 100; n < switchletMaxInterfaces; n++ {
		if err := f.c.Create(t.Context(), &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("x%d", n)}, Spec: api.SwitchInterfaceSpec{SwitchRef: &corev1.LocalObjectReference{Name: "leaf"}}}); err != nil {
			t.Fatal(err)
		}
	}
	f.report(func(st *api.SwitchConfigStatus) { st.Interfaces = ports(5000, 10) })
	s, _ = f.reconcileSwitch()
	if n := len(f.interfaces()); n != switchletMaxInterfaces {
		t.Fatalf("%d interfaces", n)
	}
	wantCondition(t, s.Status.Conditions, api.SwitchConditionDeviceReported, metav1.ConditionFalse, factsReasonIncomplete)
}

// Facts alone wake neither the compiler nor the staged rollout.
func TestFactsDoNotWakeTheCompiler(t *testing.T) {
	before := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", Generation: 1, ResourceVersion: "1"}}
	facts := before.DeepCopy()
	facts.ResourceVersion, facts.Status.Interfaces = "2", reportedPorts("Ethernet0")
	applied := facts.DeepCopy()
	applied.Status.AppliedGeneration = 1
	if switchConfigNotOnlyFacts.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: facts}) {
		t.Fatal("facts pass")
	}
	if !switchConfigNotOnlyFacts.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: applied}) {
		t.Fatal("an applied generation does not pass")
	}
	if !switchletFactsChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: facts}) || switchletFactsChanged.Update(event.UpdateEvent{ObjectOld: facts, ObjectNew: applied}) {
		t.Fatal("the facts watch passes the wrong events")
	}
}

// A changed port of a report wakes the SwitchInterface of that port, and no
// other, also when the SwitchConfig has the name of a provisioning generation.
func TestReportedPortChangeWakesItsInterface(t *testing.T) {
	for _, name := range []string{"leaf", "leaf-g1"} {
		t.Run(name, func(t *testing.T) {
			iface := func(name, sw, port string) *api.SwitchInterface {
				return &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: name},
					Spec: api.SwitchInterfaceSpec{SwitchRef: &corev1.LocalObjectReference{Name: sw}, NativeName: port}}
			}
			f := newFactsFixture(t, iface("changed", "leaf", "Ethernet0"), iface("same", "leaf", "Ethernet4"), iface("other", "spine", "Ethernet0"))
			before := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name, UID: "1",
				Labels: map[string]string{api.SwitchLabel: "leaf"}}}
			before.Status.Interfaces = reportedPorts("Ethernet0", "Ethernet4")
			after := before.DeepCopy()
			after.Status.Interfaces[0].Neighbor = &api.Neighbor{SystemName: "spine"}

			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			r := &SwitchInterfaceReconciler{Client: f.c}
			r.enqueueReportedInterfaces().Update(t.Context(), event.UpdateEvent{ObjectOld: before, ObjectNew: after}, q)
			if q.Len() != 1 {
				t.Fatalf("%d SwitchInterfaces woken, want 1", q.Len())
			}
			if got, _ := q.Get(); got.Name != "changed" {
				t.Fatalf("woke %s", got.Name)
			}
		})
	}
}
