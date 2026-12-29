// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// foreignStateApplier is a switch whose journal holds a record that no
// switchlet wrote, and whose engine applied a generation of applied.
type foreignStateApplier struct {
	recordingApplier
	applied txn.Generation
}

func (a *foreignStateApplier) EngineStatus(context.Context) (txn.Status, error) {
	return txn.Status{Applied: &a.applied}, nil
}
func (a *foreignStateApplier) Claims(context.Context) ([]string, error) {
	return []string{swtypes.ClaimID("VRF", "7b1d-uid")}, nil
}

// A SwitchConfig that was deleted and created again is not applied over
// records that no switchlet wrote, whatever the switch applied before.
func TestSwitchConfigIsRefusedOnForeignRecords(t *testing.T) {
	e := newCommandEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: api.SwitchConfigSpec{SchemaVersion: 1}}
	if err := e.admin.Create(ctx, sc); err != nil {
		t.Fatal(err)
	}
	a := &foreignStateApplier{applied: txn.Generation{UID: "uid-of-the-deleted-switchconfig", Number: 1}}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	var got *api.SwitchConfig
	var c *metav1.Condition
	waitFor(t, "an answer to the SwitchConfig", func() bool {
		got = getSwitchConfig(t, e.admin)
		c = meta.FindStatusCondition(got.Status.Conditions, api.SwitchConfigConditionConfigured)
		return c != nil
	})
	if c.Status != metav1.ConditionFalse || c.Reason != ReasonForeignJournalRecords || !strings.Contains(c.Message, "VRF/7b1d-uid") || got.Status.AppliedGeneration != 0 {
		t.Fatalf("%+v, applied %d", c, got.Status.AppliedGeneration)
	}
	if n := len(a.deliveries()); n != 0 {
		t.Fatalf("%d generations were applied over foreign records", n)
	}
}
