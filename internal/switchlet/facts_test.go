// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// fakeFacts is the read side of a switchlet.
type fakeFacts struct {
	mu        sync.Mutex
	device    swtypes.SwitchDevice
	ports     []swtypes.Interface
	physical  []string
	neighbors map[string]swtypes.InterfaceNeighbor
	failed    *swtypes.Status
	reads     int
	// block, when set, is what ListInterfaces waits for besides ctx.
	block   chan struct{}
	blocked chan struct{}
}

func newFakeFacts() *fakeFacts {
	return &fakeFacts{
		device: swtypes.SwitchDevice{LocalMacAddress: "52:54:00:00:00:01", Hwsku: "Force10-S6000", SonicOSVersion: "202411.1"},
		ports: []swtypes.Interface{ // in no order, as KEYS returns them
			{NativeName: "Ethernet8", AdminStatus: swtypes.StatusDown, OperationStatus: swtypes.StatusDown},
			{NativeName: "Ethernet1", AdminStatus: swtypes.StatusUp, OperationStatus: swtypes.StatusDown},
			{NativeName: "Ethernet0", AliasName: "fortyGigE0/0", MacAddress: "52:54:00:00:00:02", AdminStatus: swtypes.StatusUp, OperationStatus: swtypes.StatusUp},
		},
		physical:  []string{"Ethernet0", "Ethernet8"},
		neighbors: map[string]swtypes.InterfaceNeighbor{"Ethernet0": {MacAddress: "52:54:00:00:01:01", SystemName: "spine-1", Handle: "eth4-0"}},
	}
}

func (f *fakeFacts) set(change func(*fakeFacts)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeFacts) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *fakeFacts) GetDeviceInfo(context.Context) (*swtypes.SwitchDevice, *swtypes.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.device
	return &d, nil
}

func (f *fakeFacts) ListInterfaces(ctx context.Context) (*swtypes.InterfaceList, *swtypes.Status) {
	f.mu.Lock()
	f.reads++
	block, blocked, failed := f.block, f.blocked, f.failed
	items := append([]swtypes.Interface(nil), f.ports...)
	f.mu.Unlock()
	if block != nil {
		blocked <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, swtypes.NewErrorStatus(swerrors.BAD_REQUEST, ctx.Err().Error())
		case <-block:
		}
	}
	if failed != nil {
		return nil, failed
	}
	return &swtypes.InterfaceList{Items: items}, nil
}

func (f *fakeFacts) ListPorts(context.Context) (*swtypes.PortList, *swtypes.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &swtypes.PortList{}
	for _, p := range f.physical {
		out.Items = append(out.Items, swtypes.Port{Name: p})
	}
	return out, nil
}

func (f *fakeFacts) GetInterfaceNeighbor(_ context.Context, i *swtypes.Interface) (*swtypes.InterfaceNeighbor, *swtypes.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.neighbors[i.Name]
	if !ok {
		return nil, swtypes.NewErrorStatus(swerrors.NOT_FOUND, "no LLDP neighbor")
	}
	return &n, nil
}

// factsApplier is an Applier whose state and apply a test controls.
type factsApplier struct {
	recordingApplier
	entry   atomic.Bool
	calls   atomic.Int32
	onApply func(context.Context) (ApplyResult, error)
}

func (a *factsApplier) EngineStatus(context.Context) (txn.Status, error) {
	if a.entry.Load() {
		return txn.Status{Entry: &txn.Entry{ID: "t"}}, nil
	}
	return txn.Status{}, nil
}

func (a *factsApplier) ApplySwitchConfig(ctx context.Context, d *swtypes.SwitchConfigDelivery) (ApplyResult, error) {
	a.calls.Add(1)
	if a.onApply != nil {
		return a.onApply(ctx)
	}
	return a.recordingApplier.ApplySwitchConfig(ctx, d)
}

func (e *commandEnv) startFacts(a Applier, f FactsReader, interval, backoff time.Duration) *Switchlet {
	e.t.Helper()
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a, Facts: f, FactsInterval: interval,
		MinBackoff: backoff, MaxBackoff: backoff, RequestTimeout: 5 * time.Second, Logf: e.t.Logf})
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	e.t.Cleanup(func() { cancel(); <-done })
	return s
}

// resetSwitchConfig replaces the SwitchConfig of the environment.
func (e *commandEnv) resetSwitchConfig(spec api.SwitchConfigSpec) {
	e.t.Helper()
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}}
	if err := client.IgnoreNotFound(e.admin.Delete(e.t.Context(), sc)); err != nil {
		e.t.Fatal(err)
	}
	sc = &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: spec}
	if err := e.admin.Create(e.t.Context(), sc); err != nil {
		e.t.Fatal(err)
	}
}

func TestSwitchletReportsFacts(t *testing.T) {
	e := newCommandEnv(t)
	empty := api.SwitchConfigSpec{SchemaVersion: 1}

	// A new switch has an empty SwitchConfig, and here one it cannot even
	// apply: its facts arrive all the same.
	t.Run("without an applied generation", func(t *testing.T) {
		e := &commandEnv{t: t, admin: e.admin, ep: e.ep, creds: e.creds, user: e.user}
		f := newFakeFacts()
		// The interval is long: only the SwitchConfig's appearance can
		// start the first report.
		a := &factsApplier{onApply: func(context.Context) (ApplyResult, error) { return ApplyResult{}, fmt.Errorf("refused") }}
		if err := client.IgnoreNotFound(e.admin.Delete(t.Context(), &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}})); err != nil {
			t.Fatal(err)
		}
		e.startFacts(a, f, time.Hour, time.Hour)
		time.Sleep(1500 * time.Millisecond)
		e.resetSwitchConfig(empty)
		waitFor(t, "facts", func() bool { return len(getSwitchConfig(t, e.admin).Status.Interfaces) > 0 })
		st := getSwitchConfig(t, e.admin).Status
		if st.AppliedGeneration != 0 {
			t.Fatalf("applied: %+v", st)
		}
		if st.Device == nil || *st.Device != (api.SwitchConfigDeviceStatus{MACAddress: "52:54:00:00:00:01", SKU: "Force10-S6000", FirmwareVersion: "202411.1"}) {
			t.Fatalf("device: %+v", st.Device)
		}
		got, _ := json.Marshal(st.Interfaces)
		want := `[{"name":"Ethernet0","adminState":"Up","operationalState":"Up","aliasName":"fortyGigE0/0","macAddress":"52:54:00:00:00:02","physicalPort":true,"neighbor":{"macAddress":"52:54:00:00:01:01","systemName":"spine-1","interfaceHandle":"eth4-0"}},` +
			`{"name":"Ethernet1","adminState":"Up","operationalState":"Down"},{"name":"Ethernet8","adminState":"Down","operationalState":"Down","physicalPort":true}]`
		if string(got) != want {
			t.Fatalf("interfaces:\n got %s\nwant %s", got, want)
		}
	})

	t.Run("only when changed, and without starting a generation again", func(t *testing.T) {
		e := &commandEnv{t: t, admin: e.admin, ep: e.ep, creds: e.creds, user: e.user}
		f := newFakeFacts()
		e.resetSwitchConfig(empty)
		// A generation that cannot be applied waits for its backoff.
		a := &factsApplier{onApply: func(context.Context) (ApplyResult, error) { return ApplyResult{}, fmt.Errorf("refused") }}
		e.startFacts(a, f, 200*time.Millisecond, time.Hour)
		waitFor(t, "facts", func() bool { return len(getSwitchConfig(t, e.admin).Status.Interfaces) > 0 })
		// The write of the refusal is an ordinary status change and starts
		// one more pass each time its content changed.
		time.Sleep(time.Second)
		calls, reads, version := a.calls.Load(), f.count(), getSwitchConfig(t, e.admin).ResourceVersion
		waitFor(t, "more reads", func() bool { return f.count() > reads+4 })
		if got := getSwitchConfig(t, e.admin); got.ResourceVersion != version {
			t.Fatal("unchanged facts were written again")
		}
		f.set(func(f *fakeFacts) {
			f.device.Hwsku = ""
			f.neighbors = nil
			f.ports = f.ports[1:]
		})
		waitFor(t, "changed facts", func() bool {
			st := getSwitchConfig(t, e.admin).Status
			return st.Device.SKU == "" && len(st.Interfaces) == 2 && st.Interfaces[0].Neighbor == nil
		})
		reads = f.count()
		waitFor(t, "more reads", func() bool { return f.count() > reads+4 })
		if got := a.calls.Load(); got != calls {
			t.Fatalf("the reports started %d more attempts of the generation before its backoff", got-calls)
		}
	})

	t.Run("a flapping port costs one write per interval", func(t *testing.T) {
		e := &commandEnv{t: t, admin: e.admin, ep: e.ep, creds: e.creds, user: e.user}
		f := newFakeFacts()
		e.resetSwitchConfig(empty)
		s := e.startFacts(&factsApplier{}, f, time.Hour, time.Hour)
		// Generations that start while the report is written do not make
		// the switchlet forget that it wrote it.
		waitFor(t, "facts", func() bool {
			for range 100 {
				s.facts.hold()()
				time.Sleep(time.Millisecond)
			}
			return len(getSwitchConfig(t, e.admin).Status.Interfaces) > 0
		})
		waitFor(t, "applied", func() bool { return getSwitchConfig(t, e.admin).Status.AppliedGeneration > 0 })
		time.Sleep(300 * time.Millisecond)
		reported := getSwitchConfig(t, e.admin).Status.Interfaces
		for n := range 20 {
			f.set(func(f *fakeFacts) {
				f.ports[0].OperationStatus = swtypes.StatusUp
				if n%2 == 0 {
					f.ports[0].OperationStatus = swtypes.StatusDown
				}
			})
			s.facts.poke()
			time.Sleep(20 * time.Millisecond)
		}
		if got := getSwitchConfig(t, e.admin).Status.Interfaces; !reflect.DeepEqual(got, reported) {
			t.Fatal("written again within the interval")
		}
	})

	// Facts that are being read when a generation is applied do not delay
	// it, and nothing is read or written while it runs.
	t.Run("never in the way of a generation", func(t *testing.T) {
		e := &commandEnv{t: t, admin: e.admin, ep: e.ep, creds: e.creds, user: e.user}
		f := newFakeFacts()
		f.block, f.blocked = make(chan struct{}), make(chan struct{}, 100)
		e.resetSwitchConfig(empty)
		applying, finish := make(chan struct{}, 10), make(chan struct{})
		release := sync.OnceFunc(func() { close(finish) })
		defer release() // before the cleanup that waits for the switchlet
		a := &factsApplier{}
		started := make(chan struct{})
		a.onApply = func(ctx context.Context) (ApplyResult, error) {
			applying <- struct{}{}
			<-finish
			return ApplyResult{Ownership: swtypes.OwnershipKnown}, nil
		}
		// The engine answers the first pass only once a read is blocked.
		slow := &gatedApplier{factsApplier: a, gate: started}
		e.startFacts(slow, f, 100*time.Millisecond, 100*time.Millisecond)
		<-f.blocked
		close(started)
		select {
		case <-applying:
		case <-time.After(3 * time.Second):
			t.Fatal("the generation waits for the facts")
		}
		time.Sleep(300 * time.Millisecond)
		reads := f.count()
		// A round that was not dropped would now go on and write.
		f.set(func(f *fakeFacts) { close(f.block); f.block = nil })
		time.Sleep(500 * time.Millisecond)
		if got := f.count(); got != reads {
			t.Fatalf("%d reads while the generation was applied", got-reads)
		}
		if st := getSwitchConfig(t, e.admin).Status; st.Interfaces != nil {
			t.Fatal("facts written while the generation was applied")
		}
		release()
		waitFor(t, "facts after the generation", func() bool {
			st := getSwitchConfig(t, e.admin).Status
			return st.AppliedGeneration > 0 && len(st.Interfaces) == 3
		})
	})

	t.Run("not while a transaction is rolled back", func(t *testing.T) {
		e := &commandEnv{t: t, admin: e.admin, ep: e.ep, creds: e.creds, user: e.user}
		f := newFakeFacts()
		e.resetSwitchConfig(empty)
		a := &factsApplier{}
		a.entry.Store(true)
		e.startFacts(a, f, 100*time.Millisecond, time.Hour)
		time.Sleep(time.Second)
		if f.count() != 0 {
			t.Fatal("read while a transaction was in flight")
		}
		a.entry.Store(false)
		waitFor(t, "facts", func() bool { return len(getSwitchConfig(t, e.admin).Status.Interfaces) == 3 })
	})

	// What cannot be read keeps its last report; the rest is reported.
	t.Run("a failed read clears nothing", func(t *testing.T) {
		e := &commandEnv{t: t, admin: e.admin, ep: e.ep, creds: e.creds, user: e.user}
		f := newFakeFacts()
		e.resetSwitchConfig(empty)
		e.startFacts(&factsApplier{}, f, 100*time.Millisecond, time.Hour)
		waitFor(t, "facts", func() bool { return len(getSwitchConfig(t, e.admin).Status.Interfaces) == 3 })
		f.set(func(f *fakeFacts) {
			f.failed = swtypes.NewErrorStatus(swerrors.BAD_REQUEST, "redis is down")
			f.device.SonicOSVersion = "202505"
		})
		waitFor(t, "firmware", func() bool { return getSwitchConfig(t, e.admin).Status.Device.FirmwareVersion == "202505" })
		if n := len(getSwitchConfig(t, e.admin).Status.Interfaces); n != 3 {
			t.Fatalf("%d interfaces after a failed read", n)
		}
	})

	// The CRD accepts the largest report the switchlet can send.
	t.Run("large chassis", func(t *testing.T) {
		e := &commandEnv{t: t, admin: e.admin, ep: e.ep, creds: e.creds, user: e.user}
		f := newFakeFacts()
		f.ports, f.neighbors = nil, map[string]swtypes.InterfaceNeighbor{}
		for n := range api.SwitchConfigMaxInterfaces + 50 {
			name := fmt.Sprintf("Ethernet%d", n)
			f.ports = append(f.ports, swtypes.Interface{NativeName: name, AliasName: strings.Repeat("a", 200), MacAddress: "52:54:00:00:00:02", AdminStatus: swtypes.StatusUp, OperationStatus: swtypes.StatusUp})
			f.neighbors[name] = swtypes.InterfaceNeighbor{MacAddress: "52:54:00:00:01:01", SystemName: strings.Repeat("<", 5000), Handle: strings.Repeat("\x00é", 5000)}
		}
		e.resetSwitchConfig(empty)
		e.startFacts(&factsApplier{}, f, 200*time.Millisecond, time.Hour)
		waitFor(t, "facts", func() bool {
			return len(getSwitchConfig(t, e.admin).Status.Interfaces) == api.SwitchConfigMaxInterfaces
		})
		st := getSwitchConfig(t, e.admin).Status
		data, _ := json.Marshal(st.Interfaces)
		if len(data) > factsBudget || st.Interfaces[0].Neighbor == nil || st.Interfaces[1023].OperationalState != api.OperationStateUp {
			t.Fatalf("%d bytes, first %+v, last %+v", len(data), st.Interfaces[0], st.Interfaces[1023])
		}
	})
}

// gatedApplier answers Sync's reads of the routing mode and claims only once
// gate is closed.
type gatedApplier struct {
	*factsApplier
	gate chan struct{}
}

func (g *gatedApplier) Claims(context.Context) ([]string, error) {
	<-g.gate
	return nil, nil
}

// An older manager's CRD drops the facts. The switchlet does not write them
// every interval for nothing.
func TestFactsTheCRDDoesNotKnowAreNotWrittenEveryInterval(t *testing.T) {
	e := newCommandEnv(t)
	dropFactsFromCRD(t, e)
	f := newFakeFacts()
	e.resetSwitchConfig(api.SwitchConfigSpec{SchemaVersion: 1})
	s := e.startFacts(&factsApplier{}, f, 100*time.Millisecond, time.Hour)
	waitFor(t, "applied", func() bool { return getSwitchConfig(t, e.admin).Status.AppliedGeneration > 0 })
	waitFor(t, "reads", func() bool { return f.count() > 3 })
	at := func() time.Time { s.facts.mu.Lock(); defer s.facts.mu.Unlock(); return s.facts.sentAt }
	first, reads := at(), f.count()
	waitFor(t, "more reads", func() bool { return f.count() > reads+5 })
	if got := at(); first.IsZero() || !got.Equal(first) {
		t.Fatalf("written at %s and again at %s", first, got)
	}
}

// dropFactsFromCRD makes the SwitchConfig CRD the one of an earlier release.
func dropFactsFromCRD(t *testing.T, e *commandEnv) {
	t.Helper()
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	if err := e.admin.Get(t.Context(), client.ObjectKey{Name: "switchconfigs.sonic.k8c.io"}, crd); err != nil {
		t.Fatal(err)
	}
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	for _, field := range []string{"device", "interfaces"} {
		unstructured.RemoveNestedField(versions[0].(map[string]any), "schema", "openAPIV3Schema", "properties", "status", "properties", field)
	}
	if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Update(t.Context(), crd); err != nil {
		t.Fatal(err)
	}
	// Until kube-apiserver serves the changed schema.
	probe := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"schemaVersion": int64(1)}}}
	probe.SetGroupVersionKind(api.GroupVersion.WithKind("SwitchConfig"))
	probe.SetNamespace(api.SwitchConfigNamespace)
	probe.SetName("probe")
	if err := e.admin.Create(t.Context(), probe); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the changed schema", func() bool {
		err := e.admin.Status().Patch(t.Context(), probe, client.RawPatch(types.MergePatchType, []byte(`{"status":{"device":{"sku":"x"}}}`)))
		_, kept, _ := unstructured.NestedMap(probe.Object, "status", "device")
		return err == nil && !kept
	})
}
