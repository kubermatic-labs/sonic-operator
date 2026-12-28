// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

const (
	testSaved    = "etc/sonic/config_db.json"
	testPlatform = "device/platform.json"

	// Two 4-lane ports in their default mode, as sonic-cfggen renders them.
	breakoutConfig = `{"DEVICE_METADATA":{"localhost":{"hostname":"sonic"}},
"BREAKOUT_CFG":{"Ethernet0":{"brkout_mode":"1x100G"},"Ethernet4":{"brkout_mode":"1x100G"}},
"PORT":{"Ethernet0":{"alias":"etp1","lanes":"0,1,2,3","speed":"100000","index":"1","subport":"0","admin_status":"up","mtu":"9100"},
"Ethernet4":{"alias":"etp2","lanes":"4,5,6,7","speed":"100000","index":"2","subport":"0","admin_status":"up","mtu":"9100"}}}`

	// What the script needs of SONiC's portconfig and device_info.
	portconfigStub = `import json
def get_child_ports(interface, mode, platform_json_file):
    port = json.load(open(platform_json_file))["interfaces"][interface]
    lanes, index = port["lanes"].split(","), port["index"].split(",")
    aliases = port["breakout_modes"][mode]
    count, speed = mode.split("x")
    n, base = int(count), int(interface[len("Ethernet"):])
    per = len(lanes) // n
    return {"Ethernet%d" % (base + i * per): {"alias": aliases[i], "lanes": ",".join(lanes[i * per:(i + 1) * per]),
            "speed": str(int(speed[:-1]) * 1000), "index": index[i * per], "subport": str(i + 1 if n > 1 else 0)} for i in range(n)}
`
	// config interface breakout: deletes the old ports, then adds the new
	// ones. The file "cli" makes it fail; it asks one question.
	configCLIStub = `#!/usr/bin/env python3
import json, os, sys
root = "ROOT/"
open(root + "calls", "a").write("config " + " ".join(sys.argv[1:]) + "\n")
if sys.argv[1:3] != ["interface", "breakout"]:
    sys.exit(0)
how = open(root + "cli").read() if os.path.exists(root + "cli") else ""
if how == "refuses":
    sys.exit("Dependencies Exist. No further action will be taken")
if sys.stdin.readline() != "y\n":
    sys.exit("Aborted!")
from portconfig import get_child_ports
parent, mode = sys.argv[3:5]
db = json.load(open(root + "live.json"))
def write():
    json.dump(db, open(root + "live.json", "w"))
for n in get_child_ports(parent, db["BREAKOUT_CFG"][parent]["brkout_mode"], root + "device/platform.json"):
    del db["PORT"][n]
    os.rmdir(root + "net/" + n)
write()
if how == "dies" or how == "dies on " + parent:
    sys.exit("[ERROR] Port breakout Failed!!! Opting Out")
for n, row in get_child_ports(parent, mode, root + "device/platform.json").items():
    db["PORT"][n] = row
    if how != "no netdev":
        os.mkdir(root + "net/" + n)
db["BREAKOUT_CFG"][parent]["brkout_mode"] = mode
if how == "changes more":
    del db["PORT"]["Ethernet4"]["mtu"]
if how == "other lanes":
    db["PORT"]["Ethernet1"]["lanes"] = "9"
write()
open("new_port_config.json", "w").write("{}")
`
	breakoutDBStub = `#!/bin/bash
if [ "$1" = CONFIG_DB ]; then exec ROOT/bin/sonic-db-cli-config "$@"; fi
port="${4:-$3}"
port="${port#PORT_TABLE?}"
if python3 -c 'import json, sys; sys.exit(sys.argv[2] not in json.load(open(sys.argv[1]))["PORT"])' ROOT/live.json "$port"; then
  if [ "$2" = HGET ]; then [ -e ROOT/no-oid ] || echo oid:0x1; else echo 1; fi
else
  [ "$2" = HGET ] || echo 0
fi
`
)

// breakoutHost is a switch with platform files on which Ethernet0 is to be
// split. It is delivered by push, so the script installs nothing.
func breakoutHost(t *testing.T) *ztpHost {
	h := newZTPHost(t)
	h.sw.Spec.ConfigDelivery = networkingv1alpha1.ConfigDeliveryPush
	h.sw.Spec.BaseConfiguration = &networkingv1alpha1.BaseConfiguration{Breakouts: []networkingv1alpha1.BaseBreakout{{Port: "Ethernet0", Mode: "4x25G"}}}
	h.write(testSaved, breakoutConfig, 0o644)
	h.write("live.json", breakoutConfig, 0o644)
	h.write(testPlatform, `{"interfaces":{
"Ethernet0":{"index":"1,1,1,1","lanes":"0,1,2,3","breakout_modes":{"1x100G":["etp1"],"2x50G":["etp1a","etp1b"],"4x25G":["etp1a","etp1b","etp1c","etp1d"]}},
"Ethernet4":{"index":"2,2,2,2","lanes":"4,5,6,7","breakout_modes":{"1x100G":["etp2"],"2x50G":["etp2a","etp2b"]}}}}`, 0o644)
	h.write("device/hwsku.json", `{"interfaces":{"Ethernet0":{"default_brkout_mode":"1x100G"},"Ethernet4":{"default_brkout_mode":"1x100G"}}}`, 0o644)
	h.write("py/portconfig.py", portconfigStub, 0o644)
	h.write("py/sonic_py_common/__init__.py", "", 0o644)
	h.write("py/sonic_py_common/device_info.py", strings.ReplaceAll(`import os
def get_path_to_port_config_file():
    return "ROOT/device/platform.json" if os.path.exists("ROOT/device/hwsku.json") else "ROOT/device/port_config.ini"
def get_paths_to_platform_and_hwsku_dirs():
    return "ROOT/device", "ROOT/device"
`, "ROOT", h.root), 0o644)
	t.Setenv("PYTHONPATH", h.path("py"))
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	for _, port := range []string{"Ethernet0", "Ethernet4"} {
		if err := os.MkdirAll(h.path("net/"+port), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.write("bin/sonic-db-cli-config", h.read("bin/sonic-db-cli"), 0o755)
	h.write("bin/sonic-db-cli", strings.ReplaceAll(breakoutDBStub, "ROOT", h.root), 0o755)
	h.write("bin/config", strings.ReplaceAll(configCLIStub, "ROOT", h.root), 0o755)
	h.write("bin/ip", "#!/bin/sh\ncat "+h.path("address")+" 2>/dev/null || true\n", 0o755)
	systemctl := h.read("bin/systemctl")
	h.write("bin/systemctl", strings.Replace(systemctl, "#!/bin/bash\n", "#!/bin/bash\nif [ \"$*\" = \"is-active --quiet sonic-operator-agent.service\" ]; then test -e "+h.path(testUnitPath)+"; exit; fi\n", 1), 0o755)
	h.edit = func(script string) string {
		script = strings.ReplaceAll(script, `"/sys/class/net/"`, `"`+h.path("net")+`/"`)
		return strings.Replace(script, "WAIT = 90 ", "WAIT = 0 ", 1)
	}
	return h
}

func (h *ztpHost) config(p string) map[string]map[string]map[string]any {
	h.t.Helper()
	var db map[string]map[string]map[string]any
	if err := json.Unmarshal([]byte(h.read(p)), &db); err != nil {
		h.t.Fatal(err)
	}
	return db
}

// wantSplit checks that p holds Ethernet0 as 4x25G and Ethernet4 as it was.
func (h *ztpHost) wantSplit(p string) {
	h.t.Helper()
	db := h.config(p)
	if len(db["PORT"]) != 5 || db["BREAKOUT_CFG"]["Ethernet0"]["brkout_mode"] != "4x25G" ||
		!reflect.DeepEqual(db["PORT"]["Ethernet0"], map[string]any{"alias": "etp1a", "lanes": "0", "speed": "25000", "index": "1", "subport": "1"}) ||
		db["PORT"]["Ethernet3"]["lanes"] != "3" || db["PORT"]["Ethernet4"]["mtu"] != "9100" {
		h.t.Errorf("%s: %s", p, h.read(p))
	}
}

func (h *ztpHost) breakoutCalls() int { return strings.Count(h.calls(), "config interface breakout") }

// The ports are split before the hostname is set and saved in one write with
// it; a second run changes nothing, whatever the ports carry by then.
func TestGeneratedScriptBreaksOutPorts(t *testing.T) {
	h := breakoutHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	h.wantSplit("live.json")
	h.wantSplit(testSaved)
	if h.config(testSaved)["DEVICE_METADATA"]["localhost"]["hostname"] != "leaf-1" {
		t.Error("the hostname is not saved")
	}
	calls := h.calls()
	at := strings.Index(calls, "config interface breakout Ethernet0 4x25G -y")
	if at < 0 || at > strings.Index(calls, "config hostname") {
		t.Errorf("the breakout is missing or not first:\n%s", calls)
	}

	for _, p := range []string{"live.json", testSaved} {
		h.write(p, strings.Replace(h.read(p), `"PORT"`, `"INTERFACE": {"Ethernet1|192.0.2.1/31": {}}, "PORT"`, 1), 0o644)
	}
	h.write(testTxnDir+"/journal.json", `{"version":1}`, 0o600)
	saved, live := h.read(testSaved), h.read("live.json")
	before, _ := os.Stat(h.path(testSaved))
	if out, err := h.run(); err != nil {
		t.Fatalf("second run failed: %v: %s", err, out)
	}
	after, _ := os.Stat(h.path(testSaved))
	if h.breakoutCalls() != 1 || h.read(testSaved) != saved || h.read("live.json") != live || !os.SameFile(before, after) {
		t.Errorf("the second run changed something:\n%s", h.calls())
	}
}

// Together with the FRR mode and the installation of the switchlet: the
// ports come first, then the mode, then the switchlet.
func TestGeneratedScriptOrdersTheBaseConfiguration(t *testing.T) {
	h := breakoutHost(t)
	h.sw.Spec.ConfigDelivery = networkingv1alpha1.ConfigDeliverySwitchlet
	h.sw.Spec.BaseConfiguration.FRRMode = networkingv1alpha1.FRRModeUnified
	h.sw.Spec.BaseConfiguration.Breakouts = append(h.sw.Spec.BaseConfiguration.Breakouts, networkingv1alpha1.BaseBreakout{Port: "Ethernet4", Mode: "2x50G"})
	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	db := h.config(testSaved)
	if len(db["PORT"]) != 6 || db["DEVICE_METADATA"]["localhost"]["docker_routing_config_mode"] != "unified" || !reflect.DeepEqual(db["PORT"], h.config("live.json")["PORT"]) {
		t.Errorf("saved: %s", h.read(testSaved))
	}
	last := -1
	for _, c := range []string{"config interface breakout Ethernet0", "config interface breakout Ethernet4", "config hostname",
		"systemctl restart bgp.service", "systemctl restart sonic-operator-agent.service"} {
		at := strings.Index(h.calls(), c)
		if at <= last {
			t.Fatalf("%q is missing or out of order:\n%s", c, h.calls())
		}
		last = at
	}
	if out, err := h.run(); err != nil || h.breakoutCalls() != 2 {
		t.Fatalf("second run: %v: %s\n%s", err, out, h.calls())
	}
}

// A refusal changes nothing, the hostname included.
func TestGeneratedScriptRefusesBreakouts(t *testing.T) {
	with := func(p, old, content string) func(*ztpHost) {
		return func(h *ztpHost) {
			changed := strings.Replace(h.read(p), old, content, 1)
			if changed == h.read(p) {
				h.t.Fatalf("%s has no %s", p, old)
			}
			h.write(p, changed, 0o644)
		}
	}
	routed := func(p string) func(*ztpHost) {
		return with(p, `"PORT"`, `"INTERFACE":{"Ethernet0|192.0.2.1/31":{}},"PORT"`)
	}
	mode := func(port, mode string) func(*ztpHost) {
		return func(h *ztpHost) {
			h.sw.Spec.BaseConfiguration.Breakouts = []networkingv1alpha1.BaseBreakout{{Port: port, Mode: mode}}
		}
	}
	for name, tc := range map[string]struct {
		prepare func(*ztpHost)
		want    string
	}{
		"unsupported mode":  {mode("Ethernet0", "8x10G"), "has no breakout mode 8x10G for Ethernet0; it has 1x100G, 2x50G, 4x25G"},
		"not a parent":      {mode("Ethernet1", "4x25G"), "Ethernet1 is not a parent port"},
		"no platform files": {func(h *ztpHost) { _ = os.Remove(h.path("device/hwsku.json")) }, "SONiC offers no breakout"},
		"broken platform":   {func(h *ztpHost) { h.write(testPlatform, "{", 0o644) }, "cannot read"},
		"running IP":        {routed("live.json"), "the running configuration already configures ports the breakout of Ethernet0 deletes or creates (INTERFACE|Ethernet0|192.0.2.1/31)"},
		"saved IP":          {routed(testSaved), "the saved configuration already configures ports"},
		"child in a VLAN":   {with("live.json", `"PORT"`, `"VLAN_MEMBER":{"Vlan10|Ethernet2":{"tagging_mode":"untagged"}},"PORT"`), "(VLAN_MEMBER|Vlan10|Ethernet2)"},
		"sub-interface":     {with("live.json", `"PORT"`, `"VLAN_SUB_INTERFACE":{"Eth0.10":{}},"PORT"`), "(VLAN_SUB_INTERFACE|Eth0.10)"},
		"ACL by list":       {with("live.json", `"PORT"`, `"ACL_TABLE":{"A":{"ports":["Ethernet4","Ethernet0"]}},"PORT"`), "(ACL_TABLE|A)"},
		"ACL on all ports":  {with("live.json", `"PORT"`, `"ACL_TABLE":{"A":{"ports":["all"]}},"PORT"`), "(ACL_TABLE|A)"},
		"described port":    {with(testSaved, `"mtu":"9100"`, `"mtu":"9100","description":"uplink"`), "(PORT|Ethernet0 description=uplink)"},
		"changed MTU":       {with("live.json", `"mtu":"9100"`, `"mtu":"9216"`), "(PORT|Ethernet0 mtu=9216)"},
		"no BREAKOUT_CFG":   {with("live.json", `"Ethernet0":{"brkout_mode":"1x100G"},`, ""), "has no BREAKOUT_CFG|Ethernet0"},
		"interrupted ports": {with("live.json", `"lanes":"0,1,2,3"`, `"lanes":"0"`), "if an earlier breakout was interrupted, reboot"},
		"other saved mode":  {with(testSaved, `"PORT":{"Ethernet0":{"alias":"etp1","lanes":"0,1,2,3"`, `"PORT":{"Ethernet2":{"lanes":"2,3"},"Ethernet0":{"alias":"etp1","lanes":"0,1"`), "the ports of Ethernet0 in the saved configuration"},
		"no saved file":     {func(h *ztpHost) { h.write(testSaved, "[]", 0o644) }, "is not a saved configuration"},
		"unreadable state":  {func(h *ztpHost) { h.write("live.json", "not json", 0o644) }, "cannot read the running configuration"},
		"ran a switchlet":   {func(h *ztpHost) { h.write(testTxnDir+"/journal.json", `{"version":1}`, 0o600) }, "applied only at first boot"},
		"switchlet runs":    {func(h *ztpHost) { h.write(testUnitPath, "", 0o600) }, "sonic-operator-agent.service runs"},
		"port not up yet":   {func(h *ztpHost) { h.write("no-oid", "", 0o600) }, "orchagent has not created Ethernet0"},
		"port carries ZTP": {func(h *ztpHost) {
			h.write("address", "5: Ethernet0    inet 192.0.2.5/24 scope global Ethernet0", 0o600)
		}, "Ethernet0 has an address (inet 192.0.2.5/24)"},
		"second port refused": {func(h *ztpHost) {
			h.sw.Spec.BaseConfiguration.Breakouts = append(h.sw.Spec.BaseConfiguration.Breakouts, networkingv1alpha1.BaseBreakout{Port: "Ethernet4", Mode: "4x25G"})
		}, "has no breakout mode 4x25G for Ethernet4"},
	} {
		t.Run(name, func(t *testing.T) {
			h := breakoutHost(t)
			tc.prepare(h)
			saved, live := h.read(testSaved), h.read("live.json")
			out, err := h.run()
			if err == nil || !strings.Contains(out, tc.want) || !strings.Contains(out, "This run changed nothing") || strings.Contains(out, "Traceback") {
				t.Fatalf("error %v, want %q:\n%s", err, tc.want, out)
			}
			if h.read(testSaved) != saved || h.read("live.json") != live || h.calls() != "" {
				t.Errorf("the refused run changed something:\n%s", h.calls())
			}
		})
	}
}

// A breakout that fails is reported and never saved, not even the part of it
// that worked, and the script goes no further.
func TestGeneratedScriptReportsAFailedBreakout(t *testing.T) {
	const reboot = "Reboot the switch to return to the previous ports"
	for how, want := range map[string][]string{
		"refuses":           {"Dependencies Exist", "failed (exit status 1)", "This run changed nothing"},
		"dies":              {"Opting Out", "failed (exit status 1)", "changed for Ethernet0, but nothing is saved", reboot},
		"dies on Ethernet4": {"changed for Ethernet0, Ethernet4, but nothing is saved", reboot},
		"changes more":      {"also changed PORT|Ethernet4", reboot},
		"other lanes":       {"does not hold the ports of mode 4x25G (PORT|Ethernet1 lanes)", reboot},
		"no netdev":         {"Ethernet1 has no kernel interface", "systemctl restart swss"},
	} {
		t.Run(how, func(t *testing.T) {
			h := breakoutHost(t)
			if how == "dies on Ethernet4" {
				h.sw.Spec.BaseConfiguration.Breakouts = append(h.sw.Spec.BaseConfiguration.Breakouts, networkingv1alpha1.BaseBreakout{Port: "Ethernet4", Mode: "2x50G"})
			}
			h.write("cli", how, 0o600)
			saved := h.read(testSaved)
			out, err := h.run()
			if err == nil || strings.Contains(out, "Traceback") {
				t.Fatalf("error %v:\n%s", err, out)
			}
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			if h.read(testSaved) != saved || strings.Contains(h.calls(), "config hostname") || !h.missing(testBootstrap) {
				t.Errorf("the script went on after the failure:\n%s", h.calls())
			}
			if how != "dies" {
				return
			}
			// Half-changed ports are not touched again; after the reboot,
			// which loads the saved configuration, the script works.
			live, calls := h.read("live.json"), h.breakoutCalls()
			if out, err := h.run(); err == nil || !strings.Contains(out, "reboot the switch to return to the saved ports") || h.read("live.json") != live || h.breakoutCalls() != calls {
				t.Fatalf("run on half-changed ports: %v:\n%s", err, out)
			}
			h.write("live.json", saved, 0o644)
			_ = os.Remove(h.path("cli"))
			if err := os.Mkdir(h.path("net/Ethernet0"), 0o755); err != nil {
				t.Fatal(err)
			}
			if out, err := h.run(); err != nil {
				t.Fatalf("run after the reboot: %v:\n%s", err, out)
			}
			h.wantSplit(testSaved)
		})
	}
}

// A run that stopped between the breakout and the save is finished by the
// next one, once the ports work.
func TestGeneratedScriptFinishesAnUnsavedBreakout(t *testing.T) {
	h := breakoutHost(t)
	h.write("cli", "no netdev", 0o600)
	if out, err := h.run(); err == nil {
		t.Fatalf("a port without an interface was accepted: %s", out)
	}
	saved := h.read(testSaved)
	if out, err := h.run(); err == nil || h.read(testSaved) != saved {
		t.Fatalf("saved without working ports: %v: %s", err, out)
	}
	for _, port := range []string{"Ethernet0", "Ethernet1", "Ethernet2", "Ethernet3"} {
		if err := os.MkdirAll(h.path("net/"+port), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := h.run(); err != nil {
		t.Fatalf("the unsaved breakout is not finished: %v: %s", err, out)
	}
	h.wantSplit(testSaved)
	if h.breakoutCalls() != 1 {
		t.Errorf("the breakout ran again:\n%s", h.calls())
	}
}

// A saved configuration that changed since the check is not overwritten.
func TestGeneratedScriptKeepsAConcurrentSave(t *testing.T) {
	h := breakoutHost(t)
	cli := h.read("bin/config")
	h.write("bin/config", cli+"\nopen(root + \""+testSaved+"\", \"a\").write(\"\\n\")\n", 0o755)
	saved := h.read(testSaved)
	out, err := h.run()
	if err == nil || !strings.Contains(out, "changed after the port breakouts were checked") || h.read(testSaved) != saved+"\n" {
		t.Fatalf("error %v:\n%s", err, out)
	}
	h.write("bin/config", cli, 0o755)
	if out, err := h.run(); err != nil {
		t.Fatalf("the next run does not finish: %v: %s", err, out)
	}
	h.wantSplit(testSaved)
}

func TestBaseBreakoutsAreValidated(t *testing.T) {
	for name, tc := range map[string]struct {
		breakouts []networkingv1alpha1.BaseBreakout
		want      string
	}{
		"alias":     {[]networkingv1alpha1.BaseBreakout{{Port: "etp1", Mode: "4x25G"}}, "is not a parent port name"},
		"mode":      {[]networkingv1alpha1.BaseBreakout{{Port: "Ethernet0", Mode: "4x25G;reboot"}}, "is not a breakout mode"},
		"zero mode": {[]networkingv1alpha1.BaseBreakout{{Port: "Ethernet0", Mode: "0x25G"}}, "is not a breakout mode"},
		"duplicate": {[]networkingv1alpha1.BaseBreakout{{Port: "Ethernet0", Mode: "4x25G"}, {Port: "Ethernet0", Mode: "2x50G"}}, "names Ethernet0 twice"},
	} {
		h := breakoutHost(t)
		h.sw.Spec.BaseConfiguration.Breakouts = tc.breakouts
		if code, body := h.script(); code != http.StatusInternalServerError || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if _, err := baseBreakouts([]networkingv1alpha1.BaseBreakout{{Port: "Ethernet0", Mode: "1x100G[40G]"}, {Port: "Ethernet8", Mode: "2x25G(2)+1x50G(2)"}}); err != nil {
		t.Error(err)
	}
}

// The check looks for the journal the switchlet writes.
func TestBreakoutsKnowTheTransactionJournal(t *testing.T) {
	data, err := templateFS.ReadFile("templates/breakouts.sh.gotmpl")
	if err != nil {
		t.Fatal(err)
	}
	if want := `"` + host.FleetTransactionJournalDir + `/journal.json"`; !strings.Contains(string(data), want) {
		t.Errorf("the template does not contain %s", want)
	}
}
