// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

const (
	savedConfigDB = "etc/sonic/config_db.json"
	// ztpLive is the running configuration while SONiC's ZTP runs: init_cfg
	// and ztp-config.j2 of sonic-ztp.
	ztpLive = `{"DEVICE_METADATA":{"localhost":{"hwsku":"SKU","platform":"x86_64-test","mac":"aa:bb:cc:00:00:01","type":"not-provisioned","hostname":"sonic"}},
"FEATURE":{"bgp":{"state":"enabled"}},
"PORT":{"Ethernet0":{"index":"1","lanes":"1,2,3,4","speed":"100000","mtu":"9100","admin_status":"down"}},
"ZTP":{"mode":{"profile":"active","inband":"true","ipv4":"true","ipv6":"true"}}}`
	ztpHardware = `{"DEVICE_METADATA":{"localhost":{"hwsku":"SKU"}},
"PORT":{"Ethernet0":{"index":"1","lanes":"1,2,3,4","speed":"40000","subport":"0","admin_status":"up"}},
"BREAKOUT_CFG":{"Ethernet0":{"brkout_mode":"1x100G[40G]"}}}`
)

// firstBootHost is a switch on which SONiC's ZTP runs the script: no saved
// configuration, and the running one made by ZTP.
func firstBootHost(t *testing.T) *ztpHost {
	h := newZTPHost(t)
	h.remove(savedConfigDB)
	h.write("live.json", ztpLive, 0o644)
	h.write("hardware.json", ztpHardware, 0o644)
	return h
}

func (h *ztpHost) remove(p string) {
	h.t.Helper()
	if err := os.Remove(h.path(p)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ztpHost) tables(p string) map[string]map[string]map[string]string {
	h.t.Helper()
	var out map[string]map[string]map[string]string
	if err := json.Unmarshal([]byte(h.read(p)), &out); err != nil {
		h.t.Fatalf("%s: %v", p, err)
	}
	return out
}

func (h *ztpHost) noSavedConfiguration() {
	h.t.Helper()
	if left, _ := filepath.Glob(h.path(savedConfigDB + "*")); len(left) != 0 {
		h.t.Errorf("a failed first boot left %v: ZTP would not run again", left)
	}
}

// The first boot saves the running configuration without ZTP's own table,
// with what ZTP leaves out of the hardware description, and a second run
// finds a configured switch.
func TestFirstBootSavesTheConfiguration(t *testing.T) {
	h := firstBootHost(t)
	h.sw.Spec.BaseConfiguration = &networkingv1alpha1.BaseConfiguration{FRRMode: networkingv1alpha1.FRRModeUnified}
	// The file must not exist while the switchlet is started, or a failure
	// from then on would end ZTP.
	stub := h.read("bin/systemctl")
	h.write("bin/systemctl", stub+"\n[ ! -e "+h.path(savedConfigDB)+" ] || echo 'saved before the end' >>"+h.path("calls")+"\n", 0o755)
	out, err := h.run()
	if err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	if strings.Contains(h.calls(), "saved before the end") {
		t.Error("the configuration was saved before the last step")
	}
	want := map[string]map[string]map[string]string{
		"DEVICE_METADATA": {"localhost": {"hwsku": "SKU", "platform": "x86_64-test", "mac": "aa:bb:cc:00:00:01", "type": "not-provisioned", "hostname": "leaf-1",
			"frr_mgmt_framework_config": "true", "docker_routing_config_mode": "unified"}},
		"FEATURE":      {"bgp": {"state": "enabled"}},
		"PORT":         {"Ethernet0": {"index": "1", "lanes": "1,2,3,4", "speed": "100000", "mtu": "9100", "admin_status": "down", "subport": "0"}},
		"BREAKOUT_CFG": {"Ethernet0": {"brkout_mode": "1x100G[40G]"}},
	}
	if got := h.tables(savedConfigDB); !reflect.DeepEqual(got, want) {
		t.Errorf("saved configuration %v, want %v", got, want)
	}
	live := h.tables("live.json")
	if live["PORT"]["Ethernet0"]["subport"] != "0" || live["BREAKOUT_CFG"]["Ethernet0"]["brkout_mode"] == "" || live["ZTP"] == nil {
		t.Errorf("running configuration %v", live)
	}
	info, err := os.Stat(h.path(savedConfigDB))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, %v", info, err)
	}
	if left, _ := filepath.Glob(h.path(savedConfigDB + ".*")); len(left) != 0 {
		t.Errorf("left over: %v", left)
	}
	saved := h.read(savedConfigDB)
	if out, err := h.run(); err != nil || strings.Contains(out, "first boot") {
		t.Fatalf("second run: %v: %s", err, out)
	}
	if h.read(savedConfigDB) != saved {
		t.Error("the second run changed the saved configuration")
	}
}

// A first boot that fails at any step leaves no saved configuration and no
// switchlet running; the next run completes it.
func TestFirstBootFailureIsRetried(t *testing.T) {
	for name, tc := range map[string]struct {
		fail, fix func(*ztpHost)
		want      string
		started   bool
	}{
		"download": {
			fail: func(h *ztpHost) { delete(h.served, "/watchdog") },
			fix:  func(h *ztpHost) { h.served["/watchdog"] = h.watchdog },
			want: "HTTP status 404",
		},
		"watchdog": {
			fail: func(h *ztpHost) { h.write("watchdog-fails", "", 0o600) },
			fix:  func(h *ztpHost) { h.remove("watchdog-fails") },
			want: "does not complete a pass",
		},
		"frrcfgd": {
			fail: func(h *ztpHost) {
				h.sw.Spec.BaseConfiguration = &networkingv1alpha1.BaseConfiguration{FRRMode: networkingv1alpha1.FRRModeUnified}
				h.write("bin/docker.ok", h.read("bin/docker"), 0o755)
				h.write("bin/docker", "#!/bin/sh\nexit 1\n", 0o755)
			},
			fix:  func(h *ztpHost) { h.write("bin/docker", h.read("bin/docker.ok"), 0o755) },
			want: "frrcfgd does not run",
		},
		"switchlet start": {
			fail:    func(h *ztpHost) { h.write("start-fails", "", 0o600) },
			fix:     func(h *ztpHost) { h.remove("start-fails") },
			want:    "does not stay up",
			started: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := firstBootHost(t)
			tc.fail(h)
			out, err := h.run()
			if err == nil || !strings.Contains(out, tc.want) || !strings.Contains(out, "ZTP runs this script again") {
				t.Fatalf("error %v, want %q:\n%s", err, tc.want, out)
			}
			h.noSavedConfiguration()
			if left, _ := filepath.Glob(h.path("var/lib/sonic-operator/ztp-install.*")); len(left) != 0 {
				t.Errorf("staging directories left: %v", left)
			}
			if stopped := strings.Contains(h.calls(), "systemctl disable --now sonic-operator-switchlet.service"); stopped != tc.started {
				t.Errorf("switchlet stopped: %v, want %v", stopped, tc.started)
			}
			tc.fix(h)
			if out, err := h.run(); err != nil {
				t.Fatalf("the retry failed: %v: %s", err, out)
			}
			if got := h.tables(savedConfigDB)["DEVICE_METADATA"]["localhost"]["hostname"]; got != "leaf-1" {
				t.Errorf("saved hostname %q", got)
			}
		})
	}
}

// A switch without a saved configuration that is not in ZTP's first boot is
// refused, and nothing is changed.
func TestMissingConfigurationOutsideTheFirstBoot(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*ztpHost)
		want    string
	}{
		"ZTP is not active": {func(h *ztpHost) { h.write("live.json", strings.Replace(ztpLive, `"profile":"active",`, "", 1), 0o644) }, "ZTP is not active"},
		"configured switch": {func(h *ztpHost) {
			h.write("live.json", strings.Replace(ztpLive, "not-provisioned", "LeafRouter", 1), 0o644)
		}, "not the one ZTP made"},
		"ran its switchlet":   {func(h *ztpHost) { h.write(testTxnDir+"/journal.json", `{"version":1}`, 0o600) }, "its switchlet has applied configuration"},
		"minigraph":           {func(h *ztpHost) { h.write("etc/sonic/minigraph.xml", "<x/>", 0o644) }, "minigraph.xml"},
		"no ports":            {func(h *ztpHost) { h.write("live.json", strings.Replace(ztpLive, `"PORT"`, `"OTHER"`, 1), 0o644) }, "has no ports"},
		"no hardware address": {func(h *ztpHost) { h.write("live.json", strings.Replace(ztpLive, "aa:bb:cc:00:00:01", "", 1), 0o644) }, "has no mac"},
		"unreadable":          {func(h *ztpHost) { h.write("live.json", "no json", 0o644) }, "cannot read the running configuration"},
	} {
		t.Run(name, func(t *testing.T) {
			h := firstBootHost(t)
			tc.prepare(h)
			live := h.read("live.json")
			out, err := h.run()
			if err == nil || !strings.Contains(out, tc.want) || !strings.Contains(out, "nothing was changed") || strings.Contains(out, "Traceback") {
				t.Fatalf("error %v, want %q:\n%s", err, tc.want, out)
			}
			h.noSavedConfiguration()
			if h.calls() != "" || h.read("live.json") != live || !h.missing(testBootstrap) || !h.missing(testSwitchletPath) {
				t.Errorf("the refused run changed something:\n%s", h.calls())
			}
		})
	}
}

// A file that someone else wrote while the script ran is not replaced, and
// the save lock is respected.
func TestFirstBootDoesNotReplaceANewConfiguration(t *testing.T) {
	h := firstBootHost(t)
	h.write("bin/sync", "#!/bin/sh\necho '{\"mine\":1}' >"+h.path(savedConfigDB)+"\n", 0o755)
	out, err := h.run()
	if err == nil || !strings.Contains(out, "appeared while this script ran") {
		t.Fatalf("error %v:\n%s", err, out)
	}
	if got := h.read(savedConfigDB); got != "{\"mine\":1}\n" {
		t.Errorf("saved configuration %q", got)
	}
	if strings.Contains(h.calls(), "disable --now") {
		t.Error("the switchlet was stopped on a switch that has a configuration")
	}
}

// The last step waits for the save lock, as the hostname save does.
func TestFirstBootSaveHoldsTheSaveLock(t *testing.T) {
	h := firstBootHost(t)
	lockPath := h.path(strings.TrimPrefix(switchletSaveLock, "/"))
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := h.run()
		done <- result{out, err}
	}()
	for start := time.Now(); !strings.Contains(h.calls(), "systemctl is-active"); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			t.Fatal("the script did not reach its end")
		}
	}
	select {
	case r := <-done:
		t.Fatalf("the script did not wait for the save lock: %v: %s", r.err, r.out)
	case <-time.After(500 * time.Millisecond):
	}
	if !h.missing(savedConfigDB) {
		t.Error("the configuration was saved without the save lock")
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || h.missing(savedConfigDB) {
		t.Fatalf("script failed: %v: %s", r.err, r.out)
	}
}

type spentIssuer struct{}

func (spentIssuer) IssueToken(context.Context, *networkingv1alpha1.Switch) (string, error) {
	return "", &enrollment.Error{Status: 409, Reason: enrollment.ReasonWindowClosed, Msg: "the window is closed"}
}

// Without a join token the first boot stops, or ZTP would end on a switch
// that cannot enroll. With a certificate it goes on.
func TestFirstBootWithoutAToken(t *testing.T) {
	h := firstBootHost(t)
	h.issuer = spentIssuer{}
	out, err := h.run()
	if err == nil || !strings.Contains(out, "no join token") || h.calls() != "" {
		t.Fatalf("error %v, calls %q:\n%s", err, h.calls(), out)
	}
	h.noSavedConfiguration()
	h.write("var/lib/sonic-operator/switchlet/client.pem", "-----BEGIN CERTIFICATE-----\n", 0o600)
	if err := os.Chmod(h.path("var/lib/sonic-operator/switchlet"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
}

// The check looks for the journal that the switchlet writes.
func TestFirstBootCheckKnowsTheTransactionJournal(t *testing.T) {
	data, err := templateFS.ReadFile("templates/first-boot.sh.gotmpl")
	if err != nil {
		t.Fatal(err)
	}
	if want := "JOURNAL = \"" + host.FleetTransactionJournalDir + "/journal.json\""; !strings.Contains(string(data), want) {
		t.Errorf("the template does not contain %s", want)
	}
}

// Every variant of the script is valid shell.
func TestFirstBootScriptSyntax(t *testing.T) {
	h := firstBootHost(t)
	_, script := h.script()
	h.write("ztp.sh", script, 0o600)
	if out, err := exec.Command("bash", "-n", h.path("ztp.sh")).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
