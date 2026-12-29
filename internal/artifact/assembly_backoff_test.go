// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

// countingFence counts the full attempts, each of which would lock, sync and
// validate every journal. err, when set, is the answer of every attempt.
type countingFence struct {
	attempts int
	err      error
}

func (f *countingFence) WithMutation(_ context.Context, action func() error) error {
	f.attempts++
	if f.err != nil {
		return f.err
	}
	return action()
}
func (f *countingFence) WithSwitchletRecovery(ctx context.Context, _, _, _ string, action func() error) error {
	return f.WithMutation(ctx, action)
}

// The real host record lock is taken and released in fake time, so the cases
// depend on the retry schedule and not on the speed of the machine. The real
// lookup finds it, but can miss it when other processes release locks and the
// kernel's list is longer than one read. While the test itself holds the lock, a
// miss is therefore looked up again; a lookup that never finds it still fails.
func TestArtifactAssemblyBacksOffWhileHostLockIsHeld(t *testing.T) {
	const ms = time.Millisecond
	type hold struct{ from, to time.Duration }
	for _, tc := range []struct {
		name   string
		holds  []hold
		err    error
		cancel time.Duration
		want   error
		// The action, or without one the guard, ends in [earliest, latest].
		earliest, latest time.Duration
		maxAttempts      int
	}{
		{name: "free", latest: 0, maxAttempts: 1},
		{name: "short hold", holds: []hold{{0, 12 * ms}}, earliest: 12 * ms, latest: 40 * ms, maxAttempts: 2},
		{name: "freed late", holds: []hold{{0, 1500 * ms}}, earliest: 1500 * ms, latest: 1520 * ms, maxAttempts: 2},
		{name: "gap between long holds", holds: []hold{{0, 900 * ms}, {925 * ms, 5000 * ms}}, earliest: 900 * ms, latest: 925 * ms, maxAttempts: 2},
		{name: "held past the deadline", holds: []hold{{0, 5000 * ms}}, want: context.DeadlineExceeded, earliest: 2000 * ms, latest: 2000 * ms, maxAttempts: 1},
		{name: "canceled while held", holds: []hold{{0, 5000 * ms}}, cancel: 333 * ms, want: context.Canceled, earliest: 333 * ms, latest: 333 * ms, maxAttempts: 1},
		// The hint sees no holder, so only the growing wait limits the attempts.
		{name: "busy without a visible holder", err: host.ErrBusy, want: context.DeadlineExceeded, earliest: 2000 * ms, latest: 2000 * ms, maxAttempts: 25},
	} {
		for _, guard := range []string{"mutation", "switchlet-recovery"} {
			t.Run(tc.name+"/"+guard, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					old, root := testEngine(t)
					old.Close()
					dir := filepath.Join(root, "host/sonic-operator-host-journal")
					for _, p := range []string{dir, filepath.Join(root, "etc/sonic")} {
						if err := os.MkdirAll(p, 0700); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(root, host.RecoveryConfigFile), []byte(`{"journalDir":"/host/sonic-operator-host-journal","redisAddress":"127.0.0.1:6379"}`), 0600); err != nil {
						t.Fatal(err)
					}
					lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = lock.Close() }()
					f := &countingFence{err: tc.err}
					e, n, err := NewNativeEngine(root, "/host/artifacts", old.Policy, f)
					if err != nil {
						t.Fatal(err)
					}
					defer e.Close()
					var holding atomic.Bool
					lookup := n.recordLockHeld
					n.recordLockHeld = func(dir string) bool {
						held := lookup(dir)
						for range 20 {
							if held || !holding.Load() {
								break
							}
							held = lookup(dir)
						}
						return held
					}
					token, manifest := strings.Repeat("a", 32), strings.Repeat("b", 64)
					if err := artifactstate.Store(e.reservationDir(), artifactstate.Reservation{Version: 1, Owner: "owner", Token: token, Manifest: manifest, Phase: "Active"}); err != nil {
						t.Fatal(err)
					}

					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					if tc.cancel > 0 {
						time.AfterFunc(tc.cancel, cancel)
					}
					start := time.Now()
					flock := func(how int) {
						if err := syscall.Flock(int(lock.Fd()), how|syscall.LOCK_NB); err != nil {
							t.Errorf("holder: %v", err)
						}
						holding.Store(how == syscall.LOCK_EX)
					}
					sleepUntil := func(at time.Duration) bool {
						select {
						case <-ctx.Done():
							return false
						case <-time.After(time.Until(start.Add(at))):
							return true
						}
					}
					go func() {
						defer flock(syscall.LOCK_UN)
						for _, h := range tc.holds {
							if !sleepUntil(h.from) {
								return
							}
							flock(syscall.LOCK_EX)
							if !sleepUntil(h.to) {
								return
							}
							flock(syscall.LOCK_UN)
						}
					}()
					synctest.Wait()

					calls := 0
					action := func() error { calls++; return nil }
					if guard == "mutation" {
						err = e.MutationGuard(ctx, action)
					} else {
						err = e.SwitchletRecoveryGuard(ctx, "owner", token, manifest, action)
					}
					took := time.Since(start)
					cancel()
					synctest.Wait()
					wantCalls := 1
					if tc.want != nil {
						wantCalls = 0
					}
					if !errors.Is(err, tc.want) || calls != wantCalls {
						t.Errorf("err=%v want=%v, calls=%d want=%d", err, tc.want, calls, wantCalls)
					}
					if took < tc.earliest || took > tc.latest {
						t.Errorf("ended after %v, want %v to %v", took, tc.earliest, tc.latest)
					}
					if f.attempts > tc.maxAttempts {
						t.Errorf("%d full attempts, want at most %d", f.attempts, tc.maxAttempts)
					}
				})
			})
		}
	}
}
