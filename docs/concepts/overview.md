# Overview

sonic-operator is a Kubernetes-native, declarative operator for onboarding and managing the lifecycle of bare-metal network switches running SONiC.

## Components
- **Controller manager** runs in the cluster, compiles the custom resources of each switch into its `SwitchConfig` and maintains their status.
- **Switch agent** runs on the switch as [switchlet](/usage/switchlet): it fetches the `SwitchConfig` from kube-apiserver and applies it in a transaction.
- **Provisioning server** serves ZTP scripts, enrollment and ONIE installer artifacts.
- **Rollback watchdog** runs on the switch, independent of the agent, and rolls back a change that was not confirmed in time.
- **Artifact supervisor** (optional) runs on the switch and [upgrades the switchlet](/site-artifacts#switchlet-upgrade).
- **CSR approver** gives each enrolled switch access to its own objects only.

## Reconciliation flow
1. You create a `Switch` resource that represents a physical switch. The switch installs itself with the ZTP script made from it, and enrolls.
2. The switchlet reports the device, its ports and neighbors. The manager copies them to the `Switch` and creates `SwitchInterface` resources for the ports.
3. You create resources such as `SwitchVRF` with `managementPolicy: Manage`. The manager compiles them into the `SwitchConfig`.
4. The switchlet applies each generation, verifies it, and saves it once kube-apiserver has its confirmation; otherwise it is rolled back.
5. The manager reports the result on the resources.

## Safe defaults
Resources default to `managementPolicy: Observe`, which leaves the configuration of the switch alone. The local write ceiling of the switchlet limits what the cluster can change. The manager starts with `--observe-only=true`, without its provisioning server.

## Provisioning flow
- ZTP scripts are generated from the matching `Switch` object and served at `GET /ztp`.
- ONIE installers are served from a configured directory at the HTTP root (`/`).
- The provisioning server runs embedded in the manager.
