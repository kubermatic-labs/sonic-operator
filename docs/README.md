# Documentation

This directory contains the documentation for sonic-operator.

## Getting started
- `quickstart.md`: where to start.
- `installation/kustomize.md`: installation with the kustomize install profile (`installation/helm.md`: there is no chart).
- `installation/first-switch.md`: bringing the first switch under the operator.
- `installation/existing-switch.md`: installing the switchlet over SSH on a switch that runs SONiC already.
- `installation/remove-push.md`: upgrading from a release with push delivery.
- `architecture.md`: components and high-level flow.

## Concepts
- `concepts/overview.md`: architecture, components, and reconciliation flow.
- `concepts/resources.md`: all custom resources at a glance.

## Usage
- `usage/getting-started.md`: build and deploy from a checkout, for development.
- `usage/provisioning.md`: ZTP scripts and ONIE installer delivery.
- `usage/agent.md`: the flags, files and engine of the agent on the switch.
- `usage/switchlet.md`: the switchlet, which fetches the SwitchConfig of its switch and applies it.
- `usage/switchlet-migration.md`: moving a push-managed switch of an older release to the switchlet by reinstalling it.
- `usage/switchcommand.md`: operator commands through SwitchCommand, and the kubectl sonic plugin.
- `usage/vlans.md`: Layer-2 VLANs.
- `usage/network-resources.md`: system, management, VRF, port channel, Layer-3 and static route resources.
- `usage/host-resources.md`: host-level switch resources.
- `usage/lag-l3-mappings.md`: LAG and Layer-3 mappings.
- `usage/bgp-relay.md`: BGP and DHCP relay.
- `usage/traffic-policy.md`: ACL and QoS.
- `usage/buffers.md`: buffer pools, profiles, PG/queue bindings and TC-to-PG maps.
- `usage/redundancy.md`: redundancy.
- `usage/mlag.md`: MLAG.
- `usage/evpn-vxlan.md`: EVPN/VXLAN.
- `usage/evpn-hardware-qualification.md`: EVPN hardware qualification.

## Development
- `development/dev-workflow.md`: build, lint, test, and docs generation.
- `development/reuse.md`: REUSE compliance and license checks.
