// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

const (
	testSupervisorPath = "usr/local/sbin/sonic-operator-artifact-supervisor"
	testPolicyPath     = "etc/sonic-operator-switchlet/artifact-baseline.json"
	testUpgradeJournal = "host/sonic-operator-artifacts/journal.json"
)

func newSupervisedHost(t *testing.T) *ztpHost {
	h := newZTPHost(t)
	h.addSupervisor()
	return h
}

func (h *ztpHost) addSupervisor() {
	program := h.artifact("sonic-operator-artifact-supervisor", "v1")
	h.served["/supervisor"] = program
	h.install.Supervisor = enrollment.SwitchletArtifact{URL: h.server.URL + "/supervisor?sig=url-secret", Digest: digestOf(program)}
}

// upgraded is what the supervisor leaves behind after a confirmed upgrade.
func (h *ztpHost) upgraded(phase string) {
	h.t.Helper()
	h.write(testSwitchletPath, "#!/bin/sh\necho upgraded\n", 0o755)
	files := []map[string]string{}
	for slot, p := range map[string]string{"SwitchletBinary": testSwitchletPath, "SwitchletUnit": testUnitPath} {
		files = append(files, map[string]string{"slot": slot, "hash": strings.TrimPrefix(digestOf(h.read(p)), "sha256:")})
	}
	data, err := json.Marshal(map[string]any{"phase": phase, "active": map[string]any{"files": files}})
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(testUpgradeJournal, string(data), 0o600)
}

func TestGeneratedScriptInstallsTheSupervisor(t *testing.T) {
	h := newSupervisedHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	if h.read(testSupervisorPath) != h.served["/supervisor"] || h.read("etc/systemd/system/sonic-operator-artifact-supervisor.service") != artifact.SupervisorUnit {
		t.Error("the supervisor or its unit is not the declared one")
	}
	// The supervisor reads exactly this file, and accepts exactly this unit.
	image := strings.TrimPrefix(digestOf(h.read("etc/sonic/sonic_version.yml")), "sha256:")
	want, err := artifact.ProvisionedPolicy(image, strings.TrimPrefix(h.install.Switchlet.Digest, "sha256:"))
	if err != nil {
		t.Fatal(err)
	}
	var policy artifact.Policy
	if got := h.read(testPolicyPath); got != string(want) || artifact.Decode([]byte(got), &policy) != nil {
		t.Errorf("policy %s, want %s", got, want)
	}
	unit, err := artifact.SwitchletUnit(artifact.UnitOptions{HostGuard: true, Transactions: true, Ownership: true, ContainerAccess: true,
		WriteCeiling: []string{"base", "network"}, Switchlet: &artifact.SwitchletOptions{SerialNumber: "SN-1"}})
	if err != nil || h.read(testUnitPath) != string(unit) {
		t.Errorf("the switchlet's unit is not the one an upgrade can replace (%v):\n%s", err, h.read(testUnitPath))
	}
	if info, err := os.Stat(h.path(testPolicyPath)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("policy mode: %v %v", info, err)
	}
	last := -1
	for _, c := range []string{"systemctl enable --now sonic-operator-host-recovery.timer", "systemctl restart sonic-operator-artifact-supervisor.service", "systemctl restart sonic-operator-switchlet.service"} {
		at := strings.Index(h.calls(), c)
		if at <= last {
			t.Fatalf("%q is missing or out of order:\n%s", c, h.calls())
		}
		last = at
	}
	h.write("calls", "", 0o600)
	h.served = nil
	if out, err := h.run(); err != nil || strings.Contains(h.calls(), "restart") {
		t.Fatalf("the second run changed something: %v: %s\n%s", err, out, h.calls())
	}
}

func TestGeneratedScriptRefusesAWrongSupervisor(t *testing.T) {
	h := newSupervisedHost(t)
	h.served["/supervisor"] += "# changed\n"
	out, err := h.run()
	if err == nil || !strings.Contains(out, "it is not installed and was not run") {
		t.Fatalf("%v: %s", err, out)
	}
	for _, p := range []string{testSupervisorPath, testPolicyPath, testSwitchletPath, testWatchdogPath, testBootstrap} {
		if !h.missing(p) {
			t.Errorf("%s was written", p)
		}
	}
}

// A switch installed without the supervisor gets it with the next run.
func TestGeneratedScriptAddsTheSupervisorLater(t *testing.T) {
	h := newZTPHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	h.addSupervisor()
	h.write("calls", "", 0o600)
	if out, err := h.run(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if h.missing(testSupervisorPath) || !strings.Contains(h.read(testUnitPath), "--artifact-reservation-v1=true") || !strings.Contains(h.calls(), "systemctl restart sonic-operator-switchlet.service") {
		t.Errorf("the switchlet does not run with the supervisor:\n%s", h.calls())
	}
}

// Another run neither undoes an upgrade from the cluster nor gets into one.
func TestGeneratedScriptKeepsAnUpgradedSwitchlet(t *testing.T) {
	for name, supervised := range map[string]bool{"supervisor configured": true, "supervisor no longer configured": false} {
		t.Run(name, func(t *testing.T) {
			h := newSupervisedHost(t)
			if out, err := h.run(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			h.upgraded("RolledBack")
			upgraded := h.read(testSwitchletPath)
			h.setArtifacts("v2")
			if h.addSupervisor(); !supervised {
				h.install.Supervisor = enrollment.SwitchletArtifact{}
			}
			out, err := h.run()
			if err != nil || !strings.Contains(out, "keeping the switchlet") || h.read(testSwitchletPath) != upgraded {
				t.Fatalf("the upgraded switchlet was not kept: %v: %s", err, out)
			}
			if h.read(testWatchdogPath) != h.watchdog {
				t.Error("the watchdog was not updated")
			}
			h.install.WriteCeiling = "base"
			if out, err := h.run(); err == nil || !strings.Contains(out, "--write-ceiling=base,network, and the manager now asks for --write-ceiling=base,") {
				t.Fatalf("another write ceiling was ignored: %v: %s", err, out)
			}
			h.install.WriteCeiling = "base,network"
			h.install.Commands = true
			if out, err := h.run(); err == nil || !strings.Contains(out, "requests off, and the manager now asks for on,") || strings.Contains(h.read(testUnitPath), "switchlet-commands") {
				t.Fatalf("commands of a kept switchlet were ignored or changed: %v: %s", err, out)
			}
			h.install.Commands = false
			// Changed by hand since: neither kept nor overwritten.
			h.write(testSwitchletPath, "foreign", 0o755)
			if out, err := h.run(); err == nil || !strings.Contains(out, "is not the installed one") || h.read(testSwitchletPath) != "foreign" {
				t.Fatalf("%v: %s", err, out)
			}
			for journal, want := range map[string]string{`{"phase":"AwaitingConfirmation"}`: "an upgrade is still in flight", "not json": "cannot be read"} {
				h.write(testUpgradeJournal, journal, 0o600)
				h.setArtifacts("v3")
				watchdog := h.read(testWatchdogPath)
				if out, err := h.run(); err == nil || !strings.Contains(out, want) || h.read(testWatchdogPath) != watchdog {
					t.Fatalf("%s: %v: %s", journal, err, out)
				}
			}
		})
	}
}

// Commands are off unless asked for, and a later run turns them on and off on
// a switchlet that no upgrade replaced.
func TestGeneratedScriptSetsTheCommands(t *testing.T) {
	for name, create := range map[string]func(*testing.T) *ztpHost{"without the supervisor": newZTPHost, "with the supervisor": newSupervisedHost} {
		t.Run(name, func(t *testing.T) {
			h := create(t)
			for _, on := range []bool{false, true, false} {
				h.install.Commands = on
				h.write("calls", "", 0o600)
				if out, err := h.run(); err != nil {
					t.Fatalf("commands %v: %v: %s", on, err, out)
				}
				if got := strings.Contains(h.read(testUnitPath), " --switchlet-commands\n"); got != on {
					t.Errorf("commands %v: unit\n%s", on, h.read(testUnitPath))
				}
				if !strings.Contains(h.calls(), "systemctl restart sonic-operator-switchlet.service") {
					t.Errorf("commands %v: the switchlet was not restarted:\n%s", on, h.calls())
				}
			}
		})
	}
}

// An upgraded switchlet with commands is kept as long as the manager asks for
// them.
func TestGeneratedScriptKeepsAnUpgradedSwitchletWithCommands(t *testing.T) {
	h := newSupervisedHost(t)
	h.install.Commands = true
	if out, err := h.run(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	h.upgraded("Confirmed")
	unit := h.read(testUnitPath)
	if out, err := h.run(); err != nil || !strings.Contains(out, "keeping the switchlet") || h.read(testUnitPath) != unit {
		t.Fatalf("not kept: %v: %s", err, out)
	}
	h.install.Commands = false
	if out, err := h.run(); err == nil || !strings.Contains(out, "requests on, and the manager now asks for off,") || h.read(testUnitPath) != unit {
		t.Fatalf("%v: %s", err, out)
	}
}

// image is the running SONiC image in the journal of the watchdog, and
// keptWatchdog a version that an upgrade confirmed in it.
func (h *ztpHost) image() string { return `"image":"` + h.imageDigest() + `"` }
func (h *ztpHost) imageDigest() string {
	return strings.TrimPrefix(digestOf(h.read("etc/sonic/sonic_version.yml")), "sha256:")
}
func (h *ztpHost) keptWatchdog(program string) string {
	return `"kept":{"` + h.imageDigest() + `":"` + strings.TrimPrefix(digestOf(program), "sha256:") + `"}`
}

const testWatchdogJournal = "host/sonic-operator-artifacts/watchdog/journal.json"

// Another run neither undoes an upgrade of the watchdog nor gets into one.
func TestGeneratedScriptKeepsAnUpgradedWatchdog(t *testing.T) {
	h := newSupervisedHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	upgraded := "#!/bin/sh\necho upgraded watchdog\n"
	kept := h.keptWatchdog(upgraded)
	h.write(testWatchdogPath, upgraded, 0o755)
	h.upgraded("Confirmed")
	switchlet := h.read(testSwitchletPath)
	for _, phase := range []string{"Confirmed", "RolledBack"} {
		h.write(testWatchdogJournal, `{"phase":"`+phase+`","released":true,`+kept+`}`, 0o600)
		h.setArtifacts("v2")
		h.addSupervisor()
		out, err := h.run()
		if err != nil || !strings.Contains(out, "keeping the rollback watchdog") || h.read(testWatchdogPath) != upgraded {
			t.Fatalf("%s: the upgraded watchdog was not kept: %v: %s", phase, err, out)
		}
		if h.read(testSwitchletPath) != switchlet {
			t.Error("the upgraded switchlet was not kept")
		}
	}
	// Neither in the middle of an upgrade nor with an unknown state.
	for journal, want := range map[string]string{
		`{"phase":"Proving",` + h.image() + `,` + kept + `}`:   "upgrade of the rollback watchdog is still in flight",
		`{"phase":"Confirmed",` + h.image() + `,` + kept + `}`: "upgrade of the rollback watchdog is still in flight", // It holds the reservation.
		`{"phase":"Proving",` + kept + `}`:                     "cannot be read",                                      // No image.
		"not json":                                             "cannot be read",
	} {
		h.write(testWatchdogJournal, journal, 0o600)
		h.setArtifacts("v3")
		if out, err := h.run(); err == nil || !strings.Contains(out, want) || h.read(testWatchdogPath) != upgraded || h.read(testSwitchletPath) != switchlet {
			t.Fatalf("%s: %v: %s", journal, err, out)
		}
	}
	// Changed by hand since: neither kept nor overwritten.
	h.write(testWatchdogJournal, `{"phase":"Confirmed","released":true,`+kept+`}`, 0o600)
	h.write(testWatchdogPath, "foreign", 0o755)
	if out, err := h.run(); err == nil || !strings.Contains(out, "was not installed by this script") || h.read(testWatchdogPath) != "foreign" {
		t.Fatalf("%v: %s", err, out)
	}
	// Another SONiC image has the version of its own installation, or none.
	for _, installed := range []string{h.artifact("sonic-operator-host-recovery", "v1"), ""} {
		if h.write(testWatchdogPath, installed, 0o755); installed == "" {
			if err := os.Remove(h.path(testWatchdogPath)); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := h.run(); err != nil || h.read(testWatchdogPath) != h.watchdog {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

// A watchdog that an upgrade confirmed may be older than the switchlet of the
// script and not know its table groups. It stays only if the switchlet does.
func TestGeneratedScriptReplacesTheWatchdogWithTheSwitchlet(t *testing.T) {
	h := newSupervisedHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	upgraded := "#!/bin/sh\necho upgraded watchdog\n"
	h.write(testWatchdogPath, upgraded, 0o755)
	h.write(testWatchdogJournal, `{"phase":"Confirmed","released":true,`+h.keptWatchdog(upgraded)+`}`, 0o600)
	// The switchlet of the script is installed already: neither changes.
	if out, err := h.run(); err != nil || !strings.Contains(out, "keeping the rollback watchdog") || h.read(testWatchdogPath) != upgraded {
		t.Fatalf("%v: %s", err, out)
	}
	h.setArtifacts("v2")
	h.addSupervisor()
	out, err := h.run()
	if err != nil || h.read(testSwitchletPath) != h.switchlet || h.read(testWatchdogPath) != h.watchdog {
		t.Fatalf("a new switchlet runs next to the kept watchdog: %v: %s", err, out)
	}
	if !strings.Contains(out, "replacing the rollback watchdog") {
		t.Errorf("the script does not say so: %s", out)
	}
	// A file that was changed by hand is still refused.
	h.write(testWatchdogPath, "foreign", 0o755)
	h.setArtifacts("v3")
	h.addSupervisor()
	switchlet := h.read(testSwitchletPath)
	if out, err := h.run(); err == nil || !strings.Contains(out, "was not installed by this script") || h.read(testWatchdogPath) != "foreign" || h.read(testSwitchletPath) != switchlet {
		t.Fatalf("%v: %s", err, out)
	}
}

// /host is common to the SONiC images. An upgrade that began in another one is
// not waited for: the script names the image to boot, and installs nothing.
func TestGeneratedScriptNamesTheImageOfAnOpenWatchdogUpgrade(t *testing.T) {
	other := strings.Repeat("a", 64)
	for name, want := range map[string]string{`"imageName":"SONiC-OS-202511.7"`: "(SONiC-OS-202511.7)", `"imageName":"$(reboot)"`: "(unknown)"} {
		for _, phase := range []string{"Installing", "Proving", "RollingBack", "Confirmed", `RolledBack","reason":"ProofFailed`, "Unknown"} {
			h := newSupervisedHost(t)
			h.write(testWatchdogJournal, `{"phase":"`+phase+`","image":"`+other+`",`+name+`}`, 0o600)
			out, err := h.run()
			if err == nil || !strings.Contains(out, want) || !strings.Contains(out, "only that image can end it: boot it") || !strings.Contains(out, "ONIE") {
				t.Fatalf("%s: %v: %s", phase, err, out)
			}
			if !h.missing(testWatchdogPath) || !h.missing(testSwitchletPath) {
				t.Errorf("%s: something was installed", phase)
			}
		}
	}
	// Without a supervisor nobody ends it here.
	h := newZTPHost(t)
	h.write(testWatchdogJournal, `{"phase":"Staged","image":"`+other+`","imageName":"SONiC-OS-one"}`, 0o600)
	if out, err := h.run(); err == nil || !strings.Contains(out, "(SONiC-OS-one)") || !h.missing(testWatchdogPath) {
		t.Fatalf("%v: %s", err, out)
	}
	// Once it ended, what it confirmed there says nothing about the file here.
	h = newSupervisedHost(t)
	foreign := "#!/bin/sh\necho confirmed elsewhere\n"
	h.write(testWatchdogPath, foreign, 0o755)
	h.write(testWatchdogJournal, `{"phase":"Confirmed","released":true,"image":"`+other+`","kept":{"`+other+`":"`+strings.TrimPrefix(digestOf(foreign), "sha256:")+`"}}`, 0o600)
	if out, err := h.run(); err == nil || !strings.Contains(out, "was not installed by this script") || h.read(testWatchdogPath) != foreign {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.Remove(h.path(testWatchdogPath)); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run(); err != nil || h.read(testWatchdogPath) != h.watchdog {
		t.Fatalf("%v: %s", err, out)
	}
}

// An upgrade of another image that installed nothing does not stop the script: the
// supervisor that it installs ends the upgrade.
func TestGeneratedScriptGoesOnIfTheOtherImageInstalledNothing(t *testing.T) {
	for _, phase := range []string{"Staged", "Rehearsing", "Rehearsed", "Conflict", `RolledBack","reason":"NotStarted`} {
		h := newSupervisedHost(t)
		journal := `{"phase":"` + phase + `","image":"` + strings.Repeat("a", 64) + `"}`
		h.write(testWatchdogJournal, journal, 0o600)
		if out, err := h.run(); err != nil || h.read(testWatchdogPath) != h.watchdog || h.read(testSwitchletPath) != h.switchlet {
			t.Fatalf("%s: %v: %s", phase, err, out)
		}
		if h.read(testWatchdogJournal) != journal {
			t.Errorf("%s: the script changed the journal of the supervisor", phase)
		}
	}
}

// An upgrade that starts while the script runs is waited for as well.
func TestGeneratedScriptWaitsForAWatchdogUpgrade(t *testing.T) {
	h := newSupervisedHost(t)
	h.edit = func(script string) string {
		return strings.Replace(script, "\nso_watchdog so_install\n", "\nmkdir -p "+h.path("host/sonic-operator-artifacts/watchdog")+"\necho '{\"phase\":\"Staged\","+h.image()+"}' >"+h.path(testWatchdogJournal)+"\nso_watchdog so_install\n", 1)
	}
	if out, err := h.run(); err == nil || !strings.Contains(out, "an upgrade is still in flight") || !h.missing(testWatchdogPath) {
		t.Fatalf("%v: %s", err, out)
	}
}
