// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func mlagSwitchConfig(mode api.SwitchConfigMLAGMode, checkID string) *api.SwitchConfig {
	return &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: api.SwitchConfigSpec{
		SchemaVersion: 1,
		VRFs:          []api.SwitchConfigVRF{{Name: "VrfRed"}},
		MLAG: &api.SwitchConfigMLAG{DomainID: 1, LocalAddress: "192.0.2.1", PeerAddress: "192.0.2.2", PeerLink: "PortChannel100", Members: []api.MLAGPortChannel{"PortChannel10"},
			KeepaliveInterval: 1, SessionTimeout: 30, PeerSwitch: "peer", Mode: mode, CheckID: checkID},
	}}
}

var mlagClaim = swtypes.ClaimID("MLAG", OwnerID("MLAG", "1"))

func TestTranslateMLAG(t *testing.T) {
	for _, mode := range []api.SwitchConfigMLAGMode{"", api.SwitchConfigMLAGCheckOnly} {
		sc := mlagSwitchConfig(mode, "id")
		sc.UID, sc.Generation = "sc", 1
		d, err := Translate(sc, 0, nil)
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if len(d.Entries) != 1 || d.Entries[0].Network.Kind != "VRF" {
			t.Fatalf("mode %q gives the entries %+v, want the VRF only", mode, d.Entries)
		}
		if slices.Contains(d.Ownership.Claims, mlagClaim) || !slices.Contains(d.Ownership.Claims, swtypes.KindClaim("MLAG")) {
			t.Fatalf("mode %q: claims %v; the section must not be owned, and MLAG on the switch must not count as dropped", mode, d.Ownership.Claims)
		}
		wanted, err := (&Switchlet{}).wantedClaims(t.Context(), sc)
		if err != nil || !slices.Contains(wanted, mlagClaim) {
			t.Fatalf("mode %q: wanted %v %v; MLAG applied before would be reported as kept", mode, wanted, err)
		}
	}

	sc := mlagSwitchConfig(api.SwitchConfigMLAGApply, "id")
	sc.UID, sc.Generation = "sc", 1
	d, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := d.Entries[len(d.Entries)-1]
	const want = `{"switchRef":{"name":"leaf"},"managementPolicy":"Manage","peerSwitchRef":{"name":"peer"},"domainID":1,"localAddress":"192.0.2.1","peerAddress":"192.0.2.2","peerLink":"PortChannel100","members":["PortChannel10"],"keepaliveInterval":1,"sessionTimeout":30}`
	var got, expected any
	_ = json.Unmarshal(e.Network.Spec, &got)
	_ = json.Unmarshal([]byte(want), &expected)
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(expected)
	if e.Source != "MLAG/1" || string(a) != string(b) {
		t.Fatalf("entry %s %s\nwant %s", e.Source, a, b)
	}
	if !slices.Contains(d.Ownership.Claims, mlagClaim) || slices.Contains(d.Ownership.Claims, swtypes.KindClaim("MLAG")) {
		t.Fatalf("claims %v", d.Ownership.Claims)
	}

	sc.Spec.MLAG.PeerSwitch = ""
	if _, err := Translate(sc, 0, nil); err == nil {
		t.Fatal("Apply without a peer switch must be refused before anything is sent")
	}
	sc.Spec.MLAG.Mode = "Later"
	var unsupported *UnsupportedError
	if _, err := Translate(sc, 0, nil); !errors.As(err, &unsupported) || !slices.Contains(unsupported.Parts, "mlag.mode") {
		t.Fatalf("an unknown mode must be refused: %v", err)
	}
}

// mlagApplier remembers the applied generation, as the engine does, and
// answers checks with check.
type mlagApplier struct {
	recordingApplier
	mu     sync.Mutex
	result MLAGCheck
	err    error
	checks int
}

func (a *mlagApplier) EngineStatus(context.Context) (txn.Status, error) {
	if d := a.deliveries(); len(d) > 0 {
		last := d[len(d)-1]
		return txn.Status{Applied: &txn.Generation{UID: last.SwitchConfigUID, Number: last.Generation}}, nil
	}
	return txn.Status{}, nil
}

func (a *mlagApplier) CheckMLAG(_ context.Context, r *swtypes.NetworkRequest) (MLAGCheck, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checks++
	if r.Kind != "MLAG" || r.OwnerID != OwnerID("MLAG", "1") || !strings.Contains(string(r.Spec), `"peerSwitchRef":{"name":"peer"}`) {
		return MLAGCheck{}, errors.New("unexpected request")
	}
	return a.result, a.err
}

func (a *mlagApplier) answer(c MLAGCheck, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.result, a.err = c, err
}

func (a *mlagApplier) count() int { a.mu.Lock(); defer a.mu.Unlock(); return a.checks }

// The check is reported on its own: the generation is applied whatever it
// says, reports are refreshed only while an eligible section waits, and
// everything ends with the release.
func TestSwitchletChecksMLAG(t *testing.T) {
	e := newCommandEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := e.admin.Create(ctx, mlagSwitchConfig(api.SwitchConfigMLAGCheckOnly, "id-1")); err != nil {
		t.Fatal(err)
	}
	a := &mlagApplier{result: MLAGCheck{Reason: api.SwitchConfigMLAGReasonConsumer, Message: "no iccpd"}}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a, MLAGChecker: a,
		MLAGCheckInterval: 200 * time.Millisecond, MLAGRefreshInterval: 2 * time.Second,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	defer func() { cancel(); <-done }()

	get := func() *api.SwitchConfig { return getSwitchConfig(t, e.admin) }
	reported := func(reason string) func() bool {
		return func() bool { m := get().Status.MLAG; return m != nil && m.Reason == reason }
	}
	// quiet returns whether nothing is written for d.
	quiet := func(d time.Duration) bool {
		before := get().ResourceVersion
		time.Sleep(d)
		return get().ResourceVersion == before
	}
	applied := func() bool {
		sc := get()
		c := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		return sc.Status.AppliedGeneration == sc.Generation && c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == sc.Generation
	}

	waitFor(t, "the ineligible check is reported", reported(api.SwitchConfigMLAGReasonConsumer))
	waitFor(t, "the generation is applied all the same", applied)
	sc := get()
	if m := sc.Status.MLAG; m.Eligible || m.CheckID != "id-1" || m.Message != "no iccpd" {
		t.Fatalf("report %+v", m)
	}
	if sc.Status.FailedGeneration != 0 || !slices.Contains(sc.Status.Driver.Capabilities, "mlag") {
		t.Fatalf("status %+v", sc.Status)
	}
	n := a.count()
	if !quiet(3 * time.Second) {
		t.Fatal("an unchanged ineligible check is written again")
	}
	if a.count() <= n {
		t.Fatal("an ineligible section must be checked again")
	}

	a.answer(MLAGCheck{}, errors.New("the switch is busy"))
	waitFor(t, "a check that cannot run is reported", reported(api.SwitchConfigMLAGReasonCheckFailed))

	a.answer(MLAGCheck{Reason: api.SwitchConfigMLAGReasonEligible, Message: "ok"}, nil)
	waitFor(t, "the section is eligible", reported(api.SwitchConfigMLAGReasonEligible))
	first := get().Status.MLAG
	if !first.Eligible {
		t.Fatalf("report %+v", first)
	}
	waitFor(t, "the eligible report is refreshed", func() bool { return get().Status.MLAG.CheckedAt.After(first.CheckedAt.Time) })
	if d := get().Status.MLAG.CheckedAt.Sub(first.CheckedAt.Time); d < time.Second {
		t.Fatalf("refreshed after %s", d)
	}

	// The release: a new generation with the same checkID.
	release := get()
	release.Spec.MLAG.Mode = api.SwitchConfigMLAGApply
	if err := e.admin.Update(ctx, release); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the release is applied", applied)
	sent := a.deliveries()
	if last := sent[len(sent)-1]; last.Entries[len(last.Entries)-1].Source != "MLAG/1" {
		t.Fatalf("sent %+v", last.Entries)
	}
	time.Sleep(500 * time.Millisecond)
	n = a.count()
	if !quiet(3*time.Second) || a.count() != n {
		t.Fatal("checks or reports go on after the release")
	}
	if get().Status.MLAG == nil {
		t.Fatal("the report must stay as it was at the release")
	}

	// A changed pair is checked at once under its own ID.
	again := get()
	again.Spec.MLAG.Mode, again.Spec.MLAG.CheckID = api.SwitchConfigMLAGCheckOnly, "id-2"
	if err := e.admin.Update(ctx, again); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the changed pair is reported", func() bool { return get().Status.MLAG.CheckID == "id-2" })

	// Without a section the report goes, and nothing else of the status.
	gone := &api.SwitchConfig{}
	if err := e.admin.Get(ctx, client.ObjectKeyFromObject(again), gone); err != nil {
		t.Fatal(err)
	}
	gone.Spec.MLAG = nil
	if err := e.admin.Update(ctx, gone); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the report is removed", func() bool { return get().Status.MLAG == nil })
	waitFor(t, "the generation is applied", applied)
}

// Without the fields of a check there is nothing to report on.
func TestSwitchletDoesNotCheckASectionWithoutCheckID(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), mlagSwitchConfig("", "")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	a := &mlagApplier{}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a, MLAGChecker: a,
		MLAGCheckInterval: 100 * time.Millisecond, MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the generation is applied", func() bool { sc := getSwitchConfig(t, e.admin); return sc.Status.AppliedGeneration == sc.Generation })
	time.Sleep(time.Second)
	if sc := getSwitchConfig(t, e.admin); sc.Status.MLAG != nil || a.count() != 0 {
		t.Fatalf("%d checks, report %+v", a.count(), sc.Status.MLAG)
	}
	if d := a.deliveries()[0]; len(d.Entries) != 1 {
		t.Fatalf("a missing mode must write nothing: %+v", d.Entries)
	}
}
