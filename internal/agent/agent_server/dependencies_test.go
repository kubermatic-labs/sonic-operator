// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"os/exec"
	"strings"
	"testing"
)

// The agent serves nothing to other machines: it has no gRPC.
func TestAgentHasNoGRPC(t *testing.T) {
	const module = "github.com/kubermatic-labs/sonic-operator/"
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	out, err := exec.CommandContext(t.Context(), goTool, "list", "-deps", module+"cmd/agent").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for pkg := range strings.FieldsSeq(string(out)) {
		if pkg == "google.golang.org/grpc" || strings.HasPrefix(pkg, "google.golang.org/grpc/") {
			t.Errorf("the agent depends on %s", pkg)
		}
	}
}
