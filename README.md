# sonic-operator
[![REUSE status](https://api.reuse.software/badge/github.com/kubermatic-labs/sonic-operator)](https://api.reuse.software/info/github.com/kubermatic-labs/sonic-operator)
[![GitHub License](https://img.shields.io/static/v1?label=License&message=Apache-2.0&color=blue)](LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](https://makeapullrequest.com)

A Kubernetes-native operator for onboarding and managing bare-metal network switches.

## What it does
- Manages switches and interfaces as declarative Kubernetes resources.
- Deploys a switch agent on the device to read and enforce state.
- Serves ZTP scripts and ONIE installer artifacts for zero-touch provisioning.

## Components
- **Controller manager**: reconciles CRDs and updates status.
- **Switch agent**: runs on the switch as switchlet: it fetches the switch's configuration from kube-apiserver and applies it in a transaction.
- **Provisioning server**: serves ZTP scripts, enrollment and ONIE installers.

## CRDs
- `Switch`: physical switch and management connectivity.
- `SwitchInterface`: per-interface admin/operational state.
- `SwitchCredentials`: credentials (Secret-like schema).

## Docs
Start at `docs/README.md`.

## Installation

The operator is installed with Kustomize. There is no Helm chart and no release
bundle yet. The profile `config/install/switchlet` installs the manager, the
provisioning server and the CSR approver on Kubernetes 1.30 or later. It needs a
ConfigMap with the addresses of your site and a certificate first:

```sh
kubectl apply --server-side -k config/install/switchlet
```

If you come from a release that could push configuration to its switches, read
[docs/installation/remove-push.md](docs/installation/remove-push.md) first.

The full guide, with these values, the flags, optional components, upgrade and
uninstall, is
[docs/installation/kustomize.md](docs/installation/kustomize.md). To bring the
first switch under the operator, see
[docs/installation/first-switch.md](docs/installation/first-switch.md). To
build and deploy from a checkout, see
[docs/usage/getting-started.md](docs/usage/getting-started.md).

## Contributing
// TODO(user): Add detailed information on how you would like others to contribute to this project

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## Licensing

Copyright 2025 SAP SE or an SAP affiliate company and IronCore contributors. Please see our [LICENSE](LICENSE) for
copyright and license information. Detailed information including third-party components and their licensing/copyright
information is available [via the REUSE tool](https://api.reuse.software/info/github.com/kubermatic-labs/sonic-operator).

<p align="center"><img alt="Bundesministerium für Wirtschaft und Energie (BMWE)-EU funding logo" src="https://apeirora.eu/assets/img/BMWK-EU.png" width="400"/></p>
