// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"os/exec"
	"strings"
	"testing"
)

// The apply path that the switchlet uses does not depend on push delivery:
// neither on gRPC nor on the generated service, the gRPC server or the
// agent's client. Removing push delivery then removes only those.
func TestApplyPathDoesNotDependOnPushDelivery(t *testing.T) {
	const module = "github.com/kubermatic-labs/sonic-operator/"
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	out, err := exec.CommandContext(t.Context(), goTool, "list", "-deps", module+"internal/agent/agent_server", module+"internal/switchlet").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for pkg := range strings.FieldsSeq(string(out)) {
		for _, push := range []string{"google.golang.org/grpc", module + "pkg/agent/proto", module + "internal/agent/grpcserver", module + "internal/agent/hostproto", module + "internal/agent/agent_client"} {
			if pkg == push || strings.HasPrefix(pkg, push+"/") {
				t.Errorf("the apply path depends on %s", pkg)
			}
		}
	}
}
