// SPDX-License-Identifier: Apache-2.0
package artifact

// bootstrapState is where a SwitchArtifact of an earlier release recorded that
// it owns the supervisor. Such a switch takes no release; see verifyProvisioned.
const bootstrapState = "/host/sonic-operator-artifact-bootstrap"
const supervisorPath = "usr/local/sbin/sonic-operator-artifact-supervisor"
const supervisorUnitPath = "etc/systemd/system/sonic-operator-artifact-supervisor.service"
const bootstrapPolicyPath = "etc/sonic-operator-switchlet/artifact-baseline.json"

// SupervisorUnit is compared with the installed unit byte for byte: a change
// makes every installed supervisor refuse releases until ZTP runs again.
const SupervisorUnit = `# SPDX-License-Identifier: Apache-2.0
[Unit]
Description=Durable SONiC artifact recovery supervisor
After=local-fs.target
Before=sonic-operator-switchlet.service syncd.service swss.service pmon.service rc-local.service platform-modules-z9100.service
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
