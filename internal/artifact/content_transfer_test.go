// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestCanceledEngineQueueNeverRunsNativeWork(t *testing.T) {
	e, _ := testEngine(t)
	called := false
	e.Health = func() error { called = true; return nil }
	b := testBundle()
	e.mu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.ObserveContext(ctx, b); done <- err }()
	if err := <-done; err == nil {
		t.Fatal("canceled queued request succeeded")
	}
	e.mu.Unlock()
	if called {
		t.Fatal("canceled queued work reached native health")
	}
}

func TestMaximumAdmittedStageMemoryBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("maximum stage characterization")
	}
	seed := bootstrapFixture(t)
	header := seed.Bootstrap.Supervisor
	e, root := testEngine(t)
	p := filepath.Join(root, "usr/local/sbin/sonic-operator-agent")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(header)
	_ = f.Truncate(96 << 20)
	_ = f.Close()
	runtime.GC()
	var initial runtime.MemStats
	runtime.ReadMemStats(&initial)
	var peak atomic.Uint64
	done := make(chan struct{})
	go func() {
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			for old := peak.Load(); m.HeapAlloc > old && !peak.CompareAndSwap(old, m.HeapAlloc); old = peak.Load() {
			}
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	data := make([]byte, 96<<20)
	copy(data, header)
	b := testBundle()
	b.Files = []File{{Slot: "AgentBinary", Data: data, SHA256: Digest(data)}}
	completeAgentFixture(t, e, &b)
	_, err = e.Ensure(b, time.Now())
	close(done)
	if err != nil {
		t.Fatal(err)
	}
	growth := peak.Load() - initial.HeapAlloc
	t.Logf("maximum admitted 96-MiB binary stage peak additional Go heap: %d bytes", growth)
	if growth > 512<<20 {
		t.Fatal("stage exceeded declared Go heap budget")
	}
}
