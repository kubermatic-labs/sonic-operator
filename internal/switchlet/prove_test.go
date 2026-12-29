// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// journalApplier has a transaction journal that cannot be read.
type journalApplier struct {
	nopApplier
	broken atomic.Bool
}

func (a *journalApplier) EngineStatus(context.Context) (txn.Status, error) {
	if a.broken.Load() {
		return txn.Status{}, errors.New("unknown journal version")
	}
	return txn.Status{}, nil
}

// A new version is proven by a report over a new connection, once it has read
// its SwitchConfig and the journal of the version before it.
func TestProve(t *testing.T) {
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), time.Now().Add(-time.Minute), time.Now().Add(time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	sc := &api.SwitchConfig{}
	sc.Name, sc.Namespace, sc.UID, sc.ResourceVersion = "leaf1", api.SwitchConfigNamespace, "uid", "1"
	fake := newFakeAPI(t, ca, sc)
	applier := &journalApplier{}
	// The heartbeat renews the Lease once and then not during the test.
	s, err := New(Config{Endpoint: fake.endpoint(), Credentials: creds, Name: "leaf1", Username: testUser, Applier: applier, Logf: t.Logf, RenewInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Prove(t.Context()); err == nil || !strings.Contains(err.Error(), "SwitchConfig was not read") {
		t.Fatalf("proven before the SwitchConfig was read: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	_, leaf := creds.Current()
	waitFor(t, "watch and heartbeat", func() bool {
		_, _, leases := fake.counts(leaf)
		return s.informer.HasSynced() && leases == 1
	})

	applier.broken.Store(true)
	if err := s.Prove(t.Context()); err == nil || !strings.Contains(err.Error(), "unknown journal version") {
		t.Fatalf("proven with an unreadable journal: %v", err)
	}
	applier.broken.Store(false)
	before := Dials()
	if err := s.Prove(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, leases := fake.counts(leaf); leases != 2 || Dials() != before+1 {
		t.Fatalf("no report over a new connection: %d Lease updates, %d new connections", leases, Dials()-before)
	}
	fake.reject(leaf)
	if err := s.Prove(t.Context()); err == nil {
		t.Fatal("proven although kube-apiserver refuses the certificate")
	}
}
