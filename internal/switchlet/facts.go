// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/devicefacts"
)

// FactsReader reads the device facts. The agent's backend implements it with
// the functions that serve GetDeviceInfo, ListInterfaces, ListPorts and
// GetInterfaceNeighbor under push delivery.
type FactsReader interface {
	GetDeviceInfo(ctx context.Context) (*agent.SwitchDevice, *agent.Status)
	ListInterfaces(ctx context.Context) (*agent.InterfaceList, *agent.Status)
	ListPorts(ctx context.Context) (*agent.PortList, *agent.Status)
	GetInterfaceNeighbor(ctx context.Context, iface *agent.Interface) (*agent.InterfaceNeighbor, *agent.Status)
}

const (
	// DefaultFactsInterval is how often the facts are read. It is also the
	// least time between two status writes for them, so that a flapping port
	// or neighbor costs at most one write per interval, and the time within
	// which a changed fact is reported. The manager polls a push switch at
	// the same interval.
	DefaultFactsInterval = time.Minute
	// factsRetry is the first wait after facts that could not be read or
	// written; it doubles up to the interval.
	factsRetry = 5 * time.Second
	// factsRewrite is how long the same facts are not written again although
	// the SwitchConfig does not show them: the CRD of an older manager drops
	// the fields it does not know.
	factsRewrite = 10 * time.Minute
	// factsBudget bounds the encoded status.interfaces. The compiler keeps
	// the object without its status below api.SwitchConfigSizeBudget; both,
	// with the field ownership kube-apiserver adds, stay below etcd's limit.
	factsBudget = 256 * 1024
)

// factsReporter is the state of the facts loop. A generation that is about to
// be applied cancels the reads of the round that runs and lets none start
// (hold); it never waits for the reporter.
type factsReporter struct {
	wake chan struct{}

	mu     sync.Mutex
	held   int
	missed bool
	cancel context.CancelFunc

	// The rest is written by the loop only. sent, sentUID and sentAt are the
	// facts written last.
	sent     facts
	sentUID  types.UID
	sentAt   time.Time
	failures int
	problem  string
	// cut is set once a report was cut to its bounds, to log it once.
	cut bool
}

// facts is one reading. A part that could not be read is not known, and the
// SwitchConfig keeps what was reported before.
type facts struct {
	device          *api.SwitchConfigDeviceStatus
	interfaces      []api.SwitchConfigInterfaceStatus
	interfacesKnown bool
}

func (f *factsReporter) poke() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// hold keeps the facts from being read until release is called. A status
// write that has already started is completed.
func (f *factsReporter) hold() (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held++
	if f.cancel != nil {
		f.cancel()
		f.missed = true
	}
	return func() {
		f.mu.Lock()
		f.held--
		wake := f.held == 0 && f.missed
		if wake {
			f.missed = false
		}
		f.mu.Unlock()
		if wake {
			f.poke()
		}
	}
}

// begin starts a round, unless one may not run now.
func (f *factsReporter) begin(ctx context.Context) (round context.Context, end func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held > 0 {
		f.missed = true
		return nil, nil, false
	}
	round, cancel := context.WithCancel(ctx)
	f.cancel = cancel
	return round, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.cancel = nil
		cancel()
	}, true
}

// factsFailed returns the wait after a failed round and logs why once.
func (s *Switchlet) factsFailed(err error) time.Duration {
	f := &s.facts
	if f.problem != err.Error() {
		f.problem = err.Error()
		s.cfg.Logf("reporting device facts: %v; retrying", err)
	}
	wait := factsRetry
	for range min(f.failures, 10) {
		wait *= 2
	}
	f.failures++
	return min(wait, s.cfg.FactsInterval)
}

// reportFacts reads the device facts every FactsInterval, and at once when a
// SwitchConfig appears, and writes them when they changed. It does not depend
// on any generation being applied: the SwitchInterfaces of a new switch come
// from its first report.
func (s *Switchlet) reportFacts(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.facts.wake:
		case <-timer.C:
		}
		timer.Reset(s.reportFactsOnce(ctx))
	}
}

// reportFactsOnce runs one round and returns the wait until the next.
func (s *Switchlet) reportFactsOnce(ctx context.Context) time.Duration {
	f, interval := &s.facts, s.cfg.FactsInterval
	if !s.informer.HasSynced() {
		return min(time.Second, interval)
	}
	sc := s.current()
	if sc == nil {
		return interval
	}
	if since := time.Since(f.sentAt); f.failures == 0 && f.sentUID == sc.UID && since < interval {
		// Woken early; the last write is not an interval ago.
		return interval - since
	}
	round, end, ok := f.begin(ctx)
	if !ok {
		// The release of the hold wakes the loop.
		return interval
	}
	defer end()
	// Also a transaction this process did not start, for example one that
	// is rolled back after a restart. The transaction decides what the
	// switch looks like in the end; what it looks like meanwhile is no fact.
	engine, err := s.cfg.Applier.EngineStatus(round)
	if round.Err() != nil {
		return interval
	}
	if err != nil {
		return s.factsFailed(fmt.Errorf("reading the transaction journal: %w", err))
	}
	if engine.Entry != nil {
		return min(factsRetry, interval)
	}
	got, readErr := s.readFacts(round)
	if round.Err() != nil {
		return interval
	}
	status := map[string]any{}
	if d := got.device; d != nil && !equality.Semantic.DeepEqual(d, sc.Status.Device) {
		// Every field, because a merge patch keeps the ones left out.
		status["device"] = map[string]any{"macAddress": d.MACAddress, "sku": d.SKU, "firmwareVersion": d.FirmwareVersion}
	}
	if got.interfacesKnown && !equality.Semantic.DeepEqual(got.interfaces, sc.Status.Interfaces) {
		status["interfaces"] = got.interfaces
	}
	repeated := f.sentUID == sc.UID && time.Since(f.sentAt) < factsRewrite && equality.Semantic.DeepEqual(f.sent.device, got.device) &&
		equality.Semantic.DeepEqual(f.sent.interfaces, got.interfaces)
	if len(status) > 0 && !repeated {
		// Not cancelled with the round: a write that was sent may have
		// reached kube-apiserver, and one not known to have would be sent
		// again within the interval. It touches nothing on the switch, and
		// the confirmation of a generation retries a Conflict with it.
		if err := patchStatus(ctx, s.clients, s.cfg.RequestTimeout, sc.Namespace, sc.Name, sc.UID, status); err != nil {
			return s.factsFailed(fmt.Errorf("writing SwitchConfig status: %w", err))
		}
		f.mu.Lock()
		f.sent, f.sentUID, f.sentAt = got, sc.UID, time.Now()
		f.mu.Unlock()
	}
	if readErr != nil {
		return s.factsFailed(readErr)
	}
	f.failures, f.problem = 0, ""
	return interval
}

// readFacts reads both parts. What could be read is returned with the error
// of the other.
func (s *Switchlet) readFacts(ctx context.Context) (facts, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	var out facts
	device, deviceErr := s.readDevice(ctx)
	if deviceErr == nil {
		out.device = device
	}
	interfaces, err := s.readInterfaces(ctx)
	if err == nil {
		out.interfaces, out.interfacesKnown = interfaces, true
	}
	return out, errors.Join(deviceErr, err)
}

func (s *Switchlet) readDevice(ctx context.Context) (*api.SwitchConfigDeviceStatus, error) {
	d, st := s.cfg.Facts.GetDeviceInfo(ctx)
	if err := readFailed("device", d == nil, st); err != nil {
		return nil, err
	}
	if err := readFailed("device", false, &d.Status); err != nil {
		return nil, err
	}
	out := devicefacts.Device(api.SwitchConfigDeviceStatus{MACAddress: d.LocalMacAddress, SKU: d.Hwsku, FirmwareVersion: d.SonicOSVersion})
	return &out, nil
}

// readFailed returns the failure of one read.
func readFailed(what string, missing bool, st *agent.Status) error {
	switch {
	case st != nil && st.Code != 0:
		return fmt.Errorf("reading the %s: %s", what, st.Message)
	case missing:
		return fmt.Errorf("reading the %s: no answer", what)
	}
	return nil
}

func (s *Switchlet) readInterfaces(ctx context.Context) ([]api.SwitchConfigInterfaceStatus, error) {
	list, st := s.cfg.Facts.ListInterfaces(ctx)
	if err := readFailed("interfaces", list == nil, st); err != nil {
		return nil, err
	}
	if err := readFailed("interfaces", false, &list.Status); err != nil {
		return nil, err
	}
	ports, st := s.cfg.Facts.ListPorts(ctx)
	if err := readFailed("ports", ports == nil, st); err != nil {
		return nil, err
	}
	if err := readFailed("ports", false, &ports.Status); err != nil {
		return nil, err
	}
	physical := map[string]bool{}
	for _, p := range ports.Items {
		physical[p.Name] = true
	}
	out := make([]api.SwitchConfigInterfaceStatus, 0, len(list.Items))
	for _, i := range list.Items {
		if err := readFailed("interface "+i.NativeName, false, &i.Status); err != nil {
			return nil, err
		}
		if !devicefacts.PortName(i.NativeName) {
			continue
		}
		// Unknown stays Unknown; the error only says so.
		admin, _ := agent.AgentDeviceStatusToAPIAdminState(i.AdminStatus)
		oper, _ := agent.AgentDeviceStatusToAPIOperationState(i.OperationStatus)
		out = append(out, api.SwitchConfigInterfaceStatus{Name: i.NativeName, AdminState: admin, OperationalState: oper,
			AliasName: i.AliasName, MACAddress: i.MacAddress, PhysicalPort: physical[i.NativeName]})
	}
	slices.SortFunc(out, func(a, b api.SwitchConfigInterfaceStatus) int { return portNumber(a.Name) - portNumber(b.Name) })
	if len(out) > api.SwitchConfigMaxInterfaces {
		s.factsCut("the switch has %d ports; reporting the first %d", len(out), api.SwitchConfigMaxInterfaces)
		out = out[:api.SwitchConfigMaxInterfaces]
	}
	for i := range out {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, st := s.cfg.Facts.GetInterfaceNeighbor(ctx, &agent.Interface{TypeMeta: agent.TypeMeta{Kind: agent.InterfaceKind}, Name: out[i].Name})
		if n != nil && n.Status.Code != 0 {
			st = &n.Status
		}
		if st == nil || st.Code != agenterrors.NOT_FOUND {
			// Not known is not the same as no neighbor.
			if err := readFailed("neighbor of "+out[i].Name, n == nil, st); err != nil {
				return nil, err
			}
			out[i].Neighbor = &api.Neighbor{MacAddress: n.MacAddress, SystemName: n.SystemName, InterfaceHandle: n.Handle}
		}
		out[i], _ = devicefacts.Interface(out[i])
	}
	return s.fitFacts(out), nil
}

// factsCut logs once that a report was cut to its bounds.
func (s *Switchlet) factsCut(format string, args ...any) {
	if !s.facts.cut {
		s.facts.cut = true
		s.cfg.Logf("reporting device facts: "+format, args...)
	}
}

func portNumber(name string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(name, "Ethernet"))
	return n
}

// fitFacts keeps the encoded list within factsBudget: first the neighbors,
// then the aliases are left out, from the last port on. Ports and their
// states are always reported.
func (s *Switchlet) fitFacts(list []api.SwitchConfigInterfaceStatus) []api.SwitchConfigInterfaceStatus {
	size := func(i api.SwitchConfigInterfaceStatus) int {
		data, _ := json.Marshal(i)
		return len(data) + 1
	}
	total := 2
	for _, i := range list {
		total += size(i)
	}
	dropped := 0
	for _, drop := range []func(*api.SwitchConfigInterfaceStatus){
		func(i *api.SwitchConfigInterfaceStatus) { i.Neighbor = nil },
		func(i *api.SwitchConfigInterfaceStatus) { i.AliasName = "" },
	} {
		for n := len(list) - 1; n >= 0 && total > factsBudget; n-- {
			before := size(list[n])
			drop(&list[n])
			total -= before - size(list[n])
			dropped++
		}
	}
	if dropped > 0 {
		s.factsCut("the facts of %d ports exceed %d bytes; left out the neighbors or aliases of the last ports", len(list), factsBudget)
	}
	return list
}
