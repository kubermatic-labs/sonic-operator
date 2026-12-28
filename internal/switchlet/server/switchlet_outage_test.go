// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// apiPath is the switch's path to kube-apiserver: a TCP proxy that drops
// every connection, open or new, while down reports true.
type apiPath struct {
	target string
	mu     sync.Mutex
	down   func() bool
}

func (p *apiPath) isDown() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.down != nil && p.down()
}

func (p *apiPath) set(down func() bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
}

func startAPIPath(t *testing.T, server string) (*apiPath, string) {
	t.Helper()
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	p := &apiPath{target: u.Host}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	u.Host = l.Addr().String()
	return p, u.String()
}

func (p *apiPath) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	if p.isDown() {
		return
	}
	up, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			if p.isDown() {
				return
			}
		}
	}
}

// outageEnv is a switchlet that reaches kube-apiserver through an apiPath. A
// confirmation that fails uses up the deadline.
func outageEnv(t *testing.T, name string) (*switchletEnv, *apiPath) {
	t.Helper()
	var path *apiPath
	confirmer := newSwitchletConfirmer()
	e := newSwitchletEnv(t, name, switchletEnvOptions{config: func(e *switchletEnv, cfg *switchlet.Config) {
		path, cfg.Endpoint.Server = startAPIPath(t, cfg.Endpoint.Server)
		dir := filepath.Join(t.TempDir(), "txn")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		engine, err := txn.Open(dir, []txn.Group{txGroup{e.backend}}, txn.Options{
			Clock: e.clock, Logf: t.Logf, ConfirmSettle: -1, ReachableWait: 500 * time.Millisecond,
			Confirm: func(ctx context.Context, g txn.Generation) error {
				err := confirmer.confirm(ctx, g)
				if err != nil {
					e.clock.mu.Lock()
					e.clock.sec += txn.DefaultDeadline.Seconds()
					e.clock.mu.Unlock()
				}
				return err
			},
			Reachable: confirmer.reachability(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.backend.guard = engine.Guard
		e.server.transactions = engine
	}})
	confirmer.bind(e.sl)
	return e, path
}

func (b *txBackend) has(owner string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applied[owner]
}

func (b *txBackend) attempts(owner string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, o := range b.ensured {
		if o == owner {
			n++
		}
	}
	return n
}

// An API outage that starts after the generation was applied rolls it back
// without latching it. Once kube-apiserver answers again, the attempt is
// reported and the generation is applied, without a change to the SwitchConfig.
func TestSwitchletAppliesTheGenerationAfterAnOutage(t *testing.T) {
	e, path := outageEnv(t, "sl-outage")
	red := switchlet.OwnerID("VRF", "Vrf-red")
	blue := switchlet.OwnerID("VRF", "Vrf-blue")
	gen1 := e.setSpec(vrfs("Vrf-red"))
	e.run()
	eventually(t, "generation 1 applied", func() bool { return e.switchConfig().Status.AppliedGeneration == gen1 })

	reported := make(chan metav1.Condition, 1)
	attempt := 0
	e.backend.mu.Lock()
	e.backend.wait = map[string]func(context.Context) *swtypes.Status{blue: func(context.Context) *swtypes.Status { //nolint:unparam // the hook's signature
		if attempt++; attempt == 1 {
			path.set(func() bool { return true })
		} else if c := condition(e.switchConfig(), api.SwitchConfigConditionConfigured); c != nil && attempt == 2 {
			// The report is written before the next attempt starts.
			reported <- *c
		}
		return nil
	}}
	e.backend.mu.Unlock()
	// The switchlet can still write status: a Conflict is retried.
	var gen2 int64
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		sc := e.switchConfig()
		sc.Spec = vrfs("Vrf-red", "Vrf-blue")
		err := e.admin.Update(t.Context(), sc)
		gen2 = sc.Generation
		return err
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the attempt during the outage rolled back", func() bool { return e.backend.attempts(blue) == 1 && !e.backend.has(blue) })
	time.Sleep(2 * time.Second)
	st, err := e.server.transactions.Status(t.Context())
	if err != nil || st.Failed != nil || st.Entry != nil || st.Applied == nil || st.Applied.Number != gen1 {
		t.Fatalf("engine during the outage: %+v %v", st, err)
	}
	if !e.backend.has(red) || e.backend.attempts(blue) != 1 {
		t.Fatal("the last applied generation was lost, or the new one applied during the outage")
	}

	path.set(nil)
	eventually(t, "generation 2 applied after the outage", func() bool { return e.switchConfig().Status.AppliedGeneration == gen2 })
	sc := e.switchConfig()
	if c := condition(sc, api.SwitchConfigConditionConfigured); sc.Status.FailedGeneration != 0 || c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("status: %+v", sc.Status)
	}
	select {
	case c := <-reported:
		if c.Reason != switchlet.ReasonInconclusive || c.Status != metav1.ConditionFalse || c.ObservedGeneration != gen2 || !strings.Contains(c.Message, "attempt 1 of 3") {
			t.Fatalf("report of the outage: %+v", c)
		}
	default:
		t.Fatal("no second attempt")
	}
}

// A generation that cuts the switch's path to kube-apiserver itself is latched
// after one attempt: with the previous configuration restored,
// kube-apiserver answers.
func TestSwitchletLatchesAGenerationThatCutsThePath(t *testing.T) {
	e, path := outageEnv(t, "sl-cut")
	cut := switchlet.OwnerID("VRF", "Vrf-cut")
	path.set(func() bool { return e.backend.has(cut) })
	gen := e.setSpec(vrfs("Vrf-cut"))
	e.run()
	eventually(t, "the generation latched", func() bool { return e.switchConfig().Status.FailedGeneration == gen })
	if c := condition(e.switchConfig(), api.SwitchConfigConditionConfigured); c == nil || c.Reason != switchlet.ReasonRolledBack {
		t.Fatalf("%+v", c)
	}
	time.Sleep(time.Second)
	if n := e.backend.attempts(cut); n != 1 || e.backend.has(cut) {
		t.Fatalf("%d attempts, want 1", n)
	}
}

// Without a switchlet confirmer there is no check: a missed confirmation is
// always latched.
func TestNoReachabilityCheckOutsideSwitchletMode(t *testing.T) {
	if c, _ := newSwitchletConfirmerFor(false); c.reachability() != nil {
		t.Fatal("without the check a missed confirmation must stay latched")
	}
	if c, _ := newSwitchletConfirmerFor(true); c.reachability() == nil {
		t.Fatal("the switchlet needs the check")
	}
}
