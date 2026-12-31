// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// keepingReleaser holds dropped claims, or fails.
type keepingReleaser struct {
	dropped []DroppedClaim
	err     error
	wanted  []string
	release func(context.Context) ([]DroppedClaim, error)
}

func (r *keepingReleaser) DroppedClaims(_ context.Context, wanted []string) ([]DroppedClaim, error) {
	r.wanted = wanted
	return r.dropped, r.err
}

func (r *keepingReleaser) ReleaseClaims(ctx context.Context, _ ClaimRelease) ([]DroppedClaim, error) {
	if r.release != nil {
		return r.release(ctx)
	}
	return nil, errors.New("not used")
}

// appliedApplier has applied one generation before this process started.
type appliedApplier struct {
	nopApplier
	gen *txn.Generation
}

func (a appliedApplier) EngineStatus(context.Context) (txn.Status, error) {
	return txn.Status{Applied: a.gen}, nil
}

// A restarted switchlet, which applies nothing, still reports what the
// switch kept; it does not take the report back while it cannot check, and
// does once the claims are gone.
func TestKeptConfigurationIsReportedAfterARestart(t *testing.T) {
	e := newCommandEnv(t)
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"},
		Spec: api.SwitchConfigSpec{SchemaVersion: 1, VRFs: []api.SwitchConfigVRF{{Name: "Vrf-red"}}}}
	if err := e.admin.Create(t.Context(), sc); err != nil {
		t.Fatal(err)
	}
	r := &keepingReleaser{dropped: []DroppedClaim{{Claim: "BGP/x", Keys: []string{"BGP_GLOBALS|default"}, Reason: "BGP configuration is not deleted by the switch"}}}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Releaser: r,
		Applier: appliedApplier{gen: &txn.Generation{UID: string(sc.UID), Number: sc.Generation}}, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	go s.informer.Run(t.Context().Done())
	sync := func() *metav1.Condition {
		t.Helper()
		want := getSwitchConfig(t, e.admin).ResourceVersion
		waitFor(t, "the watch", func() bool { c := s.current(); return c != nil && c.ResourceVersion == want })
		s.Sync(t.Context())
		return meta.FindStatusCondition(getSwitchConfig(t, e.admin).Status.Conditions, api.SwitchConfigConditionConfigured)
	}
	c := sync()
	if c.Status != metav1.ConditionFalse || c.Reason != ReasonDeleteBlocked || !strings.Contains(c.Message, "BGP/x (BGP_GLOBALS|default): BGP configuration is not deleted") {
		t.Fatalf("%+v", c)
	}
	if want := "VRF/" + OwnerID("VRF", "Vrf-red"); len(r.wanted) != 1 || r.wanted[0] != want {
		t.Fatalf("wanted %v, want only %s", r.wanted, want)
	}
	r.dropped, r.err = nil, errors.New("journal busy")
	if c = sync(); c.Reason != ReasonDeleteBlocked {
		t.Fatalf("taken back unchecked: %+v", c)
	}
	r.err = nil
	if c = sync(); c.Status != metav1.ConditionTrue || c.Reason != ReasonApplied {
		t.Fatalf("%+v", c)
	}
}

// The message names a bounded number of claims and keeps the command when it
// is cut.
func TestDeleteBlockedMessageIsBounded(t *testing.T) {
	var dropped []DroppedClaim
	for _, c := range strings.Split("abcdefg", "") {
		dropped = append(dropped, DroppedClaim{Claim: "BGP/" + c, Keys: []string{"k1", "k2", "k3", "k4", "k5"}, Reason: strings.Repeat("r", 1000)})
	}
	msg := deleteBlockedMessage("leaf", 7, dropped)
	if !strings.Contains(msg, "(k1, k2, k3 and 2 more)") || !strings.HasSuffix(msg, "; and 2 more") || strings.Contains(msg, "BGP/f") {
		t.Fatal(msg)
	}
	if !strings.Contains(truncate(msg, 2048), "kubectl sonic release leaf CLAIM... --yes") {
		t.Fatal("the command was cut")
	}
}

// A ReleaseClaims waits for no transaction: it is refused, and a switchlet
// without a releaser refuses it as not supported.
func TestReleaseClaimsRefusedDuringATransaction(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	claims := []string{"BGP/x"}
	// kube-apiserver refuses a release without claims, with a wildcard or
	// without a validity, and claims on another command.
	for _, r := range []api.SwitchCommandRequest{
		valid(api.SwitchCommandRequest{ID: "b1", Command: api.SwitchCommandReleaseClaims}),
		valid(api.SwitchCommandRequest{ID: "b2", Command: api.SwitchCommandReleaseClaims, Claims: []string{"BGP/*"}}),
		{ID: "b3", Command: api.SwitchCommandReleaseClaims, Claims: claims},
		valid(api.SwitchCommandRequest{ID: "b4", Command: api.SwitchCommandDiff, Claims: claims}),
	} {
		if err := e.issue(r); err == nil {
			t.Fatalf("kube-apiserver admitted %+v", r)
		}
	}
	for _, tc := range []struct {
		id      string
		applier Applier
		reason  string
	}{
		{"r1", inFlightApplier{entry: &txn.Entry{ID: "t1", Phase: txn.PhaseVerified}}, api.SwitchCommandReasonTransactionInFlight},
		{"r2", nopApplier{}, api.SwitchCommandReasonNotSupported},
	} {
		_, stop := e.startWith(&fakeCommander{}, tc.applier)
		if err := e.issue(valid(api.SwitchCommandRequest{ID: tc.id, Command: api.SwitchCommandReleaseClaims, Claims: claims})); err != nil {
			t.Fatal(err)
		}
		st := e.waitFor(tc.id)
		stop()
		if st.Phase != api.SwitchCommandRefused || st.Reason != tc.reason || strings.Contains(st.Message, "reboot") {
			t.Fatalf("%s: %+v", tc.id, st)
		}
	}
}

// What a failed write left is reported, also when the release took longer than
// its timeout: the claims may be released, or certainly are not.
func TestReleaseReportsItsOutcomeAfterATimeout(t *testing.T) {
	e, _ := claimEnv(t)
	for _, tt := range []struct {
		id     string
		err    error
		reason string
		again  int // reports of the SwitchConfig that the release asked for
	}{
		{"r1", fmt.Errorf("%w: released, not synced", switchcommand.ErrReleaseUncertain), api.SwitchCommandReasonCommandFailed, 1},
		{"r2", errors.New("this command released nothing"), api.SwitchCommandReasonTimeout, 0},
	} {
		releaser := &keepingReleaser{release: func(ctx context.Context) ([]DroppedClaim, error) {
			<-ctx.Done()
			return nil, tt.err
		}}
		var s *Switchlet
		st := e.runPrepared(getSwitchConfig(t, e.admin), func(c *Config) { c.Releaser = releaser }, func(sl *Switchlet) { s = sl },
			api.SwitchCommandRequest{ID: tt.id, Command: api.SwitchCommandReleaseClaims, TimeoutSeconds: 1, Claims: []string{"BGP/x"}})
		if st.Phase != api.SwitchCommandFailed || st.Reason != tt.reason || !strings.Contains(st.Message, tt.err.Error()) {
			t.Errorf("%s: %+v", tt.id, st)
		}
		// Only the command loop runs here, so a request stays in the channel.
		if got := len(s.wake); got != tt.again {
			t.Errorf("%s: asked %d times for a new report of the SwitchConfig, want %d", tt.id, got, tt.again)
		}
	}
}

// A claim whose records an earlier release dropped is released without
// CONFIG_DB keys, and the result says why.
func TestReleaseNamesClaimsWithoutRecords(t *testing.T) {
	e, _ := claimEnv(t)
	releaser := &keepingReleaser{release: func(context.Context) ([]DroppedClaim, error) {
		return []DroppedClaim{{Claim: "BGP/x", Keys: []string{}}, {Claim: "BGP/y", Keys: []string{"BGP_GLOBALS|default"}}}, nil
	}}
	st := e.runWith(getSwitchConfig(t, e.admin), func(c *Config) { c.Releaser = releaser },
		api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandReleaseClaims, Claims: []string{"BGP/x", "BGP/y"}})
	if st.Phase != api.SwitchCommandSucceeded || !strings.Contains(st.Message, "released 2 claims") || !strings.Contains(st.Message, "no CONFIG_DB keys on record any more for BGP/x: an earlier release") {
		t.Fatalf("%+v", st)
	}
}
