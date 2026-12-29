// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

const restartTestRun = "SONIC_TEST_RESTART_RUN"

// The switchlet starts again for new object names without ending its process:
// systemd, and the ZTP script that asks it, see a service that stays up.
func TestNewObjectNamesRestartInPlace(t *testing.T) {
	switch os.Getenv(restartTestRun) {
	case "first":
		if err := os.Setenv(restartTestRun, "second"); err != nil {
			t.Fatal(err)
		}
		stopped(fmt.Errorf("run: %w", switchlet.ErrObjectsRenamed))
	case "second":
		fmt.Printf("restarted pid=%d args=%s\n", os.Getpid(), strings.Join(os.Args[1:], " "))
		os.Exit(0)
	}
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc/self/exe")
	}
	arg := "-test.run=^TestNewObjectNamesRestartInPlace$"
	cmd := exec.Command(os.Args[0], arg)
	cmd.Env = append(os.Environ(), restartTestRun+"=first")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the process ended instead of starting again: %v\n%s", err, out)
	}
	if want := fmt.Sprintf("restarted pid=%d args=%s\n", cmd.Process.Pid, arg); !strings.Contains(string(out), want) {
		t.Fatalf("got %s, want %s", out, want)
	}
}
