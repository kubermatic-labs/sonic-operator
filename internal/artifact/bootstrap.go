// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/releaseinfo"
)

const bootstrapState = "/host/sonic-operator-artifact-bootstrap"
const supervisorPath = "usr/local/sbin/sonic-operator-artifact-supervisor"
const supervisorUnitPath = "etc/systemd/system/sonic-operator-artifact-supervisor.service"
const bootstrapPolicyPath = "etc/sonic-operator-agent/artifact-baseline.json"
const SupervisorUnit = `# SPDX-License-Identifier: Apache-2.0
[Unit]
Description=Durable SONiC artifact recovery supervisor
After=local-fs.target
Before=sonic-operator-agent.service syncd.service swss.service pmon.service rc-local.service platform-modules-z9100.service
RequiresMountsFor=/host

[Service]
Type=notify
NotifyAccess=main
ExecStart=/usr/local/sbin/sonic-operator-artifact-supervisor
Restart=always
RestartSec=2
User=root
Group=root
UMask=0077
Environment=GOMEMLIMIT=512MiB
MemoryHigh=768M
MemoryMax=1G
RuntimeDirectory=sonic-operator-artifacts
RuntimeDirectoryMode=0700

[Install]
WantedBy=multi-user.target
`

type Bootstrap struct {
	HostRecovery     *HostRecoveryBootstrap `json:"hostRecovery,omitempty"`
	SupervisorSHA256 string                 `json:"supervisorSHA256"`
	Supervisor       []byte                 `json:"supervisor,omitempty"`
	PolicySHA256     string                 `json:"policySHA256"`
	Policy           []byte                 `json:"policy,omitempty"`
	UnitSHA256       string                 `json:"unitSHA256"`
	// MigrationFrom is the policy SHA-256 of the approved predecessor
	// (SwitchArtifactSpec.BootstrapMigrationFrom). It lets EnsureBootstrap
	// replace exactly that owner record. It is an approval, not content, and
	// does not enter the bundle identity.
	MigrationFrom string `json:"migrationFrom,omitempty"`
}

func (b Bootstrap) Validate(content bool) error {
	if err := b.HostRecovery.Validate(content); err != nil {
		return err
	}
	if !shaPattern.MatchString(b.SupervisorSHA256) || !shaPattern.MatchString(b.PolicySHA256) || b.UnitSHA256 != Digest([]byte(SupervisorUnit)) {
		return fmt.Errorf("invalid immutable bootstrap identity")
	}
	if b.MigrationFrom != "" && (!shaPattern.MatchString(b.MigrationFrom) || b.MigrationFrom == b.PolicySHA256) {
		return fmt.Errorf("invalid bootstrap migration predecessor")
	}
	if content && (Digest(b.Supervisor) != b.SupervisorSHA256 || Digest(b.Policy) != b.PolicySHA256) {
		return fmt.Errorf("bootstrap content identity mismatch")
	}
	if content {
		var policy Policy
		if Decode(b.Policy, &policy) != nil {
			return fmt.Errorf("invalid bootstrap policy")
		}
		requiresImportedReader := false
		if b.HostRecovery != nil {
			p, err := host.ValidateNativeProfile(b.HostRecovery.Profile)
			if err != nil {
				return err
			}
			requiresImportedReader = p.ImportedMACEnvironment != ""
		}
		if requiresImportedReader {
			if len(policy.AgentBuilds) == 0 || len(policy.AgentBuilds) > 16 {
				return fmt.Errorf("imported native unit reader policy required")
			}
			for hash, build := range policy.AgentBuilds {
				if !shaPattern.MatchString(hash) || !releaseinfo.SupportsImportedMACUnit(build) {
					return fmt.Errorf("accepted agent lacks imported native unit reader")
				}
			}
		}
		// Even without a host profile, an old supervisor cannot read a policy
		// declaring the ninth capability. Inspect its actual payload before any
		// bootstrap ownership or payload publication, not its agent policy entry.
		for _, build := range policy.AgentBuilds {
			requiresImportedReader = requiresImportedReader || slices.Contains(build.Capabilities, releaseinfo.ImportedMACUnit)
		}
		if requiresImportedReader {
			caps, err := releaseinfo.BinaryCapabilities(b.Supervisor)
			if err != nil || !slices.Contains(caps, releaseinfo.ImportedMACUnit) {
				return fmt.Errorf("bootstrap requires qualified supervisor imported native unit reader")
			}
		}
	}
	return nil
}

type bootstrapRecord struct {
	HostSHA256       string `json:"hostSHA256,omitempty"`
	Owner            string `json:"owner"`
	Target           string `json:"target"`
	Baseline         string `json:"baseline"`
	SupervisorSHA256 string `json:"supervisorSHA256"`
	PolicySHA256     string `json:"policySHA256"`
	UnitSHA256       string `json:"unitSHA256"`
	Pending          bool   `json:"pending"`
}

func (e *Engine) verifyBootstrap(owner, target string, b *Bootstrap) error {
	raw, _, err := e.read(bootstrapState[1:] + "/owner.json")
	if err != nil {
		return fmt.Errorf("bootstrap has no durable Kubernetes owner")
	}
	var record bootstrapRecord
	if Decode(raw, &record) != nil || record.Owner != owner || record.Target != target || record.Baseline != e.Policy.Baseline || record.Pending {
		return fmt.Errorf("bootstrap ownership verification failed")
	}
	if b != nil && (record.SupervisorSHA256 != b.SupervisorSHA256 || record.PolicySHA256 != b.PolicySHA256 || record.UnitSHA256 != b.UnitSHA256) {
		return fmt.Errorf("declared bootstrap differs from installed owner")
	}
	if b != nil && record.HostSHA256 != b.HostRecovery.identity() {
		return fmt.Errorf("immutable host baseline differs")
	}
	if record.HostSHA256 != "" {
		r, err := host.CheckInstallationReceipt(func(p string) ([]byte, error) {
			raw, mode, err := e.read(strings.TrimPrefix(p, "/"))
			want := fs.FileMode(0644)
			if p == host.RecoveryReceiptFile || p == host.RecoveryConfigFile || p == host.RecoveryProfileFile || strings.HasPrefix(p, host.RecoveryBootstrapDir+"/content/") {
				want = 0600
			}
			if strings.HasPrefix(p, "/usr/local/sbin/") {
				want = 0755
			}
			if err == nil && mode != want {
				return nil, fmt.Errorf("host installation mode drift")
			}
			return raw, err
		}, true)
		if err != nil || r.Owner != owner || r.Target != target || r.SuiteSHA256 != record.HostSHA256 {
			return fmt.Errorf("confirmed host bootstrap required")
		}
	}
	for _, f := range []struct {
		path, hash string
		mode       fs.FileMode
	}{{supervisorPath, record.SupervisorSHA256, 0755}, {supervisorUnitPath, record.UnitSHA256, 0644}, {bootstrapPolicyPath, record.PolicySHA256, 0600}} {
		data, mode, err := e.read(f.path)
		if err != nil || Digest(data) != f.hash || mode != f.mode {
			return fmt.Errorf("declared immutable bootstrap drift")
		}
	}
	return nil
}
