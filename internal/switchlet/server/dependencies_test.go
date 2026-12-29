// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os/exec"
	"strings"
	"testing"
)

// The switchlet serves nothing to other machines: it has no gRPC.
func TestSwitchletHasNoGRPC(t *testing.T) {
	const module = "github.com/kubermatic-labs/sonic-operator/"
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	out, err := exec.CommandContext(t.Context(), goTool, "list", "-deps", module+"cmd/switchlet").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for pkg := range strings.FieldsSeq(string(out)) {
		if pkg == "google.golang.org/grpc" || strings.HasPrefix(pkg, "google.golang.org/grpc/") {
			t.Errorf("the switchlet depends on %s", pkg)
		}
	}
}
