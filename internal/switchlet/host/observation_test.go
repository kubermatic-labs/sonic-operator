// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// steppedBackend runs during on every observation, with its number, and
// records whether the record lock was free while it ran.
type steppedBackend struct {
	*fakeBackend
	t      *testing.T
	dir    string
	fence  func() (string, error)
	during func(n int)
	free   []bool
}

func (b *steppedBackend) ObservationFence(context.Context, Request) (string, error) {
	if b.fence == nil {
		return "", nil
	}
	return b.fence()
}

func (b *steppedBackend) Observe(ctx context.Context, q Request) (Result, error) {
	out, err := b.fakeBackend.Observe(ctx, q)
	_, unlock, lockErr := lockRecordMode(b.t.Context(), b.dir, nil, true)
	if lockErr == nil {
		unlock()
	} else if !errors.Is(lockErr, ErrBusy) {
		b.t.Errorf("host record lock: %v", lockErr)
	}
	b.free = append(b.free, lockErr == nil)
	if b.during != nil {
		b.during(len(b.free))
	}
	return out, err
}

func steppedEngine(t *testing.T) (*Engine, *steppedBackend) {
	t.Helper()
	e, f, _ := newTestEngine(t)
	b := &steppedBackend{fakeBackend: f, t: t, dir: e.dir}
	e.backend = b
	return e, b
}

func (b *steppedBackend) requireObservations(want ...bool) {
	b.t.Helper()
	if len(b.free) != len(want) {
		b.t.Fatalf("observations with a free record lock: %v, want %v", b.free, want)
	}
	for i := range want {
		if b.free[i] != want[i] {
			b.t.Fatalf("observations with a free record lock: %v, want %v", b.free, want)
		}
	}
}

// changeRecord changes the record as another process does.
func changeRecord(t *testing.T, e *Engine, change func(*record)) {
	t.Helper()
	other, err := NewEngine(e.dir, &fakeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := other.withRecord(ctx, func(r *record) error { change(r); return other.save(r) }); err != nil {
		t.Error("the host record lock is not free during the observation:", err)
	}
}

func TestGetLeavesRecordLockFreeDuringObservation(t *testing.T) {
	e, b := steppedEngine(t)
	b.during = func(int) {
		if err := WithArtifactExclusion(t.Context(), e.dir, func() error { return nil }); err != nil {
			t.Errorf("artifact exclusion during an observation: %v", err)
		}
		if !e.mu.TryLock() {
			t.Error("the engine mutex is held during an observation")
			return
		}
		e.mu.Unlock()
	}
	if got, err := e.Get(t.Context(), managementRequest(), "read"); err != nil || !got.Ready() {
		t.Fatalf("%+v %v", got, err)
	}
	b.requireObservations(true)
}

func TestGetDiscardsObservationWhenSomethingChanged(t *testing.T) {
	q := managementRequest()
	for name, change := range map[string]func(*testing.T, *Engine, *string){
		"claim": func(t *testing.T, e *Engine, _ *string) {
			changeRecord(t, e, func(r *record) { r.Management.Owner = "foreign" })
		},
		"equal content": func(t *testing.T, e *Engine, _ *string) { changeRecord(t, e, func(*record) {}) },
		"record removed": func(t *testing.T, e *Engine, _ *string) {
			if err := os.Remove(filepath.Join(e.dir, "host.json")); err != nil {
				t.Error(err)
			}
		},
		"fence": func(_ *testing.T, _ *Engine, fence *string) { *fence = "second" },
	} {
		t.Run(name, func(t *testing.T) {
			e, b := steppedEngine(t)
			changeRecord(t, e, func(r *record) { r.Management = requestClaim(q) })
			fence := "first"
			b.fence = func() (string, error) { return fence, nil }
			b.during = func(n int) {
				if n == 1 {
					change(t, e, &fence)
					b.native = false // what the holder left behind
				}
			}
			got, err := e.Get(t.Context(), q, "read")
			if err != nil || got.RuntimeVerified {
				t.Fatalf("an observation from before the change was returned: %+v %v", got, err)
			}
			want := map[string]string{"claim": "foreign", "record removed": ""}
			owner, ok := want[name]
			if !ok {
				owner = q.Owner
			}
			if got.Owner != owner {
				t.Fatalf("owner %q, want the one of the latest record, %q", got.Owner, owner)
			}
			b.requireObservations(true, false)
		})
	}
}

// Without a record at both ends there is still a change to see in between.
func TestGetDiscardsObservationWhenRecordAppears(t *testing.T) {
	e, b := steppedEngine(t)
	b.during = func(n int) {
		if n == 1 {
			changeRecord(t, e, func(*record) {})
		}
	}
	if _, err := e.Get(t.Context(), managementRequest(), "read"); err != nil {
		t.Fatal(err)
	}
	b.requireObservations(true, false)
}

func TestGetChangedEveryTimeEndsUnderRecordLock(t *testing.T) {
	e, b := steppedEngine(t)
	q := managementRequest()
	b.during = func(n int) {
		if b.free[n-1] {
			changeRecord(t, e, func(r *record) { r.System = &claim{Owner: "o", Target: "t", Revision: randomID()} })
		}
	}
	for range 3 {
		b.free = nil
		if got, err := e.Get(t.Context(), q, "read"); err != nil || !got.Ready() {
			t.Fatalf("%+v %v", got, err)
		}
		b.requireObservations(true, false)
	}
}

func TestChallengeComesOnlyFromObservationUnderRecordLock(t *testing.T) {
	pending := func(q Request) *transaction {
		return &transaction{ID: strings.Repeat("a", 64), Claim: *requestClaim(q), Candidate: *q.Management, Created: time.Now().Add(-time.Second), Deadline: time.Now().Add(time.Minute), Connection: "first"}
	}
	for _, when := range []string{"before", "during"} {
		t.Run(when, func(t *testing.T) {
			e, b := steppedEngine(t)
			q := managementRequest()
			appear := func() {
				changeRecord(t, e, func(r *record) { r.Management, r.Pending = requestClaim(q), pending(q) })
			}
			want := []bool{false}
			if when == "before" {
				appear()
			} else {
				want = []bool{true, false}
				b.during = func(n int) {
					if n == 1 {
						if e.proof != (proof{}) {
							t.Error("proof without a pending transaction")
						}
						appear()
					}
				}
			}
			got, err := e.Get(t.Context(), q, "fresh")
			if err != nil || got.Recovery != "Pending" || got.Challenge == "" || e.proof.challenge != got.Challenge {
				t.Fatalf("%+v %v", got, err)
			}
			b.requireObservations(want...)
		})
	}
}

// The verification inside a SwitchConfig transaction decides on its
// confirmation, and a backend can ask for the lock.
func TestGetStaysUnderRecordLock(t *testing.T) {
	t.Run("transaction", func(t *testing.T) {
		e, b := steppedEngine(t)
		if _, err := e.Get(txn.Within(t.Context()), managementRequest(), ""); err != nil {
			t.Fatal(err)
		}
		b.requireObservations(false)
	})
	t.Run("backend", func(t *testing.T) {
		e, b := steppedEngine(t)
		b.fence = func() (string, error) { return "", errObserveLocked }
		if _, err := e.Get(t.Context(), managementRequest(), ""); err != nil {
			t.Fatal(err)
		}
		b.requireObservations(false)
	})
}

func TestEnsureReproofRunsWithoutRecordLock(t *testing.T) {
	setup := func(t *testing.T) (*Engine, *steppedBackend, Request) {
		e, b := steppedEngine(t)
		q := managementRequest()
		if _, err := e.Ensure(t.Context(), q, "first"); err != nil {
			t.Fatal(err)
		}
		b.free = nil
		return e, b, q
	}
	t.Run("unchanged", func(t *testing.T) {
		e, b, q := setup(t)
		if got, err := e.Ensure(t.Context(), q, "repeat"); err != nil || !got.Ready() || got.Owner != q.Owner {
			t.Fatalf("%+v %v", got, err)
		}
		b.requireObservations(true)
	})
	for name, want := range map[string]error{"foreign": ErrConflict, "equal content": nil} {
		t.Run(name, func(t *testing.T) {
			e, b, q := setup(t)
			b.during = func(n int) {
				if n == 1 {
					changeRecord(t, e, func(r *record) {
						if name == "foreign" {
							r.Management.Owner = "foreign"
						}
					})
				}
			}
			if _, err := e.Ensure(t.Context(), q, "repeat"); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			if name == "foreign" {
				b.requireObservations(true)
			} else {
				b.requireObservations(true, false)
			}
		})
	}
	// The locked proof as well: the change comes after it.
	t.Run("locked proof", func(t *testing.T) {
		e, b, q := setup(t)
		b.fence = func() (string, error) { return "", errObserveLocked }
		var once sync.Once
		b.exclusive = func(ctx context.Context, fn func(context.Context) error) error {
			once.Do(func() { changeRecord(t, e, func(*record) {}) })
			return fn(ctx)
		}
		if _, err := e.Ensure(t.Context(), q, "repeat"); err != nil {
			t.Fatal(err)
		}
		b.requireObservations(false, false)
	})
}

type blockingBackend struct {
	*fakeBackend
	entered         chan struct{}
	release         chan struct{}
	running, serial atomic.Int32
}

func (b *blockingBackend) Observe(ctx context.Context, q Request) (Result, error) {
	if b.running.Add(1) != 1 {
		b.serial.Add(1)
	}
	defer b.running.Add(-1)
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return b.fakeBackend.Observe(ctx, q)
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func TestConcurrentGetsDoNotOverlapAndRespectContext(t *testing.T) {
	e, f, _ := newTestEngine(t)
	b := &blockingBackend{fakeBackend: f, entered: make(chan struct{}, 8), release: make(chan struct{})}
	e.backend = b
	get := func(ctx context.Context) chan error {
		done := make(chan error, 1)
		go func() { _, err := e.Get(ctx, managementRequest(), "read"); done <- err }()
		return done
	}
	first := get(t.Context())
	<-b.entered
	waiting, cancelWaiting := context.WithCancel(t.Context())
	second, third := get(waiting), get(t.Context())
	cancelWaiting()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled while waiting: %v", err)
	}
	b.release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	<-b.entered
	b.release <- struct{}{}
	if err := <-third; err != nil {
		t.Fatal(err)
	}
	observing, cancelObserving := context.WithCancel(t.Context())
	fourth := get(observing)
	<-b.entered
	cancelObserving()
	if err := <-fourth; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled while observing: %v", err)
	}
	if b.serial.Load() != 0 || len(b.entered) != 0 {
		t.Fatal("observations overlapped, or a cancelled one was repeated")
	}
	if !e.observing.TryLock() || !e.mu.TryLock() {
		t.Fatal("a lock leaked")
	}
	if _, unlock, err := lockRecordMode(t.Context(), e.dir, nil, true); err != nil {
		t.Fatal("the record lock leaked:", err)
	} else {
		unlock()
	}
}

func TestObservationFenceSeesHoldersThatKeepTheRecord(t *testing.T) {
	private := func(t *testing.T) string {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	system := Request{Kind: "System"}
	setup := func(t *testing.T) (*Native, string) {
		reservations := private(t)
		return &Native{
			ReservationIdentity: func(context.Context) (string, error) { return artifactstate.Identity(reservations) },
			ReadFile:            func(string) ([]byte, error) { return []byte(`{}`), nil },
		}, reservations
	}
	fence := func(t *testing.T, n *Native) string {
		t.Helper()
		got, err := n.ObservationFence(t.Context(), system)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	t.Run("reservation", func(t *testing.T) {
		n, dir := setup(t)
		before := fence(t, n)
		store := func(phase string) {
			if err := artifactstate.Store(dir, artifactstate.Reservation{Version: 1, Owner: "artifact", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: phase}); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 { // The second round leaves equal content.
			store("Active")
			if _, err := n.ObservationFence(t.Context(), system); !errors.Is(err, artifactstate.ErrReserved) {
				t.Fatalf("active reservation: %v", err)
			}
			store("Idle")
			after := fence(t, n)
			if after == before {
				t.Fatal("a reservation made and released in between is not seen")
			}
			before = after
		}
	})
	t.Run("transaction", func(t *testing.T) {
		n, _ := setup(t)
		n.transactionDir = private(t)
		group := &fenceGroup{}
		engine, err := txn.Open(n.transactionDir, []txn.Group{group}, txn.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		before := fence(t, n)
		group.restore = func() {
			if _, err := n.ObservationFence(t.Context(), system); err == nil {
				t.Error("a restore runs, and the observation needs no lock")
			}
		}
		apply := errors.New("refused")
		_, _ = engine.Apply(t.Context(), txn.Plan{Generation: txn.Generation{UID: "u", Number: 1, Digest: strings.Repeat("c", 64)}, Groups: []string{"fence"}, Apply: func(context.Context) error { return apply }, Verify: func(context.Context) error { return nil }}, "conn")
		if group.restores != 1 {
			t.Fatalf("%d restores", group.restores)
		}
		if fence(t, n) == before {
			t.Fatal("a transaction rolled back in between is not seen")
		}
	})
	t.Run("imported boot MAC", func(t *testing.T) {
		n, _ := setup(t)
		profile := NativeProfile{}
		n.ReadFile = func(string) ([]byte, error) { return json.Marshal(profile) }
		q := managementRequest()
		if _, err := n.ObservationFence(t.Context(), q); err != nil {
			t.Fatal(err)
		}
		profile.LegacyMACHooks = []LegacyMACHook{{}}
		if _, err := n.ObservationFence(t.Context(), q); !errors.Is(err, errObserveLocked) {
			t.Fatalf("imported hook: %v", err)
		}
		n.ReadFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
		if _, err := n.ObservationFence(t.Context(), q); !errors.Is(err, errObserveLocked) {
			t.Fatalf("unreadable profile: %v", err)
		}
	})
	t.Run("unset", func(t *testing.T) {
		if _, err := (&Native{}).ObservationFence(t.Context(), system); !errors.Is(err, errObserveLocked) {
			t.Fatal(err)
		}
	})
}

type fenceGroup struct {
	restores int
	restore  func()
}

func (*fenceGroup) Name() string                             { return "fence" }
func (*fenceGroup) Deadline() time.Duration                  { return 0 }
func (*fenceGroup) Snapshot(context.Context) ([]byte, error) { return []byte("{}"), nil }
func (*fenceGroup) Persist(context.Context) error            { return nil }
func (g *fenceGroup) Restore(context.Context, []byte) error {
	g.restores++
	g.restore()
	return nil
}
