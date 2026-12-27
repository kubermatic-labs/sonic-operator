// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

// SwitchletOptions make the generated unit run the agent as switchlet: it
// receives its generations from kube-apiserver with the certificate of its
// enrollment, and serves no gRPC. A switchlet always runs with the
// transaction engine, the ownership record, the container socket and the
// FleetHostV2 watchdog, so AgentOptions must set HostGuard, Transactions,
// Ownership, ContainerAccess and WriteCeiling, and none of the listener and
// deprecated write options.
type SwitchletOptions struct {
	// SerialNumber is the serial number the join token is bound to
	// (Switch spec.serialNumber).
	SerialNumber string `json:"serialNumber"`
}

// Fixed switch paths of the switchlet, the ones its first installation by ZTP
// uses. An upgrade must find the credentials of the enrollment there.
const (
	SwitchletCredentialsDir = "/var/lib/sonic-operator/switchlet"
	SwitchletHostUnitDir    = "/var/lib/sonic-operator-host-units"
	agentUnitPath           = "etc/systemd/system/sonic-operator-agent.service"
	agentExecStart          = "ExecStart=/usr/local/sbin/sonic-operator-agent "
)

// switchletSerial is a serial number that needs no quoting in a systemd unit.
var switchletSerial = regexp.MustCompile(`^[A-Za-z0-9._:/+-]{1,128}$`)

// switchletCeiling is the write ceiling of a switchlet unit. It has no
// deprecated flags to intersect with, so it may permit any group but
// artifacts: a switchlet does not serve artifact operations.
func (o AgentOptions) switchletCeiling() (ceiling.Ceiling, error) {
	for _, g := range o.WriteCeiling {
		if strings.TrimSpace(g) != g || strings.Contains(g, ",") {
			return ceiling.Ceiling{}, fmt.Errorf("invalid typed agent options: writeCeiling group %q is not a table group", g)
		}
	}
	c, err := ceiling.Parse(strings.Join(o.WriteCeiling, ","))
	if err != nil {
		return ceiling.Ceiling{}, fmt.Errorf("invalid typed agent options: a switchlet needs writeCeiling: %w", err)
	}
	if c.Allows(ceiling.Artifacts) {
		return ceiling.Ceiling{}, fmt.Errorf("invalid typed agent options: writeCeiling group artifacts has no use for a switchlet, which serves no artifact operations; remove it")
	}
	return c, nil
}

// switchletUnit generates the unit of a switchlet.
func switchletUnit(o AgentOptions) ([]byte, error) {
	if !switchletSerial.MatchString(o.Switchlet.SerialNumber) {
		return nil, fmt.Errorf("invalid typed agent options: switchlet.serialNumber must be 1 to 128 letters, digits and . _ : / + - only")
	}
	if o.BindAddress != "" || o.Port != 0 || o.ReadOnly || o.VLANAuthority || o.Breakout || o.Network || o.FRRMigration || o.TrafficPolicy || o.Redundancy || o.HostConfig || o.Artifacts {
		return nil, fmt.Errorf("invalid typed agent options: a switchlet serves no gRPC and takes its write groups from writeCeiling only; remove bindAddress, port, readOnly and the other write options")
	}
	if !o.HostGuard || !o.Transactions || !o.Ownership || !o.ContainerAccess {
		return nil, fmt.Errorf("invalid typed agent options: a switchlet requires hostGuard, switchConfigTransactions, switchConfigOwnership and sonicContainerAccess")
	}
	c, err := o.switchletCeiling()
	if err != nil {
		return nil, err
	}
	args := strings.Join([]string{
		"--switchlet",
		"--switchlet-serial-number=" + o.Switchlet.SerialNumber,
		"--switchlet-credentials-dir=" + SwitchletCredentialsDir,
		"--write-ceiling=" + c.String(),
		"--switchconfig-transactions",
		"--transaction-journal-dir=" + host.FleetTransactionJournalDir,
		"--network-journal-dir=/host/sonic-operator-network-journal",
		"--vlan-authority-journal-dir=/host/sonic-operator-vlan-journal",
		"--breakout-journal-dir=/host/sonic-operator-breakout-journal",
		"--host-journal-dir=/host/sonic-operator-host-journal",
		"--switchconfig-ownership-file=" + OwnershipFile,
		"--sonic-container-socket=" + ContainerSocket,
		"--host-unit-dir=" + SwitchletHostUnitDir,
		// The switchlet proves an upgrade to the supervisor only with this
		// flag; the unit that ZTP writes does not have it.
		"--artifact-reservation-v1=true",
	}, " ")
	return []byte(`[Unit]
Description=SONiC operator agent (switchlet)
After=network.target database.service docker.service sonic-operator-host-recovery.timer sonic-operator-artifact-supervisor.service
RequiresMountsFor=/host

[Service]
Type=simple
User=root
Group=root
UMask=0077
Environment=GOMEMLIMIT=384MiB
MemoryHigh=512M
MemoryMax=768M
ExecStartPre=/bin/mkdir -p -m 0700 ` + OwnershipDir + `
` + agentExecStart + args + `
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`), nil
}

// runsSwitchlet reports whether unit starts the agent as switchlet, whoever
// wrote it.
func runsSwitchlet(unit []byte) bool {
	for _, line := range strings.Split(string(unit), "\n") {
		if strings.HasPrefix(line, agentExecStart) && slices.ContainsFunc(strings.Fields(line), func(a string) bool {
			return a == "--switchlet" || a == "--switchlet=true"
		}) {
			return true
		}
	}
	return false
}

// releaseSwitchletOptions reads the options back out of a generated switchlet
// unit. Like releaseAgentOptions it accepts only the exact generated bytes.
func releaseSwitchletOptions(unit []byte) (AgentOptions, error) {
	o := AgentOptions{HostGuard: true, Transactions: true, Ownership: true, ContainerAccess: true, Switchlet: &SwitchletOptions{}}
	f := flag.NewFlagSet("switchlet", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var writeCeiling string
	f.StringVar(&o.Switchlet.SerialNumber, "switchlet-serial-number", "", "")
	f.StringVar(&writeCeiling, "write-ceiling", "", "")
	for _, name := range []string{"switchlet", "switchconfig-transactions", "artifact-reservation-v1"} {
		f.Bool(name, false, "")
	}
	for _, name := range []string{"switchlet-credentials-dir", "transaction-journal-dir", "network-journal-dir", "vlan-authority-journal-dir", "breakout-journal-dir", "host-journal-dir", "switchconfig-ownership-file", "sonic-container-socket", "host-unit-dir"} {
		f.String(name, "", "")
	}
	for _, line := range strings.Split(string(unit), "\n") {
		if args, ok := strings.CutPrefix(line, agentExecStart); ok && f.Parse(strings.Fields(args)) != nil {
			return o, errForeignSwitchletUnit
		}
	}
	o.WriteCeiling = strings.Split(writeCeiling, ",")
	generated, err := AgentUnit(o)
	if err != nil || !bytes.Equal(generated, unit) {
		return o, errForeignSwitchletUnit
	}
	return o, nil
}

// errForeignSwitchletUnit refuses to replace a switchlet the supervisor did
// not install: its unit could not be restored from typed options. Kept within
// MaxReasonBytes, so that SafeReason passes it on.
var errForeignSwitchletUnit = fmt.Errorf("the installed switchlet unit is not the generated one, for example written by ZTP or by hand; upgrade this switch by running ZTP again with the new switchlet artifact")

// validateSwitchletSet checks the recovery set of an agent that is, or
// becomes, a switchlet. It is the binary and the unit: a switchlet has no
// listener and its credentials belong to its enrollment, which no artifact
// replaces.
func validateSwitchletSet(policy Policy, agent map[string]stagedPlan) error {
	binary, unit := agent["AgentBinary"], agent["AgentUnit"]
	if !runsSwitchlet(unit.file.Data) || !runsSwitchlet(unit.previous) {
		return fmt.Errorf("an agent is not changed between push and switchlet by an artifact; reprovision the switch")
	}
	if len(agent) != 2 || binary.file.Slot == "" {
		return fmt.Errorf("the recovery set of a switchlet is AgentBinary and AgentUnit only")
	}
	old, err := releaseSwitchletOptions(unit.previous)
	if err != nil {
		return err
	}
	next, err := releaseSwitchletOptions(unit.file.Data)
	if err != nil {
		return err
	}
	if next.Switchlet.SerialNumber != old.Switchlet.SerialNumber {
		return fmt.Errorf("the serial number of an installed switchlet cannot change; reprovision the switch")
	}
	if ValidateAgentRelease(policy, Digest(binary.file.Data)) != nil || ValidateAgentRelease(policy, Digest(binary.previous)) != nil {
		return fmt.Errorf("candidate or fallback is outside accepted release floor")
	}
	return nil
}

// validateSwitchletBundle checks a bundle whose agent is a switchlet.
func (b Bundle) validateSwitchletBundle() error {
	if len(b.Files) != 1 || b.Files[0].Slot != "AgentBinary" {
		return fmt.Errorf("a switchlet bundle carries exactly the slot AgentBinary")
	}
	if b.RetireLegacyHook || (b.Activation != "" && b.Activation != "AgentRestart") {
		return fmt.Errorf("a switchlet bundle is activated by AgentRestart only")
	}
	return nil
}
