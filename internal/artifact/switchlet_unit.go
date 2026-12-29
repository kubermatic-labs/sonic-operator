// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

// SwitchletOptions make the generated unit run the switchlet: it
// receives its generations from kube-apiserver with the certificate of its
// enrollment. A switchlet always runs with the
// transaction engine, the ownership record, the container socket and the
// FleetHostV2 watchdog, so UnitOptions must set HostGuard, Transactions,
// Ownership, ContainerAccess and WriteCeiling.
type SwitchletOptions struct {
	// SerialNumber is the serial number the join token is bound to
	// (Switch spec.serialNumber).
	SerialNumber string `json:"serialNumber"`
	// Commands runs the requests of the switch's SwitchCommand
	// (--switchlet-commands). Omitted when off, so that the identity of a
	// release without it stays what earlier supervisors recorded.
	Commands bool `json:"commands,omitempty"`
}

// Fixed switch paths of the switchlet, the ones its first installation by ZTP
// uses. An upgrade must find the credentials of the enrollment there.
const (
	SwitchletCredentialsDir = "/var/lib/sonic-operator/switchlet"
	SwitchletHostUnitDir    = "/var/lib/sonic-operator-host-units"
	// SwitchletCommandsFlag is in a unit only when commands are on.
	SwitchletCommandsFlag = "--switchlet-commands"
	switchletBinaryPath   = "usr/local/sbin/sonic-operator-switchlet"
	switchletUnitPath     = "etc/systemd/system/sonic-operator-switchlet.service"
	switchletExecStart    = "ExecStart=/usr/local/sbin/sonic-operator-switchlet "
)

// switchletSerial is a serial number that needs no quoting in a systemd unit.
var switchletSerial = regexp.MustCompile(`^[A-Za-z0-9._:/+-]{1,128}$`)

// switchletCeiling is the write ceiling of a switchlet unit. It may permit any
// group but artifacts: a switchlet does not serve artifact operations.
func (o UnitOptions) switchletCeiling() (ceiling.Ceiling, error) {
	for _, g := range o.WriteCeiling {
		if strings.TrimSpace(g) != g || strings.Contains(g, ",") {
			return ceiling.Ceiling{}, fmt.Errorf("invalid typed switchlet options: writeCeiling group %q is not a table group", g)
		}
	}
	c, err := ceiling.Parse(strings.Join(o.WriteCeiling, ","))
	if err != nil {
		return ceiling.Ceiling{}, fmt.Errorf("invalid typed switchlet options: a switchlet needs writeCeiling: %w", err)
	}
	if c.Allows(ceiling.Artifacts) {
		return ceiling.Ceiling{}, fmt.Errorf("invalid typed switchlet options: writeCeiling group artifacts has no use for a switchlet, which serves no artifact operations; remove it")
	}
	return c, nil
}

// SwitchletUnit generates the unit of a switchlet.
func SwitchletUnit(o UnitOptions) ([]byte, error) {
	if o.Switchlet == nil || !switchletSerial.MatchString(o.Switchlet.SerialNumber) {
		return nil, fmt.Errorf("invalid typed switchlet options: switchlet.serialNumber must be 1 to 128 letters, digits and . _ : / + - only")
	}
	if o.noListener != (noListener{}) {
		return nil, fmt.Errorf("invalid typed switchlet options: a switchlet has no listener; remove bindAddress and port")
	}
	if !o.HostGuard || !o.Transactions || !o.Ownership || !o.ContainerAccess {
		return nil, fmt.Errorf("invalid typed switchlet options: a switchlet requires hostGuard, switchConfigTransactions, switchConfigOwnership and sonicContainerAccess")
	}
	c, err := o.switchletCeiling()
	if err != nil {
		return nil, err
	}
	args := []string{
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
	}
	if o.Switchlet.Commands {
		args = append(args, SwitchletCommandsFlag)
	}
	return []byte(`[Unit]
Description=SONiC operator switchlet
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
` + switchletExecStart + strings.Join(args, " ") + `
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`), nil
}

// releaseSwitchletOptions reads the options back out of a generated switchlet
// unit. It accepts only the exact generated bytes, which excludes drop-ins and
// shell commands.
func releaseSwitchletOptions(unit []byte) (UnitOptions, error) {
	o := UnitOptions{HostGuard: true, Transactions: true, Ownership: true, ContainerAccess: true, Switchlet: &SwitchletOptions{}}
	f := flag.NewFlagSet("switchlet", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var writeCeiling string
	f.StringVar(&o.Switchlet.SerialNumber, "switchlet-serial-number", "", "")
	f.StringVar(&writeCeiling, "write-ceiling", "", "")
	f.BoolVar(&o.Switchlet.Commands, "switchlet-commands", false, "")
	for _, name := range []string{"switchlet", "switchconfig-transactions", "artifact-reservation-v1"} {
		f.Bool(name, false, "")
	}
	for _, name := range []string{"switchlet-credentials-dir", "transaction-journal-dir", "network-journal-dir", "vlan-authority-journal-dir", "breakout-journal-dir", "host-journal-dir", "switchconfig-ownership-file", "sonic-container-socket", "host-unit-dir"} {
		f.String(name, "", "")
	}
	for _, line := range strings.Split(string(unit), "\n") {
		if args, ok := strings.CutPrefix(line, switchletExecStart); ok && f.Parse(strings.Fields(args)) != nil {
			return o, errForeignSwitchletUnit
		}
	}
	o.WriteCeiling = strings.Split(writeCeiling, ",")
	generated, err := SwitchletUnit(o)
	if err != nil || !bytes.Equal(generated, unit) {
		return o, errForeignSwitchletUnit
	}
	return o, nil
}

// errForeignSwitchletUnit refuses to replace a switchlet the supervisor did
// not install: its unit could not be restored from typed options. Kept within
// MaxReasonBytes, so that SafeReason passes it on.
var errForeignSwitchletUnit = fmt.Errorf("the installed switchlet unit is not the generated one, for example written by ZTP or by hand; upgrade this switch by running ZTP again with the new switchlet artifact")
