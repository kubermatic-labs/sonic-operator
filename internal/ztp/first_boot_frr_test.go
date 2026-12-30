// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"fmt"
	"strings"
	"testing"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// firstBootFRRHost is firstBootHost with frrMode Unified. Its bgp container
// reads the mode only when it starts, as SONiC's docker_init.sh does, so
// frrcfgd runs only if bgp.service started after the mode was set.
func firstBootFRRHost(t *testing.T) *ztpHost {
	h := firstBootHost(t)
	h.sw.Spec.BaseConfiguration = &networkingv1alpha1.BaseConfiguration{FRRMode: networkingv1alpha1.FRRModeUnified}
	h.write("bin/systemctl", h.read("bin/systemctl")+`
if [ "$*" = "restart bgp.service" ]; then cp `+h.path("live.json")+" "+h.path("bgp.json")+"; fi\n", 0o755)
	h.write("bin/docker", `#!/bin/sh
if grep -q '"frr_mgmt_framework_config": "true"' `+h.path("bgp.json")+`; then
  echo 'frrcfgd RUNNING pid 1'
else
  echo 'frrcfgd: ERROR (no such process)'
fi
`, 0o755)
	h.reboot()
	return h
}

// reboot loads the saved configuration, or without one the configuration
// that SONiC's ZTP makes (config-setup), and starts bgp with it.
func (h *ztpHost) reboot() {
	h.t.Helper()
	live := ztpLive
	if !h.missing(savedConfigDB) {
		live = h.read(savedConfigDB)
	}
	h.write("live.json", live, 0o644)
	h.write("bgp.json", live, 0o644)
}

func (h *ztpHost) wantUnified(where string) {
	h.t.Helper()
	for _, p := range []string{savedConfigDB, "live.json", "bgp.json"} {
		meta := h.tables(p)["DEVICE_METADATA"]["localhost"]
		if meta["frr_mgmt_framework_config"] != "true" || meta["docker_routing_config_mode"] != "unified" {
			h.t.Errorf("%s: %s is not in unified mode: %v", where, p, meta)
		}
	}
}

// interruptible makes the script name the steps that change the switch, and
// stops it with signal before step n (0: never).
func (h *ztpHost) interruptible(n int, signal string) {
	h.edit = func(script string) string {
		return strings.Replace(script, "set -euo pipefail\n", fmt.Sprintf(`set -euo pipefail
so_step=0
so_stop() {
  case "${BASH_SUBSHELL}:$1" in
  0:python3* | 0:config* | 0:sonic-db-cli*HSET* | 0:systemctl*bgp.service* | 0:systemctl*switchlet.service* | 0:sync)
    so_step=$((so_step + 1))
    echo "STEP: $1" | head -n 1 >&2
    if [ "${so_step}" = %d ]; then kill -%s $$; fi ;;
  esac
}
set -T
trap 'so_stop "${BASH_COMMAND}"' DEBUG
`, n, signal), 1)
	}
}

// The mode set at a first boot is in effect at once and after a reboot. A run
// that is stopped before any of its steps, by SIGTERM (a reboot, or ZTP is
// stopped) or without notice (power loss), leaves a switch on which the next
// run does the same, whether it follows at once or after a reboot. A run
// that had the time to clean up leaves no switchlet running.
func TestFirstBootSetsTheFRRModeWhereverItIsInterrupted(t *testing.T) {
	const install, stop = "restart sonic-operator-switchlet.service", "disable --now sonic-operator-switchlet.service"
	h := firstBootFRRHost(t)
	h.interruptible(0, "KILL")
	out, err := h.run()
	if err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	h.wantUnified("after the script")
	h.reboot()
	h.wantUnified("after a reboot")
	steps := strings.Count(out, "STEP: ")
	for _, want := range []string{"STEP: sonic-db-cli CONFIG_DB HSET 'DEVICE_METADATA|localhost'", "STEP: systemctl restart bgp.service", "STEP: systemctl restart sonic-operator-switchlet.service"} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %q in:\n%s", want, out)
		}
	}

	for _, signal := range []string{"KILL", "TERM"} {
		for step := 1; step <= steps; step++ {
			t.Run(fmt.Sprintf("%s/%d", signal, step), func(t *testing.T) {
				t.Parallel()
				h := firstBootFRRHost(t)
				h.interruptible(step, signal)
				out, err := h.run()
				at, _, _ := strings.Cut(out[strings.LastIndex(out, "STEP: ")+6:], "\n")
				if err == nil || strings.Count(out, "STEP: ") < step {
					t.Fatalf("not stopped, %v: %s", err, out)
				}
				if signal == "TERM" {
					h.noSavedConfiguration()
					if strings.LastIndex(h.calls(), install) > strings.LastIndex(h.calls(), stop) {
						t.Errorf("stopped before %q: the switchlet runs on a switch without a saved configuration", at)
					}
				}
				h.edit = nil
				if step%2 == 0 {
					h.reboot()
				}
				if out, err := h.run(); err != nil {
					t.Fatalf("the run after a stop before %q failed: %v: %s", at, err, out)
				}
				h.wantUnified("stopped before " + at)
				h.reboot()
				h.wantUnified("rebooted after a stop before " + at)
			})
		}
	}
}

// At every boot SONiC's db_migrator sets docker_routing_config_mode to what
// golden_config_db.json says, also if that is nothing: the mode would be lost.
func TestFRRModeRefusesAGoldenConfigThatResetsIt(t *testing.T) {
	const golden = "etc/sonic/golden_config_db.json"
	for name, tc := range map[string]struct {
		content string
		refused bool
	}{
		"another mode": {`{"DEVICE_METADATA":{"localhost":{"docker_routing_config_mode":"separated"}}}`, true},
		"no mode":      {`{"DEVICE_METADATA":{"localhost":{"type":"LeafRouter"}}}`, true},
		"unreadable":   {`{`, true},
		"same mode":    {`{"DEVICE_METADATA":{"localhost":{"docker_routing_config_mode":"unified"}}}`, false},
		"no metadata":  {`{"PORT":{}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := firstBootFRRHost(t)
			h.write(golden, tc.content, 0o644)
			out, err := h.run()
			if !tc.refused {
				if err != nil {
					t.Fatalf("script failed: %v: %s", err, out)
				}
				h.wantUnified("after the script")
				return
			}
			if err == nil || !strings.Contains(out, "golden_config_db.json") || !strings.Contains(out, "Nothing was changed") || strings.Contains(out, "Traceback") {
				t.Fatalf("error %v:\n%s", err, out)
			}
			h.noSavedConfiguration()
			if h.calls() != "" || h.read(golden) != tc.content {
				t.Errorf("the refused run changed something:\n%s", h.calls())
			}
		})
	}
}

// systemd refuses to start bgp.service too often (StartLimitBurst). The run
// says so, and the next one goes on.
func TestFirstBootReportsThatBGPDoesNotRestart(t *testing.T) {
	h := firstBootFRRHost(t)
	stub := h.read("bin/systemctl")
	h.write("bin/systemctl", strings.Replace(stub, "#!/bin/bash\n", "#!/bin/bash\n[ \"$*\" != 'restart bgp.service' ] || exit 1\n", 1), 0o755)
	out, err := h.run()
	if err == nil || !strings.Contains(out, "systemctl status bgp.service") {
		t.Fatalf("error %v:\n%s", err, out)
	}
	h.noSavedConfiguration()
	h.write("bin/systemctl", stub, 0o755)
	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	h.wantUnified("after the second run")
}
