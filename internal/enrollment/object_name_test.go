// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"context"
	"net/http"
	"strings"
	"testing"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func (f *fixture) record(t *testing.T, objects *api.SwitchObjectsStatus, enrolled int64) {
	t.Helper()
	sw := &api.Switch{}
	if err := f.raw.Get(t.Context(), client.ObjectKey{Name: f.sw.Name}, sw); err != nil {
		t.Fatal(err)
	}
	sw.Status.SwitchObjects, sw.Status.EnrolledProvisioningGeneration = objects, enrolled
	if err := f.raw.Status().Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	f.sw = sw
}

func (f *fixture) refused(t *testing.T, req *EnrollRequest, text string) {
	t.Helper()
	_, _, err := f.server.Redeem(context.Background(), req)
	if status(err) != http.StatusConflict || !strings.Contains(err.Error(), text) {
		t.Fatalf("got %d %v, want %d with %q", status(err), err, http.StatusConflict, text)
	}
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := f.c.List(t.Context(), csrs); err != nil || len(csrs.Items) != 0 {
		t.Fatalf("a refused enrollment created %d requests (%v)", len(csrs.Items), err)
	}
}

// A switchlet of an earlier release would look for its objects under the name
// of the switch. It is refused before the token is consumed, so that the
// switchlet the next ZTP run installs can still redeem it.
func TestSwitchletThatDoesNotKnowTheObjectNameIsRefused(t *testing.T) {
	f := newFixture(t)
	token, err := f.server.IssueToken(t.Context(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	req := f.request(t, token)
	req.ObjectName = ""
	f.refused(t, req, "run ZTP on the switch again")
	req.ObjectName = "leaf-1-g2"
	f.refused(t, req, "leaf-1-g3")
	req.ObjectName = "leaf-1-g3"
	if _, code, err := f.server.Redeem(t.Context(), req); err != nil || code != http.StatusCreated {
		t.Fatalf("the token was consumed by a refusal: %d %v", code, err)
	}
}

// A token v0.2.0-beta.1 issued belongs to a bootstrap that names no objects.
func TestTokenOfAnEarlierReleaseIsRefusedForNamedObjects(t *testing.T) {
	f := newFixture(t)
	token, err := f.server.IssueToken(t.Context(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{}
	if err := f.raw.Get(t.Context(), client.ObjectKey{Namespace: DefaultNamespace, Name: "leaf-1"}, secret); err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[keyObjectName]) != "leaf-1-g3" {
		t.Fatalf("the token is recorded for %q", secret.Data[keyObjectName])
	}
	delete(secret.Data, keyObjectName)
	if err := f.raw.Update(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	req := f.request(t, token)
	req.ObjectName = ""
	f.refused(t, req, "spec.enrollment.reopenWindow")
}

// A generation v0.2.0-beta.1 enrolled keeps the name of the switch in a reopened
// window, for its switchlet and for one of this release.
func TestReopenedWindowOfAnEarlierRelease(t *testing.T) {
	f := newFixture(t)
	f.record(t, &api.SwitchObjectsStatus{ProvisioningGeneration: 3, Name: "leaf-1"}, 3)
	token, err := f.server.IssueToken(t.Context(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	req := f.request(t, token)
	f.refused(t, req, "run ZTP on the switch again")
	req.ObjectName = ""
	if _, code, err := f.server.Redeem(t.Context(), req); err != nil || code != http.StatusCreated {
		t.Fatalf("%d %v", code, err)
	}
}

// Without the manager's record the bootstrap could name other objects than the
// ones the approver grants access to.
func TestNoTokenWithoutARecordedObjectName(t *testing.T) {
	f := newFixture(t)
	for _, r := range []*api.SwitchObjectsStatus{nil, {ProvisioningGeneration: 2, Name: "leaf-1-g2"}, {ProvisioningGeneration: 3, Name: "other-g3"}} {
		f.record(t, r, 0)
		if _, err := f.server.IssueToken(t.Context(), f.sw); status(err) != http.StatusServiceUnavailable {
			t.Fatalf("record %+v: %v", r, err)
		}
	}
}
