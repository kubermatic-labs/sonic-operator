// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"os/exec"
	"strings"
	"testing"
)

// The engine reaches the switch only through Group: neither it, nor the suite
// for its drivers, nor their tests depend on anything but the standard library,
// also not through another package. So they cannot depend on SONiC or Redis.
func TestEngineDependsOnNoSwitchPackage(t *testing.T) {
	const engine = "github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	out, err := exec.CommandContext(t.Context(), goTool, "list", "-deps", "-test", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", engine+"/...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	found := false
	for line := range strings.Lines(string(out)) {
		// A package built for a test is listed as "path [path.test]".
		pkg, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case pkg == engine:
			found = true
		case pkg != "" && pkg != engine+".test" && !strings.HasPrefix(pkg, engine+"/"):
			t.Errorf("the transaction engine or its tests depend on %s; put what needs it into a driver (Group)", pkg)
		}
	}
	if !found {
		t.Fatalf("go list does not list the engine itself:\n%s", out)
	}
}
