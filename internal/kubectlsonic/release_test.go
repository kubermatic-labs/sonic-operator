// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// kubectl sonic release issues exactly the claims it is given, with a
// validity, and only with --yes; run does not issue it.
func TestReleaseCommand(t *testing.T) {
	c := fakeClient(t, leaf())
	try := func(args ...string) error {
		_, err := plugin(t.Context(), c, time.Now(), false, append(args, "--no-wait")...)
		return err
	}
	if err := try("release", "leaf", "BGP/a"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("without --yes: %v", err)
	}
	if err := try("release", "leaf", "--yes"); err == nil {
		t.Fatal("without a claim")
	}
	if err := try("release", "leaf", "BGP/*", "--yes"); !errors.Is(err, switchcommand.ErrInvalid) {
		t.Fatalf("wildcard: %v", err)
	}
	if err := try("run", "leaf", "ReleaseClaims"); err == nil || !strings.Contains(err.Error(), "kubectl sonic release") {
		t.Fatalf("run: %v", err)
	}
	if err := try("release", "leaf", "BGP/a", "VRF/b", "--yes"); err != nil {
		t.Fatal(err)
	}
	r := pending(t, c)
	if r.Command != api.SwitchCommandReleaseClaims || !slices.Equal(r.Claims, []string{"BGP/a", "VRF/b"}) || r.NotAfter == nil {
		t.Fatalf("request %+v", r)
	}
}
