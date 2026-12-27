// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

func TestSwitchletUnit(t *testing.T) {
	unit, err := AgentUnit(*switchletOptions("ABC123"))
	if err != nil {
		t.Fatal(err)
	}
	// systemd starts exactly these arguments; the journals are those of the
	// FleetHostV2 watchdog.
	cfg, err := host.FleetRecoveryConfigFor(host.FleetLayoutV2)
	if err != nil {
		t.Fatal(err)
	}
	want := "\nExecStart=/usr/local/sbin/sonic-operator-agent --switchlet --switchlet-serial-number=ABC123 --switchlet-credentials-dir=/var/lib/sonic-operator/switchlet --write-ceiling=base,network --switchconfig-transactions" +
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
	if again, err := AgentUnit(o); err != nil || string(again) != string(unit) {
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
	for name, change := range map[string]func(*AgentOptions){
		"no serial":            func(o *AgentOptions) { o.Switchlet.SerialNumber = "" },
		"serial with a space":  func(o *AgentOptions) { o.Switchlet.SerialNumber = "A --write-ceiling=reboot" },
		"serial with newline":  func(o *AgentOptions) { o.Switchlet.SerialNumber = "A\nUser=x" },
		"serial with percent":  func(o *AgentOptions) { o.Switchlet.SerialNumber = "%h" },
		"listener":             func(o *AgentOptions) { o.BindAddress, o.Port = "0.0.0.0", 50051 },
		"deprecated flag":      func(o *AgentOptions) { o.Network = true },
		"artifact operations":  func(o *AgentOptions) { o.Artifacts = true },
		"artifacts group":      func(o *AgentOptions) { o.WriteCeiling = append(o.WriteCeiling, "artifacts") },
		"no ceiling":           func(o *AgentOptions) { o.WriteCeiling = nil },
		"ceiling with a comma": func(o *AgentOptions) { o.WriteCeiling = []string{"base,network"} },
		"unknown group":        func(o *AgentOptions) { o.WriteCeiling = []string{"everything"} },
		"no host guard":        func(o *AgentOptions) { o.HostGuard = false },
		"no transactions":      func(o *AgentOptions) { o.Transactions = false },
		"no ownership":         func(o *AgentOptions) { o.Ownership = false },
		"no container access":  func(o *AgentOptions) { o.ContainerAccess = false },
	} {
		t.Run(name, func(t *testing.T) {
			o := switchletOptions("ABC123")
			change(o)
			if _, err := AgentUnit(*o); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// The new option does not change the identity of a bundle without it, or
// every push switch would restart its agent with the next manager.
func TestSwitchletOptionKeepsOtherIdentities(t *testing.T) {
	raw, err := json.Marshal(AgentOptions{BindAddress: "0.0.0.0", Port: 1})
	if err != nil || strings.Contains(string(raw), "switchlet") {
		t.Fatalf("%s %v", raw, err)
	}
	raw, err = json.Marshal(journal{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"switchlet", "attempt", "unproven", "restoredReached"} {
		if strings.Contains(string(raw), name) {
			t.Fatalf("the journal of a push agent has the new field %s, which an older supervisor refuses", name)
		}
	}
}
