// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

func TestSwitchletUnit(t *testing.T) {
	unit, err := SwitchletUnit(*switchletOptions("ABC123"))
	if err != nil {
		t.Fatal(err)
	}
	// systemd starts exactly these arguments; the journals are those of the
	// FleetHostV2 watchdog.
	cfg, err := host.FleetRecoveryConfigFor(host.FleetLayoutV2)
	if err != nil {
		t.Fatal(err)
	}
	want := "\nExecStart=/usr/local/sbin/sonic-operator-switchlet --switchlet --switchlet-serial-number=ABC123 --switchlet-credentials-dir=/var/lib/sonic-operator/switchlet --write-ceiling=base,network --switchconfig-transactions" +
		" --transaction-journal-dir=" + cfg.TransactionJournalDir + " --network-journal-dir=" + cfg.NetworkJournalDir + " --vlan-authority-journal-dir=" + cfg.VLANJournalDir + " --breakout-journal-dir=" + cfg.BreakoutJournalDir + " --host-journal-dir=" + cfg.JournalDir +
		" --switchconfig-ownership-file=/host/sonic-operator-switchconfig-ownership/ownership.json --sonic-container-socket=/var/run/docker.sock --host-unit-dir=/var/lib/sonic-operator-host-units --artifact-reservation-v1=true\n"
	if !strings.Contains(string(unit), want) {
		t.Fatalf("unit:\n%s", unit)
	}
	for _, flag := range []string{"--port", "--bind-address", "--tls", "--allow-", "--read-only"} {
		if strings.Contains(string(unit), flag) {
			t.Fatalf("a switchlet has no %s", flag)
		}
	}
	o, err := releaseSwitchletOptions(unit)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := SwitchletUnit(o); err != nil || string(again) != string(unit) {
		t.Fatalf("unit not reproduced from its options: %v", err)
	}
	if _, err := releaseSwitchletOptions([]byte(strings.Replace(string(unit), "Restart=always", "Restart=no", 1))); err == nil {
		t.Fatal("edited unit accepted")
	}
	// A drop-in style second command cannot hide behind a valid first one.
	if _, err := releaseSwitchletOptions(append(unit, []byte("ExecStartPost=/bin/true\n")...)); err == nil {
		t.Fatal("extended unit accepted")
	}
}

func TestSwitchletUnitRejectsInvalidOptions(t *testing.T) {
	for name, change := range map[string]func(*UnitOptions){
		"no serial":            func(o *UnitOptions) { o.Switchlet.SerialNumber = "" },
		"serial with a space":  func(o *UnitOptions) { o.Switchlet.SerialNumber = "A --write-ceiling=reboot" },
		"serial with newline":  func(o *UnitOptions) { o.Switchlet.SerialNumber = "A\nUser=x" },
		"serial with percent":  func(o *UnitOptions) { o.Switchlet.SerialNumber = "%h" },
		"not a switchlet":      func(o *UnitOptions) { o.Switchlet = nil },
		"artifacts group":      func(o *UnitOptions) { o.WriteCeiling = append(o.WriteCeiling, "artifacts") },
		"no ceiling":           func(o *UnitOptions) { o.WriteCeiling = nil },
		"ceiling with a comma": func(o *UnitOptions) { o.WriteCeiling = []string{"base,network"} },
		"unknown group":        func(o *UnitOptions) { o.WriteCeiling = []string{"everything"} },
		"no host guard":        func(o *UnitOptions) { o.HostGuard = false },
		"no transactions":      func(o *UnitOptions) { o.Transactions = false },
		"no ownership":         func(o *UnitOptions) { o.Ownership = false },
		"no container access":  func(o *UnitOptions) { o.ContainerAccess = false },
	} {
		t.Run(name, func(t *testing.T) {
			o := switchletOptions("ABC123")
			change(o)
			if _, err := SwitchletUnit(*o); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// Commands are part of the generated unit, are read back out of it, and leave
// a unit without them as it was.
func TestSwitchletUnitCommands(t *testing.T) {
	off, err := SwitchletUnit(*switchletOptions("ABC123"))
	if err != nil || strings.Contains(string(off), "switchlet-commands") {
		t.Fatalf("commands are on by default (%v):\n%s", err, off)
	}
	options := switchletOptions("ABC123")
	options.Switchlet.Commands = true
	on, err := SwitchletUnit(*options)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Replace(string(on), " --switchlet-commands\n", "\n", 1) != string(off) {
		t.Fatalf("the units differ in more than the flag:\n%s", on)
	}
	for unit, want := range map[string]bool{string(off): false, string(on): true} {
		if o, err := releaseSwitchletOptions([]byte(unit)); err != nil || o.Switchlet.Commands != want {
			t.Fatalf("commands %v read back as %+v: %v", want, o.Switchlet, err)
		}
	}
	// Only the generated spelling is a unit the supervisor can restore.
	for _, flag := range []string{" --switchlet-commands=false", " --switchlet-commands=true", " --switchlet-commands --switchlet-commands", " --switchlet-commands --switchlet-command-output-bytes=1"} {
		edited := strings.Replace(string(on), " --switchlet-commands", flag, 1)
		if _, err := releaseSwitchletOptions([]byte(edited)); err == nil {
			t.Errorf("edited unit accepted: %s", flag)
		}
	}
}
