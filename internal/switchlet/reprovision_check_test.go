// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// CheckSwitchConfig answers like the switchlet, but needs no Secret: the
// values it stands in for pass the agent's validation.
func TestCheckSwitchConfig(t *testing.T) {
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "uid-1", Generation: 1}, Spec: api.SwitchConfigSpec{
		SchemaVersion: 1,
		System: &api.SwitchConfigSystem{SNMP: &api.SwitchConfigSNMP{Location: "lab", CommunitySecretKey: "community", Users: []api.SwitchConfigSNMPUser{
			{Name: "monitor", SecurityLevel: "authPriv", AuthProtocol: "SHA", AuthPasswordSecretKey: "auth", PrivProtocol: "AES", PrivPasswordSecretKey: "priv"}}}},
	}}
	if err := CheckSwitchConfig(sc); err != nil {
		t.Fatalf("a SwitchConfig the switchlet applies: %v", err)
	}
	if _, err := Translate(sc, 0, nil); err == nil {
		t.Fatal("the test needs a SwitchConfig that refers to the Secret")
	}
	sc.Spec.Breakouts = []api.SwitchConfigBreakout{{Port: "Ethernet0", Mode: "4x25G", ChildAdminState: api.AdminStateUp}}
	sc.Spec.BGPPeers = []api.SwitchConfigBGPPeer{{Address: "192.0.2.1", RemoteASN: 65001, PasswordSecretKey: "peer"}}
	var unsupported *UnsupportedError
	if err := CheckSwitchConfig(sc); !errors.As(err, &unsupported) || !slices.Contains(unsupported.Parts, "breakouts") ||
		!slices.Contains(unsupported.Parts, "bgpPeers[default/192.0.2.1].passwordSecretKey") {
		t.Fatalf("unsupported: %v", err)
	}
}

// pushStateApplier is a switch that push delivery configured: its journal
// holds a push claim, and its engine applied a generation of applied.
type pushStateApplier struct {
	recordingApplier
	applied txn.Generation
}

func (a *pushStateApplier) EngineStatus(context.Context) (txn.Status, error) {
	return txn.Status{Applied: &a.applied}, nil
}
func (a *pushStateApplier) Claims(context.Context) ([]string, error) {
	return []string{agent.ClaimID("VRF", "7b1d-uid")}, nil
}

// A SwitchConfig that was deleted and created again makes the switchlet look
// for push records, whatever push delivery applied before.
// kubectl sonic reprovision finalizers takes that as its evidence.
func TestRecreatedSwitchConfigIsRefusedOnPushState(t *testing.T) {
	e := newCommandEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: api.SwitchConfigSpec{SchemaVersion: 1}}
	if err := e.admin.Create(ctx, sc); err != nil {
		t.Fatal(err)
	}
	a := &pushStateApplier{applied: txn.Generation{UID: "uid-of-the-deleted-switchconfig", Number: 1}}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	var got *api.SwitchConfig
	var c *metav1.Condition
	waitFor(t, "an answer to the SwitchConfig", func() bool {
		got = getSwitchConfig(t, e.admin)
		c = meta.FindStatusCondition(got.Status.Conditions, api.SwitchConfigConditionConfigured)
		return c != nil
	})
	if c.Status != metav1.ConditionFalse || c.Reason != ReasonPushDeliveryState || !strings.Contains(c.Message, "VRF/7b1d-uid") || got.Status.AppliedGeneration != 0 {
		t.Fatalf("%+v, applied %d", c, got.Status.AppliedGeneration)
	}
	if n := len(a.deliveries()); n != 0 {
		t.Fatalf("%d generations were applied over push state", n)
	}
}
