// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

// watchdogUnits installs what ZTP installs for the watchdog, and answers
// systemctl show from the returned properties.
func watchdogUnits(t *testing.T) (*watchdogSwitch, *Native, map[string]string) {
	t.Helper()
	w := newWatchdogSwitch(t)
	for _, dir := range []string{path.Dir(host.RecoveryServiceFile), path.Dir(host.RecoveryConfigFile)} {
		if err := os.MkdirAll(filepath.Join(w.root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w.write(host.RecoveryServiceFile, host.RecoveryServiceUnit(), 0o644)
	w.write(host.RecoveryTimerFile, host.RecoveryTimerUnit(), 0o644)
	cfg, err := host.EncodeFleetRecoveryConfig(host.FleetLayoutV2)
	if err != nil {
		t.Fatal(err)
	}
	w.write(host.RecoveryConfigFile, cfg, 0o600)
	p := map[string]string{
		"DropInPaths": "", "NeedDaemonReload": "no", "UnitFileState": "enabled", "Result": "success", "ExecMainStatus": "0",
		"ExecMainStartTimestampMonotonic": "100", "ExecMainExitTimestampMonotonic": "200",
	}
	n := &Native{Engine: w.e, Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		names, ok := strings.CutPrefix(args[1], "--property=")
		if name != "/usr/bin/systemctl" || len(args) != 3 || args[0] != "show" || !ok {
			return nil, fmt.Errorf("unexpected command %s %q", name, args)
		}
		unit := args[2]
		var out strings.Builder
		for name := range strings.SplitSeq(names, ",") {
			value, ok := p[name]
			switch {
			case ok:
			case name == "FragmentPath":
				value = path.Join(path.Dir(host.RecoveryServiceFile), unit)
			case name == "ActiveState" && unit == watchdogTimer:
				value = "active"
			case name == "ActiveState":
				value = "inactive"
			}
			if value != "missing" {
				fmt.Fprintf(&out, "%s=%s\n", name, value)
			}
		}
		return []byte(out.String()), nil
	}}
	return w, n, p
}

func TestCheckWatchdogUnits(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*watchdogSwitch, map[string]string)
		want   string
	}{
		"as installed":    {func(*watchdogSwitch, map[string]string) {}, ""},
		"service changed": {func(w *watchdogSwitch, _ map[string]string) { w.write(host.RecoveryServiceFile, []byte("x"), 0o644) }, "not the one of this release"},
		"timer changed":   {func(w *watchdogSwitch, _ map[string]string) { w.write(host.RecoveryTimerFile, []byte("x"), 0o644) }, "not the one of this release"},
		"config changed":  {func(w *watchdogSwitch, _ map[string]string) { w.write(host.RecoveryConfigFile, []byte("{}"), 0o600) }, "configuration"},
		"drop-in":         {func(_ *watchdogSwitch, p map[string]string) { p["DropInPaths"] = "/etc/x.conf" }, "drop-in"},
		"not reloaded":    {func(_ *watchdogSwitch, p map[string]string) { p["NeedDaemonReload"] = "yes" }, "daemon-reload"},
		"runtime unit":    {func(_ *watchdogSwitch, p map[string]string) { p["FragmentPath"] = "/run/x" }, "other settings"},
		"timer stopped":   {func(_ *watchdogSwitch, p map[string]string) { p["ActiveState"] = "inactive" }, "not enabled and active"},
		"timer disabled":  {func(_ *watchdogSwitch, p map[string]string) { p["UnitFileState"] = "disabled" }, "not enabled and active"},
		"no answer":       {func(_ *watchdogSwitch, p map[string]string) { p["DropInPaths"] = "missing" }, "does not report"},
	} {
		t.Run(name, func(t *testing.T) {
			w, n, p := watchdogUnits(t)
			tc.change(w, p)
			err := n.CheckUnits(t.Context())
			if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLastWatchdogPass(t *testing.T) {
	good := WatchdogPass{Started: 100, Finished: true, Good: true}
	for name, tc := range map[string]struct {
		change map[string]string
		want   WatchdogPass
		fails  bool
	}{
		"good":           {nil, good, false},
		"running":        {map[string]string{"ActiveState": "activating"}, WatchdogPass{Started: 100, Good: true}, false},
		"started again":  {map[string]string{"ExecMainStartTimestampMonotonic": "300"}, WatchdogPass{Started: 300, Good: true}, false},
		"never ran":      {map[string]string{"ExecMainStartTimestampMonotonic": "0", "ExecMainExitTimestampMonotonic": "0"}, WatchdogPass{Good: true}, false},
		"exit code":      {map[string]string{"ActiveState": "failed", "Result": "exit-code", "ExecMainStatus": "1"}, WatchdogPass{Started: 100, Finished: true}, false},
		"timeout":        {map[string]string{"ActiveState": "failed", "Result": "timeout"}, WatchdogPass{Started: 100, Finished: true}, false},
		"unusable times": {map[string]string{"ExecMainExitTimestampMonotonic": "n/a"}, WatchdogPass{}, true},
	} {
		_, n, p := watchdogUnits(t)
		for k, v := range tc.change {
			p[k] = v
		}
		if got, err := n.LastPass(t.Context()); got != tc.want || (err != nil) != tc.fails {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}

func TestRehearseRunsTheProgram(t *testing.T) {
	program := filepath.Join(t.TempDir(), "watchdog")
	n := &Native{}
	run := func(script string) error {
		if err := os.WriteFile(program, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
		return n.Rehearse(t.Context(), program, "/scratch")
	}
	if err := run(`[ "$1" = --rehearse=/scratch ] && [ -z "$HOME" ]`); err != nil {
		t.Fatal(err)
	}
	if err := run("echo first; echo the journal is damaged >&2; exit 1"); err == nil || err.Error() != "the journal is damaged" {
		t.Fatalf("%v", err)
	}
	if err := run("exit 1"); err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("%v", err)
	}
}
