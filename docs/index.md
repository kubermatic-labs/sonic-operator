# Sonic Operator

Kubernetes operator for SONiC switches: install, configure and upgrade switches
with Kubernetes resources.

- [Getting started](quickstart.md)
- [API reference](api-reference/api.md)

## Features

- **Declarative configuration.** Describe ports, VLANs, routing, overlays and
  policies as resources. The manager compiles them into one `SwitchConfig` per
  switch.
- **The switch fetches its configuration.** An agent on each switch, the
  [switchlet](usage/switchlet.md), watches kube-apiserver. Nothing in the cluster
  connects to a switch.
- **Transactions with rollback.** A change is saved only after the switch verified
  and confirmed it.
- **Provisioning.** ZTP scripts, enrollment and ONIE installers for new switches.
- **Staged rollouts.** Release configuration and switchlet versions in batches.

See [README.md](README.md) for an overview of all documentation pages.
