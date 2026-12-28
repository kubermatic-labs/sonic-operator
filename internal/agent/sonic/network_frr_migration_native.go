// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

type frrMigrationCommand int

const (
	frrMigrationRestart frrMigrationCommand = iota
	frrMigrationStartLimitProbe
)

// Fixed commands only. No spec field or DB content is ever interpolated.
func runFRRMigration(ctx context.Context, command frrMigrationCommand) ([]byte, error) {
	argv := frrMigrationArgv(command)
	if argv == nil {
		return nil, fmt.Errorf("unsupported FRR migration probe")
	}
	return runFRRMigrationArgv(ctx, command, argv)
}

// frrMigrationArgv is the fixed argv of command; nil when there is none.
func frrMigrationArgv(command frrMigrationCommand) []string {
	var argv []string
	switch command {
	case frrMigrationRestart:
		argv = []string{"systemctl", "restart", "bgp.service"}
	case frrMigrationStartLimitProbe:
		argv = []string{"systemctl", "show", "bgp.service", "-p", "Result", "-p", "StartLimitBurst", "-p", "StartLimitIntervalUSec", "-p", "StateChangeTimestampMonotonic"}
	}
	return argv
}

func runFRRMigrationArgv(ctx context.Context, command frrMigrationCommand, argv []string) ([]byte, error) {
	timeout := 8 * time.Second
	if command == frrMigrationRestart {
		timeout = 60 * time.Second
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var output []byte
	var err error
	if run, ok := ctx.Value(routingCommandRunnerKey{}).(routingCommandRunner); ok {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.WaitDelay = time.Second
		output, err = run(cmd)
	} else {
		// No program is started: systemctl goes through D-Bus.
		var stdout routingBoundedOutput
		err = runProgram(ctx, argv, &stdout)
		output = stdout.buffer.Bytes()
	}
	// Even fixture/execution errors may contain FRR passwords. Fixed errors only.
	if err != nil || ctx.Err() != nil || len(output) > 4<<20 {
		// A restart that systemd refused for bgp.service's start limit
		// says so, with when another start is allowed and what to do.
		if command == frrMigrationRestart && parent.Err() == nil {
			if limit := frrMigrationStartLimit(parent); limit != nil {
				return nil, limit
			}
		}
		return nil, frrMigrationCommandReason(command)
	}
	return output, nil
}

func frrMigrationDaemonReady(data []byte, unified bool) bool {
	if !frrMigrationSupervisorReport(data) {
		return false
	}
	states := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || states[f[0]] != "" {
			return false
		}
		states[f[0]] = f[1]
	}
	for _, daemon := range []string{"zebra", "bgpd", "staticd", "fpmsyncd"} {
		if states[daemon] != "RUNNING" {
			return false
		}
	}
	if unified {
		return states["frrcfgd"] == "RUNNING" && states["bgpcfgd"] == ""
	}
	return states["bgpcfgd"] == "RUNNING" && states["frrcfgd"] == ""
}

// supervisorctl status exits 3 for any non-RUNNING process, including SONiC's
// completed one-shot helpers. Accept only a fully parsed report with those
// specific EXITED helpers; required routing daemons are checked separately.
func frrMigrationSupervisorReport(data []byte) bool {
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || seen[fields[0]] {
			return false
		}
		seen[fields[0]] = true
		if fields[1] == "RUNNING" {
			continue
		}
		if fields[1] != "EXITED" {
			return false
		}
		switch fields[0] {
		case "dependent-startup", "zsocket", "vtysh_b":
		default:
			return false
		}
	}
	return len(seen) > 0
}
