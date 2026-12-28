# sonic-operator
[![REUSE status](https://api.reuse.software/badge/github.com/kubermatic-labs/sonic-operator)](https://api.reuse.software/info/github.com/kubermatic-labs/sonic-operator)
[![GitHub License](https://img.shields.io/static/v1?label=License&message=Apache-2.0&color=blue)](LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](https://makeapullrequest.com)

A Kubernetes-native operator that installs, configures and upgrades bare-metal
network switches running [SONiC](https://sonicfoundation.dev/).

> **Status:** pre-release. The API is `v1alpha1`, and releases can contain breaking
> changes. Every [release](https://github.com/kubermatic-labs/sonic-operator/releases)
> so far is a pre-release for tests on bench switches, not for production use. The
> operator is tested in a [virtual lab](test/vlab/README.md) on SONiC 202511; the
> installation of a switch has not run on hardware yet.

## What it does

- **Configures switches from Kubernetes resources**: ports, VLANs, port channels,
  VRFs, Layer-3 interfaces, static routes, BGP, DHCP relay, ACLs, QoS, MLAG,
  EVPN/VXLAN, and management and system settings. The page of each feature lists
  its limits.
- **Applies each change as a transaction.** The switch verifies a change and
  confirms it to kube-apiserver before it saves it. Without the confirmation it rolls
  the change back, also when the agent crashed.
- **Changes only what you ask for.** Objects default to `managementPolicy: Observe`,
  which leaves the switch alone, and a local write ceiling on each switch limits
  what the cluster can change.
- **Installs switches** with ZTP scripts made from their `Switch` objects, and
  serves ONIE installers.
- **Rolls out in batches**: configuration across a `Fabric`, and new versions of the
  agent across the fleet.

## How it works

Every switch runs an agent, the *switchlet*. It enrolls once for a client certificate,
watches its own `SwitchConfig` in kube-apiserver and applies it locally, the way a
kubelet does. The manager compiles your resources into that `SwitchConfig` and never
connects to a switch.

| Component | Runs | Does |
| --- | --- | --- |
| Manager | In the cluster | Compiles the resources of each switch into its `SwitchConfig` and reports the result. Serves ZTP scripts, enrollment and ONIE installers. |
| CSR approver | In the cluster | Approves the certificates of the switches and gives each one access to its own objects only. |
| Switchlet | On each switch | Applies the `SwitchConfig` and reports the device, its ports and neighbors. |
| Rollback watchdog | On each switch | Rolls back a change that was not confirmed in time, independent of the switchlet. |
| Artifact supervisor (optional) | On each switch | Installs a new switchlet version, and restores the previous one if the new one does not work. |
| `kubectl sonic` | On your machine | Shows the status of the switches. With [commands turned on](docs/usage/switchcommand.md) on a switch, it also compares the switch with its configuration and runs a fixed set of commands there. |

See [Architecture](docs/architecture.md) for the details.

## Resources

The API group is `sonic.k8c.io/v1alpha1`.

| Purpose | Kinds |
| --- | --- |
| Switches and ports | `Switch`, `SwitchInterface` |
| Network | `SwitchVLAN`, `SwitchPortChannel`, `SwitchVRF`, `SwitchL3Interface`, `SwitchStaticRoute`, `SwitchBGP`, `SwitchBGPPeer`, `SwitchDHCPRelay` |
| Overlay and redundancy | `SwitchVXLANTunnel`, `SwitchVLANVNI`, `SwitchEVPN`, `SwitchEVPNPeer`, `SwitchMLAG` |
| Traffic policy | `SwitchACLPolicy`, `SwitchACLBinding`, `SwitchQoSMap`, `SwitchQoSBinding`, `SwitchScheduler`, `SwitchBufferPool`, `SwitchBufferProfile`, `SwitchBufferPG`, `SwitchBufferQueue` |
| Host settings | `SwitchSystem`, `SwitchManagement` |
| Fabric and tenants | `Fabric`, `VPC`, `Subnet`, `VPCPeering`, `External` |
| Operations | `SwitchCommand`, `SwitchArtifact`, `SwitchArtifactRollout` |
| Written by the manager | `SwitchConfig` |

See [Resources](docs/concepts/resources.md) and the
[API reference](docs/api-reference/api.md).

## Installation

The operator is installed with Kustomize; there is no Helm chart. The profile
`config/install/switchlet` installs the manager, the provisioning server and the
CSR approver on Kubernetes 1.30 or later. It first needs a ConfigMap with the
addresses of your site and a certificate:

```sh
kubectl apply --server-side -k config/install/switchlet
```

1. [Install with Kustomize](docs/installation/kustomize.md): the values of your site,
   flags, optional components, upgrade and uninstall.
2. Bring in a switch: [First switch](docs/installation/first-switch.md) installs SONiC
   and erases the switch. [Install the switchlet over
   SSH](docs/installation/existing-switch.md) keeps a switch that runs SONiC already.

To build and deploy from a checkout, see
[Getting started](docs/usage/getting-started.md).

## Documentation

[docs/README.md](docs/README.md) lists every page.

## Contributing

Pull requests go against `main`. [AGENTS.md](AGENTS.md) describes the repository, the
safety rules for changes that reach a switch, and what a pull request must contain.
[Development workflow](docs/development/dev-workflow.md) covers build, lint and tests.
Run `make help` for all `make` targets.

## Licensing

Copyright 2025 SAP SE or an SAP affiliate company and IronCore contributors. Please see our [LICENSE](LICENSE) for
copyright and license information. Detailed information including third-party components and their licensing/copyright
information is available [via the REUSE tool](https://api.reuse.software/info/github.com/kubermatic-labs/sonic-operator).

<p align="center"><img alt="Bundesministerium für Wirtschaft und Energie (BMWE)-EU funding logo" src="https://apeirora.eu/assets/img/BMWK-EU.png" width="400"/></p>
