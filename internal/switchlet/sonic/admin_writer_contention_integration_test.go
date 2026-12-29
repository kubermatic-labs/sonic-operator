//go:build integration

// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

type pausedHostProof struct {
	host.Backend
	entered, release chan struct{}
}

func (b *pausedHostProof) Observe(ctx context.Context, q host.Request) (host.Result, error) {
	got, err := b.Backend.Observe(ctx, q)
	close(b.entered)
	select {
	case <-b.release:
		return got, err
	case <-ctx.Done():
		return host.Result{}, ctx.Err()
	}
}

func TestHealthyHostEnsureAllowsAdminDuringNativeProof(t *testing.T) {
	f, rdb, _ := hostNetworkFixture(t)
	f.backend.clientPool["APPL_DB"] = rdb
	he, err := host.NewEngine(f.backend.hostJournalDir, f.native)
	if err != nil {
		t.Fatal(err)
	}
	q := hostRepairRequest()
	if got, err := he.Ensure(t.Context(), q, "first"); err != nil || !got.Ready() {
		t.Fatalf("adoption: %+v %v", got, err)
	}
	path := filepath.Join(f.backend.hostJournalDir, "host.json")
	before, _ := os.Stat(path)
	body, _ := os.ReadFile(path)
	barrier := &pausedHostProof{Backend: f.native, entered: make(chan struct{}), release: make(chan struct{})}
	he, err = host.NewEngine(f.backend.hostJournalDir, barrier)
	if err != nil {
		t.Fatal(err)
	}
	if err := rdb.HSet(t.Context(), "PORT|Ethernet0", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	f.backend.readSavedPortConfig = func() ([]byte, error) { return []byte(`{"PORT":{"Ethernet0":{"admin_status":"up"}}}`), nil }
	done := make(chan error, 1)
	go func() {
		got, err := he.Ensure(t.Context(), q, "repeat")
		if err == nil && !got.Ready() {
			err = host.ErrNative
		}
		done <- err
	}()
	<-barrier.entered
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	got, st := f.backend.SetInterfaceAdminStatus(ctx, &swtypes.Interface{Name: "Ethernet0", AdminStatus: swtypes.StatusUp})
	close(barrier.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if st != nil || got == nil || !got.AdminPersistenceVerified || ctx.Err() != nil {
		t.Fatalf("healthy Ensure blocked admin during native proof: %+v %+v", got, st)
	}
	after, _ := os.Stat(path)
	latest, _ := os.ReadFile(path)
	if !os.SameFile(before, after) || !bytes.Equal(body, latest) {
		t.Fatal("healthy native proof rewrote host ownership")
	}
}

type slowHostReader struct {
	host.Backend
	entered, release chan struct{}
}

// ObservationFence keeps the observation under the host record lock, so that
// the supervisor below waits for it.
func (*slowHostReader) ObservationFence(context.Context, host.Request) (string, error) {
	return "", host.ErrConflict
}

func TestHealthyHostEnsureRetainsForeignPendingAdmission(t *testing.T) {
	f, _, request := hostNetworkFixture(t)
	he, err := host.NewEngine(f.backend.hostJournalDir, f.native)
	if err != nil {
		t.Fatal(err)
	}
	q := hostRepairRequest()
	if got, err := he.Ensure(t.Context(), q, "first"); err != nil || !got.Ready() {
		t.Fatalf("adoption: %+v %v", got, err)
	}
	save := f.backend.saveConfig
	f.backend.saveConfig = func(context.Context) *swtypes.Status { return &swtypes.Status{Code: 500} }
	if _, st := f.backend.EnsureNetworkResource(t.Context(), request); st == nil {
		t.Fatal("network Pending not established")
	}
	f.backend.saveConfig = save
	if _, err := he.Ensure(t.Context(), q, "repeat"); !errors.Is(err, host.ErrConflict) {
		t.Fatalf("healthy host ignored foreign Pending: %v", err)
	}
}

func (b *slowHostReader) Observe(ctx context.Context, _ host.Request) (host.Result, error) {
	close(b.entered)
	select {
	case <-b.release:
		return host.Result{ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, GatewayVerified: true}, nil
	case <-ctx.Done():
		return host.Result{}, ctx.Err()
	}
}

type signaledWriterFence struct {
	*ArtifactWriterFence
	once    sync.Once
	entered chan struct{}
}

func (f *signaledWriterFence) WithMutation(ctx context.Context, fn func() error) error {
	return f.ArtifactWriterFence.WithMutation(ctx, func() error {
		f.once.Do(func() { close(f.entered) })
		return fn()
	})
}

func TestSlowHostGetSupervisorAllowsAdmin(t *testing.T) {
	for _, operation := range []string{"tick", "boot"} {
		t.Run(operation, func(t *testing.T) {
			f, rdb, _ := hostNetworkFixture(t)
			f.backend.clientPool["APPL_DB"] = rdb
			cfg := combinedFixture(t, f)
			reader := &slowHostReader{Backend: f.native, entered: make(chan struct{}), release: make(chan struct{})}
			he, err := host.NewEngine(cfg.JournalDir, reader)
			if err != nil {
				t.Fatal(err)
			}
			getDone := make(chan error, 1)
			go func() {
				_, err := he.Get(t.Context(), host.Request{Kind: "System", Owner: "host-owner", Target: "switch", Revision: "1", System: &host.System{NTP: &host.NTP{Servers: []string{"192.0.2.1"}}}}, "read")
				getDone <- err
			}()
			<-reader.entered
			defer func() {
				close(reader.release)
				if err := <-getDone; err != nil {
					t.Error(err)
				}
			}()
			fence := &signaledWriterFence{ArtifactWriterFence: &ArtifactWriterFence{backend: f.backend}, entered: make(chan struct{})}
			e, _, err := artifact.NewNativeEngine(f.dir, "/host/sonic-operator-artifacts", artifact.Policy{Baseline: "test"}, fence)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			supervisorDone := make(chan error, 1)
			go func() {
				if operation == "boot" {
					supervisorDone <- e.RestoreBoot()
				} else {
					supervisorDone <- e.Tick(time.Now())
				}
			}()
			defer func() { <-supervisorDone }()
			<-fence.entered
			if err := rdb.HSet(t.Context(), "PORT|Ethernet0", "admin_status", "up").Err(); err != nil {
				t.Fatal(err)
			}
			f.backend.readSavedPortConfig = func() ([]byte, error) { return []byte(`{"PORT":{"Ethernet0":{"admin_status":"up"}}}`), nil }
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			got, st := f.backend.SetInterfaceAdminStatus(ctx, &swtypes.Interface{Name: "Ethernet0", AdminStatus: swtypes.StatusUp})
			if st != nil || got == nil || !got.AdminPersistenceVerified || ctx.Err() != nil {
				t.Fatalf("supervisor waiting on host Get blocked admin: %+v %+v %v", got, st, ctx.Err())
			}
			if _, err := os.Stat(filepath.Join(cfg.JournalDir, "host.json")); !os.IsNotExist(err) {
				t.Fatal("read-only probe published host state")
			}
		})
	}
}

// The reader's own fence: a Get of an idle switch leaves the host record lock
// to the supervisor, whose tick neither waits nor fails the Get.
func TestHostGetLeavesRecordLockToSupervisor(t *testing.T) {
	f, rdb, _ := hostNetworkFixture(t)
	f.backend.clientPool["APPL_DB"] = rdb
	cfg := combinedFixture(t, f)
	reader := &pausedHostProof{Backend: f.native, entered: make(chan struct{}), release: make(chan struct{})}
	he, err := host.NewEngine(cfg.JournalDir, reader)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		got, err := he.Get(t.Context(), hostRepairRequest(), "read")
		if err == nil && !got.ConfigurationVerified {
			err = host.ErrNative
		}
		done <- err
	}()
	<-reader.entered
	e, _, err := artifact.NewNativeEngine(f.dir, "/host/sonic-operator-artifacts", artifact.Policy{Baseline: "test"}, &ArtifactWriterFence{backend: f.backend})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	tickErr := e.Tick(time.Now())
	close(reader.release)
	if tickErr != nil {
		t.Errorf("supervisor tick during a host Get: %v", tickErr)
	}
	// pausedHostProof panics on a second observation: the first was accepted.
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
