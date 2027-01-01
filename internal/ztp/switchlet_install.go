// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/config/switchlet/profiles"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/nativeprog"
)

const (
	// switchletBinary and switchletUnit are where a release is
	// installed too: only one switchlet can run on a switch, and the script
	// refuses files at these paths that it did not write.
	switchletBinary = "/usr/local/sbin/sonic-operator-switchlet"
	switchletUnit   = "sonic-operator-switchlet.service"
	// switchletHostUnitDir holds the save lock the script's hostname save
	// shares with the switchlet.
	switchletHostUnitDir = artifact.SwitchletHostUnitDir

	// switchletCredentialsDir holds the switchlet's key and certificate. The
	// switchlet does not create it.
	switchletCredentialsDir = artifact.SwitchletCredentialsDir

	// DefaultSwitchletWriteCeiling is the local write ceiling of a switchlet
	// the generated script installs.
	DefaultSwitchletWriteCeiling = "base,network"
)

// SwitchletInstall is what the generated ZTP script installs on a switch:
// the switchlet (cmd/switchlet) and the independent
// rollback watchdog (cmd/host-recovery), without which the switchlet refuses
// to apply, and optionally the artifact supervisor. All are single binaries,
// pinned by digest.
type SwitchletInstall struct {
	Switchlet enrollment.SwitchletArtifact
	Watchdog  enrollment.SwitchletArtifact
	// Supervisor is the artifact supervisor (cmd/artifact-supervisor), with
	// which the switch takes switchlet releases declared in its
	// SwitchArtifact. Zero installs none.
	Supervisor enrollment.SwitchletArtifact
	// WriteCeiling is the switchlet's --write-ceiling.
	WriteCeiling string
	// Commands starts the switchlet with --switchlet-commands: it then runs
	// the requests of the switch's SwitchCommand.
	Commands bool
}

// Validate checks everything that does not depend on the switch.
func (i *SwitchletInstall) Validate() error {
	artifacts := map[string]enrollment.SwitchletArtifact{"switchlet": i.Switchlet, "watchdog": i.Watchdog}
	if i.Supervisor != (enrollment.SwitchletArtifact{}) {
		artifacts["supervisor"] = i.Supervisor
	}
	for name, a := range artifacts {
		u, err := url.Parse(a.URL)
		// The parse error repeats the URL, which may hold a credential.
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("the %s artifact URL must be an http or https URL", name)
		}
		if u.User != nil {
			return fmt.Errorf("the %s artifact URL must not contain a user name or password: every switch reads it from its ZTP script", name)
		}
		if !artifactDigest.MatchString(a.Digest) {
			return fmt.Errorf("%s artifact digest %q is not sha256:<64 lower-case hex digits>", name, a.Digest)
		}
	}
	c, err := ceiling.Parse(i.WriteCeiling)
	if err != nil {
		return fmt.Errorf("switchlet write ceiling: %w", err)
	}
	if !c.Allows(ceiling.Base) || !c.Allows(ceiling.Network) {
		return fmt.Errorf("switchlet write ceiling %s must permit base and network: the switchlet applies SwitchConfig generations", c)
	}
	for _, g := range []ceiling.Group{ceiling.FRRMigration, ceiling.AuthoritativeVLANs, ceiling.Artifacts} {
		if c.Allows(g) {
			return fmt.Errorf("switchlet write ceiling group %s has no use for a switchlet; remove it", g)
		}
	}
	return nil
}

var (
	artifactDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// unitSafeSerial is a serial number that needs no quoting in a systemd
	// ExecStart line.
	unitSafeSerial = regexp.MustCompile(`^[A-Za-z0-9._:/+-]+$`)
)

type generatedInstallData struct {
	Serial        string
	Switchlet     generatedArtifact
	Watchdog      generatedArtifact
	Profiles      []generatedProfile
	NeedsProfile  bool
	JournalDirs   []string
	TxnJournal    string
	BootstrapDir  string
	ConfigFile    string
	ProfileFile   string
	WatchdogUnit  string
	WatchdogTimer string
	SwitchletUnit string
	// Files are the watchdog's generated files, by the name the script
	// stages them as, and Unit is the switchlet's.
	Files []generatedFile
	Unit  generatedFile
	// DownloadCA is a base64-encoded PEM CA bundle that the downloads trust
	// in addition to the switch's system trust store. Empty adds none.
	DownloadCA string
	// Supervisor is nil when none is installed.
	Supervisor *generatedSupervisor
	// SupervisorJournal is read whether or not this run installs one.
	SupervisorJournal string
	// WatchdogUpgradeJournal is the supervisor's, for the watchdog.
	WatchdogUpgradeJournal string
}

// generatedSupervisor is the artifact supervisor of the script.
type generatedSupervisor struct {
	Artifact    generatedArtifact
	UnitName    string
	Unit        generatedFile
	Policy      generatedFile
	Placeholder string
}

// policyImage stands for the digest of the switch's SONiC image, which only
// the script knows.
const policyImage = "@IMAGE@"

type generatedArtifact struct {
	URL, Display, SHA256, Path, Program string
}

type generatedFile struct {
	Name, Path, Mode, Encoded string
}

type generatedProfile struct {
	Name, ImageSHA256, SHA256, Encoded string
}

// switchletInstallData is what the script needs to install the switchlet on
// sw; nil when it does not install one. skipped says why a switch that is
// delivered by its switchlet gets none.
func switchletInstallData(sw *networkingv1alpha1.Switch, install *SwitchletInstall) (data *generatedInstallData, skipped string, err error) {
	if install == nil || sw.Spec.ProvisioningGeneration <= 0 {
		return nil, "", nil
	}
	for _, c := range sw.Spec.Containers {
		if runsSwitchlet(c) {
			return nil, fmt.Sprintf("spec.containers entry %s already runs the switchlet; the switchlet and its rollback watchdog are not installed. Remove the container to let ZTP install them", c.Name), nil
		}
	}
	if !unitSafeSerial.MatchString(sw.Spec.SerialNumber) {
		return nil, "", fmt.Errorf("installing the switchlet needs spec.serialNumber, of letters, digits and . _ : / + - only; it is %q", sw.Spec.SerialNumber)
	}
	cfg, err := host.FleetRecoveryConfigFor(host.FleetLayoutV2)
	if err != nil {
		return nil, "", err
	}
	config, err := host.EncodeRecoveryConfig(cfg)
	if err != nil {
		return nil, "", err
	}
	known, err := hostProfiles()
	if err != nil {
		return nil, "", err
	}
	c, err := ceiling.Parse(install.WriteCeiling)
	if err != nil {
		return nil, "", err
	}
	encode := base64.StdEncoding.EncodeToString
	unit := switchletServiceUnit(cfg, sw.Spec.SerialNumber, c.String(), install.Commands)
	var supervisor *generatedSupervisor
	if install.Supervisor.URL != "" {
		// An upgrade replaces only a unit that the supervisor generates.
		unit, err = artifact.SwitchletUnit(artifact.UnitOptions{HostGuard: true, Transactions: true, Ownership: true, ContainerAccess: true,
			WriteCeiling: strings.Split(c.String(), ","), Switchlet: &artifact.SwitchletOptions{SerialNumber: sw.Spec.SerialNumber, Commands: install.Commands}})
		if err != nil {
			return nil, "", err
		}
		policy, err := artifact.ProvisionedPolicy(policyImage, strings.TrimPrefix(install.Switchlet.Digest, "sha256:"))
		if err != nil {
			return nil, "", err
		}
		supervisor = &generatedSupervisor{
			Artifact: newGeneratedArtifact(install.Supervisor, artifact.SupervisorFile, "sonic-operator-artifact-supervisor"),
			UnitName: path.Base(artifact.SupervisorUnitFile), Placeholder: policyImage,
			Unit:   generatedFile{"supervisor.service", artifact.SupervisorUnitFile, "0644", encode([]byte(artifact.SupervisorUnit))},
			Policy: generatedFile{"policy", artifact.PolicyFile, "0600", encode(policy)},
		}
	}
	return &generatedInstallData{
		Supervisor:             supervisor,
		SupervisorJournal:      artifact.StateDir + "/journal.json",
		WatchdogUpgradeJournal: artifact.WatchdogJournalFile,
		Serial:                 sw.Spec.SerialNumber,
		Switchlet:              newGeneratedArtifact(install.Switchlet, switchletBinary, "sonic-operator-switchlet"),
		Watchdog:               newGeneratedArtifact(install.Watchdog, host.RecoveryBinaryFile, "sonic-operator-host-recovery"),
		Profiles:               known,
		NeedsProfile:           c.Allows(ceiling.Host),
		JournalDirs: []string{cfg.JournalDir, cfg.NetworkJournalDir,
			cfg.TransactionJournalDir, artifact.OwnershipDir, switchletHostUnitDir, switchletCredentialsDir},
		TxnJournal:    cfg.TransactionJournalDir,
		BootstrapDir:  host.RecoveryBootstrapDir,
		ConfigFile:    host.RecoveryConfigFile,
		ProfileFile:   host.RecoveryProfileFile,
		WatchdogUnit:  path.Base(host.RecoveryServiceFile),
		WatchdogTimer: path.Base(host.RecoveryTimerFile),
		SwitchletUnit: switchletUnit,
		Files: []generatedFile{
			{"config", host.RecoveryConfigFile, "0600", encode(config)},
			{"watchdog.service", host.RecoveryServiceFile, "0644", encode(host.RecoveryServiceUnit())},
			{"watchdog.timer", host.RecoveryTimerFile, "0644", encode(host.RecoveryTimerUnit())},
		},
		Unit: generatedFile{"switchlet.service", "/etc/systemd/system/" + switchletUnit, "0644", encode(unit)},
	}, "", nil
}

// runsSwitchlet reports whether the container's arguments start the switchlet
// with -switchlet.
func runsSwitchlet(c networkingv1alpha1.Container) bool {
	return slices.ContainsFunc(slices.Concat(c.Command, c.Args), func(a string) bool {
		name, value, set := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "switchlet" {
			return false
		}
		on, err := strconv.ParseBool(value)
		return !set || err != nil || on
	})
}

// newGeneratedArtifact keeps the URL's query out of what the script prints:
// a presigned URL carries its credential there.
func newGeneratedArtifact(a enrollment.SwitchletArtifact, file, program string) generatedArtifact {
	display := "its URL"
	if u, err := url.Parse(a.URL); err == nil {
		display = (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
	}
	return generatedArtifact{URL: a.URL, Display: display, SHA256: strings.TrimPrefix(a.Digest, "sha256:"), Path: file, Program: program}
}

// hostProfiles returns the qualified host profiles of this release.
func hostProfiles() ([]generatedProfile, error) {
	names, err := fs.Glob(profiles.FS, "*.json")
	if err != nil {
		return nil, err
	}
	var out []generatedProfile
	for _, name := range names {
		raw, err := profiles.FS.ReadFile(name)
		if err != nil {
			return nil, err
		}
		if _, err := host.ValidateNativeProfile(raw); err != nil {
			return nil, fmt.Errorf("host profile %s: %w", name, err)
		}
		var p host.NativeProfile
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("host profile %s: %w", name, err)
		}
		out = append(out, generatedProfile{Name: name, ImageSHA256: p.ImageSHA256, SHA256: artifact.Digest(raw), Encoded: base64.StdEncoding.EncodeToString(raw)})
	}
	return out, nil
}

// switchletServiceUnit is the systemd unit of the switchlet. Its journals
// are exactly those of the FleetHostV2 watchdog: the switchlet refuses to start
// next to a watchdog that watches others.
func switchletServiceUnit(cfg host.RecoveryConfig, serial, writeCeiling string, commands bool) []byte {
	args := []string{
		switchletBinary,
		"--switchlet",
		"--switchlet-serial-number=" + serial,
		"--switchlet-credentials-dir=" + switchletCredentialsDir,
		"--write-ceiling=" + writeCeiling,
		"--switchconfig-transactions",
		"--transaction-journal-dir=" + cfg.TransactionJournalDir,
		"--network-journal-dir=" + cfg.NetworkJournalDir,
		"--host-journal-dir=" + cfg.JournalDir,
		"--switchconfig-ownership-file=" + artifact.OwnershipFile,
		"--sonic-container-socket=" + artifact.ContainerSocket,
		"--host-unit-dir=" + switchletHostUnitDir,
	}
	if commands {
		args = append(args, artifact.SwitchletCommandsFlag)
	}
	return []byte(`[Unit]
Description=SONiC operator switchlet
After=network.target database.service docker.service sonic-operator-host-recovery.timer
RequiresMountsFor=/host

[Service]
Type=simple
User=root
Group=root
UMask=0077
Environment=GOMEMLIMIT=384MiB
MemoryHigh=512M
MemoryMax=768M
ExecStart=` + strings.Join(args, " ") + `
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`)
}

// switchletSaveLock is the save lock of an installed switchlet.
var switchletSaveLock = path.Join(switchletHostUnitDir, nativeprog.ConfigSaveLock)
