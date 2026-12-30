// SPDX-License-Identifier: Apache-2.0

// Package migration moves a switch from the agent of v0.2.0-beta.1
// (sonic-operator-agent) to the switchlet, without reinstalling SONiC. The
// switchlet and the ZTP script know nothing of the old names, except for the
// guard in the ZTP script: everything else about them is in this package.
//
// It only takes the old agent away. The switchlet is installed afterwards by the
// generated ZTP script, as on any other switch. CONFIG_DB and config_db.json are
// read, never written.
//
// What the old release installed is taken from its source (tag v0.2.0-beta.1:
// internal/ztp/switchlet_install.go and internal/ztp/templates) and is frozen
// here, together with the few journal fields that are read.
package migration

import (
	"path/filepath"
	"strings"
)

const (
	// FromVersion is the release this package migrates from.
	FromVersion = "v0.2.0-beta.1"

	// StateDir holds the state of a migration and the archive. It is on /host,
	// next to the journals: /etc and /var/lib belong to one SONiC image.
	StateDir = "/host/sonic-operator-agent-migration"
	// StateFile says how far a migration got. The guard of the ZTP script reads
	// its phase.
	StateFile = StateDir + "/state.json"

	archiveDir = StateDir + "/archive"

	// MarkerFile stays on /host for good, next to the journals, once the old agent
	// was taken off: the switch has run a switchlet. The ZTP script applies
	// spec.baseConfiguration only to a switch that has not, which it otherwise
	// sees from the transaction journal, and that goes into the archive.
	MarkerFile = "/host/sonic-operator-agent-migrated"

	// installationFile identifies the installation of a SONiC image. The units and
	// binaries belong to one image, and StateDir to all of them.
	installationFile = ztpDir + "/agent-migration"

	// LeftoverDir is a directory that the ZTP script of the old release always
	// created and nothing creates any more.
	LeftoverDir = vlanJournal

	// AgentUnitFile and AgentBinary are what the guard of the ZTP script looks
	// for.
	AgentUnitFile = "/etc/systemd/system/" + agentUnit
	AgentBinary   = "/usr/local/sbin/sonic-operator-agent"

	agentUnit      = "sonic-operator-agent.service"
	recoveryUnit   = "sonic-operator-host-recovery.service"
	recoveryTimer  = "sonic-operator-host-recovery.timer"
	supervisorUnit = "sonic-operator-artifact-supervisor.service"
	switchletUnit  = "sonic-operator-switchlet.service"

	unitDir          = "/etc/systemd/system/"
	recoveryBinary   = "/usr/local/sbin/sonic-operator-host-recovery"
	supervisorBinary = "/usr/local/sbin/sonic-operator-artifact-supervisor"
	switchletBinary  = "/usr/local/sbin/sonic-operator-switchlet"
	recoveryConfig   = "/etc/sonic/sonic-operator-host-recovery.json"
	hostProfile      = "/etc/sonic/sonic-operator-host-profile.json"
	switchletPolicy  = "/etc/sonic-operator-switchlet"

	ztpDir    = "/var/lib/sonic-operator"
	ztpRecord = ztpDir + "/ztp-installed"
	ztpLock   = ztpDir + "/.ztp-install.lock"

	credentials = ztpDir + "/switchlet"
	// clientFile holds the key of the switch and, once it enrolled, its certificate.
	clientFile = credentials + "/client.pem"

	transactionJournal = "/host/sonic-operator-transaction-journal"
	networkJournal     = "/host/sonic-operator-network-journal"
	hostJournal        = "/host/sonic-operator-host-journal"
	vlanJournal        = "/host/sonic-operator-vlan-journal"
	breakoutJournal    = "/host/sonic-operator-breakout-journal"
	ownershipDir       = "/host/sonic-operator-switchconfig-ownership"
	supervisorState    = "/host/sonic-operator-artifacts"
	hostUnits          = "/var/lib/sonic-operator-host-units"
	commandRecord      = "/host/sonic-operator-switchlet-commands"

	interfacesDropIns = unitDir + "interfaces-config.service.d"
	savedConfig       = "/etc/sonic/config_db.json"
)

// item is a file or directory of the old release.
type item struct {
	path string
	// required: the old ZTP script always installed it. Without it the
	// installation is not one this package knows.
	required bool
	// keep: the item is archived, and stays where it is as well.
	//
	// The watchdog binary: once the agent set the management MAC address, a
	// drop-in of interfaces-config.service runs it at every boot
	// (--apply-boot-mac), so without it the management interface would not come
	// up. The ZTP script replaces it. The host profile describes the SONiC image,
	// not the agent.
	keep bool
}

// items are the files and directories of the old release, in the order they are
// removed. The unit goes last: as long as it is there, the ZTP script refuses.
var items = []item{
	{path: unitDir + recoveryTimer, required: true},
	{path: unitDir + recoveryUnit, required: true},
	{path: recoveryConfig, required: true},
	{path: unitDir + supervisorUnit},
	{path: supervisorBinary},
	{path: "/etc/sonic-operator-agent"},
	{path: "/etc/sonic-operator/enrollment"},
	{path: credentials},
	{path: supervisorState},
	{path: "/host/sonic-operator-artifact-content"},
	{path: ownershipDir},
	{path: vlanJournal},
	{path: breakoutJournal},
	{path: networkJournal, required: true},
	{path: hostJournal, required: true},
	{path: transactionJournal, required: true},
	{path: ztpDir + "/ztp-restart-switchlet"},
	{path: ztpDir + "/ztp-restart-supervisor"},
	{path: ztpDir + "/ztp-host-unit-refused"},
	{path: recoveryBinary, required: true, keep: true},
	{path: hostProfile, keep: true},
	{path: ztpRecord, required: true, keep: true},
	{path: AgentUnitFile + ".d"},
	{path: AgentBinary, required: true},
	{path: AgentUnitFile, required: true},
}

// untouched are the names with the operator's prefix that a switch of the old
// release may have as well, and that the migration leaves alone: they mean the
// same to the switchlet.
var untouched = []string{
	StateDir,
	MarkerFile,
	installationFile,
	// The ids of the Reboot requests that ran: none of them may run again.
	commandRecord,
	ztpDir + "/switchlet-commands",
	// The lock of config saves and the switchlet's scratch files.
	hostUnits,
	ztpDir,
	ztpLock,
	"/etc/sonic-operator",
	"/etc/sonic-operator/credentials",
	// The management address and MAC address SONiC boots with.
	"/etc/sonic/sonic-operator-management.json",
	// spec.nextBootMode InstallOS.
	unitDir + "sonic-operator-onie-install.service",
}

// nameGlobs find everything on the switch that has the operator's name.
var nameGlobs = []string{
	"/usr/local/sbin/sonic-operator-*",
	unitDir + "sonic-operator-*",
	"/etc/sonic/sonic-operator-*",
	"/etc/sonic-operator*",
	"/etc/sonic-operator/*",
	"/host/sonic-operator-*",
	"/var/lib/sonic-operator*",
	ztpDir + "/*",
}

// newNames are the names that only a release after FromVersion installs.
var newNames = []string{switchletBinary, unitDir + switchletUnit, unitDir + switchletUnit + ".d", switchletPolicy}

func isKnown(path string) bool {
	for _, i := range items {
		if i.path == path {
			return true
		}
	}
	for _, p := range untouched {
		if p == path {
			return true
		}
	}
	return strings.HasPrefix(path, ztpDir+"/ztp-install.") && filepath.Dir(path) == ztpDir
}

// oldFlags are the paths the unit of the old agent has to name: other journals
// would not be looked at.
var oldFlags = map[string]string{
	"transaction-journal-dir":     transactionJournal,
	"network-journal-dir":         networkJournal,
	"host-journal-dir":            hostJournal,
	"vlan-authority-journal-dir":  vlanJournal,
	"breakout-journal-dir":        breakoutJournal,
	"switchconfig-ownership-file": ownershipDir + "/ownership.json",
	"switchlet-credentials-dir":   credentials,
	"host-unit-dir":               hostUnits,
}

// optionalOldFlags may be left out: their default is the value.
var optionalOldFlags = map[string]string{
	"switchlet-command-record-dir": commandRecord,
	"switchlet-bootstrap-file":     "/etc/sonic-operator/enrollment/bootstrap.json",
}

// oldRecoveryConfig is the recovery configuration the old ZTP script writes.
type oldRecoveryConfig struct {
	JournalDir            string `json:"journalDir"`
	RedisAddress          string `json:"redisAddress"`
	VLANJournalDir        string `json:"vlanJournalDir,omitempty"`
	BreakoutJournalDir    string `json:"breakoutJournalDir,omitempty"`
	NetworkJournalDir     string `json:"networkJournalDir,omitempty"`
	TransactionJournalDir string `json:"transactionJournalDir,omitempty"`
}

var wantRecoveryConfig = oldRecoveryConfig{
	JournalDir: hostJournal, RedisAddress: "127.0.0.1:6379", VLANJournalDir: vlanJournal,
	BreakoutJournalDir: breakoutJournal, NetworkJournalDir: networkJournal, TransactionJournalDir: transactionJournal,
}
