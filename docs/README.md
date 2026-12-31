# Documentation

This directory contains the documentation for sonic-operator.

## Getting started
- [Quickstart](quickstart.md): where to start.
- [Install with Kustomize](installation/kustomize.md): the install profile, the values of your site, upgrade and uninstall. [There is no Helm chart](installation/helm.md).
- [First switch](installation/first-switch.md): installing SONiC and the switchlet on a switch.
- [Install the switchlet over SSH](installation/existing-switch.md): for a switch that runs SONiC already.

## Concepts
- [Architecture](architecture.md): components, and how a switch gets its configuration.
- [Overview](concepts/overview.md): the reconciliation flow and the safe defaults in short.
- [Resources](concepts/resources.md): all custom resources at a glance.
- [API reference](api-reference/api.md): every field, generated from the Go types.

## Switches
- [Provisioning](usage/provisioning.md): ZTP scripts, enrollment, base configuration and ONIE installers.
- [The switchlet](usage/switchlet.md): how it fetches and applies its `SwitchConfig`, and what it reports.
- [Switchlet reference](usage/switchlet-reference.md): flags, files and the transaction engine.

## Configuration
- [Layer-2 VLANs](usage/vlans.md)
- [Network resources](usage/network-resources.md): port channels, VRFs, Layer-3 interfaces and static routes.
- [LAG and Layer 3](usage/lag-l3-mappings.md): how they map to SONiC's tables and daemons.
- [BGP and DHCP relay](usage/bgp-relay.md)
- [Host resources](usage/host-resources.md): management and system settings.
- [ACL and QoS](usage/traffic-policy.md)
- [Buffers](usage/buffers.md): buffer pools, profiles, PG and queue bindings, and TC-to-PG maps.
- [MLAG and EVPN/VXLAN resources](usage/redundancy.md): the resources, and how MLAG is applied.
- [MLAG](usage/mlag.md): the native backend, its build manifest and test results.
- [EVPN/VXLAN](usage/evpn-vxlan.md)
- [EVPN/VXLAN hardware compatibility](usage/evpn-hardware-qualification.md)
- [Tenant intent](usage/intent.md): `VPC`, `Subnet`, `VPCPeering` and `External`.

## Operations
- [Staged rollout](usage/staged-rollout.md): releasing configuration to a fabric in batches.
- [Pausing a switch](usage/switch-pause.md)
- [Switchlet releases](site-artifacts.md): upgrading the switchlet of one switch or of the fleet.
- [Operator commands and kubectl sonic](usage/switchcommand.md)

## Development
- [Getting started](usage/getting-started.md): build and deploy from a checkout.
- [Development workflow](development/dev-workflow.md): build, lint, test and docs generation.
- [Virtual lab](../test/vlab/README.md): the operator against SONiC virtual machines.
- [Releasing](development/releasing.md): how a release is made, what it contains and how to verify it.
- [REUSE compliance](development/reuse.md): license checks.

## Design
These documents record decisions. The pages above describe what the operator does today.
- [Target architecture](design/target-architecture-revised.md)
- [Upgrading the rollback watchdog](design/watchdog-upgrade.md)
- [API identities for containers on the switch](design/container-identities.md): a draft, not implemented.
- [Driver interface of the transaction engine](design/driver-interface.md): a draft, not implemented.
- [Operational L2 EVPN/VXLAN design](operational-l2-evpn-design.md)
- [Spike: Kubernetes mechanics](design/spikes/k8s-mechanics.md)
