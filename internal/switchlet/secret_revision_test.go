// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// latchingApplier remembers the last applied generation, as the transaction
// engine does.
type latchingApplier struct{ recordingApplier }

func (a *latchingApplier) EngineStatus(context.Context) (txn.Status, error) {
	sent := a.deliveries()
	if len(sent) == 0 {
		return txn.Status{}, nil
	}
	last := sent[len(sent)-1]
	return txn.Status{Applied: &txn.Generation{UID: last.SwitchConfigUID, Number: last.Generation}}, nil
}

// spec.secretRevision alone is a new generation for kube-apiserver, and the
// switchlet applies it with the values its Secret holds then. The Secret
// alone changes nothing on the switch.
func TestSwitchletAppliesAChangedSecretWithTheNextRevision(t *testing.T) {
	e := newCommandEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Data: hostSecrets().Values}
	if err := e.admin.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	sc := hostSwitchConfig()
	sc.ObjectMeta = metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}
	sc.Spec.Management, sc.Spec.SecretRevision = nil, 1
	if err := e.admin.Create(ctx, sc); err != nil {
		t.Fatal(err)
	}
	a := &latchingApplier{}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	runCtx, stop := context.WithCancel(ctx)
	go func() { defer close(done); _ = s.Run(runCtx) }()
	defer func() { stop(); <-done }()

	wait := func(generation int64, value string) {
		t.Helper()
		for {
			if sent := a.deliveries(); len(sent) > 0 && sent[len(sent)-1].Generation == generation {
				if spec := string(sent[len(sent)-1].Entries[0].Network.Spec); !strings.Contains(spec, value) {
					t.Fatalf("generation %d was not sent with the current value of the Secret", generation)
				}
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("generation %d was not applied", generation)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	wait(1, "community-marker")

	secret.Data["snmp-community"] = []byte("community-rotated")
	if err := e.admin.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}
	s.poke()
	time.Sleep(300 * time.Millisecond)
	if n := len(a.deliveries()); n != 1 {
		t.Fatalf("%d deliveries after only the Secret changed", n)
	}

	got := getSwitchConfig(t, e.admin)
	got.Spec.SecretRevision = 2
	if err := e.admin.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got.Generation != 2 {
		t.Fatalf("generation %d after spec.secretRevision changed", got.Generation)
	}
	wait(2, "community-rotated")
}
