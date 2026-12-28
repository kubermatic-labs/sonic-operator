// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestCanceledEngineQueueNeverRunsNativeWork(t *testing.T) {
	e, _ := testEngine(t)
	called := false
	e.Health = func() error { called = true; return nil }
	e.ProcessID = func() string { called = true; return "1" }
	e.mu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.EnsureContext(ctx, recordedRelease(), time.Now()); done <- err }()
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
	f := newFakeSwitch(t)
	old := make([]byte, MaxSwitchletBytes)
	copy(old, f.oldBin)
	f.write(agentBinaryPath, old, 0755)
	f.e.Policy.SwitchletUpgrades.Accepted = []string{Digest(old)}
	old = nil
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
	data := make([]byte, MaxSwitchletBytes)
	copy(data, release(f, "v2"))
	f.b.Files = []File{{Slot: slotBinary, Data: data, SHA256: Digest(data)}}
	_, err := f.e.Ensure(f.b, time.Now())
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
