# Architecture

`sonic-operator` is a Kubernetes operator that onboards and manages bare-metal
network switches running SONiC. This page describes what runs today.

## Components

| Component | Runs | Does |
| --- | --- | --- |
| Manager (`cmd/main.go`) | In the cluster, Deployment `sonic-operator-controller-manager` | Reconciles the custom resources, compiles each switch's `SwitchConfig`, and reports what the switches made of it. Serves ZTP and ONIE (the provisioning server) and switch enrollment. With `--deliver-switchconfig` it also delivers by push (deprecated). |
| CSR approver (`--enable-csr-approver`) | In the cluster, its own Deployment and ServiceAccount (`config/switch-access`) | Approves switch client certificates and writes per-switch RBAC. |
| Agent (`cmd/agent`) | On each switch | Runs as [switchlet](/usage/switchlet): it watches its own `SwitchConfig` in kube-apiserver and applies it locally. Reads and writes SONiC's Redis databases (CONFIG_DB, APPL_DB, STATE_DB, ASIC_DB) and the kernel, within its local write ceiling. It applies each `SwitchConfig` generation through its transaction engine. |
| Rollback watchdog (`cmd/host-recovery`) | On each switch, a systemd timer, independent of the agent | Rolls back a transaction that was not confirmed before its deadline, also when the agent crashed or hangs. |

## How a switch gets its configuration

```mermaid
flowchart LR
  User[User / GitOps] -->|device objects| API[kube-apiserver]
  API --> Manager
  Manager -->|compiles| SC[SwitchConfig<br/>sonic-switches]
  SC -->|watch, client certificate| Switchlet[Switchlet on the switch]
  Switchlet -->|transaction| DB[(CONFIG_DB)]
  Switchlet -->|status, Lease| API
  Watchdog[Rollback watchdog] -.->|deadline passed| DB
```

1. A new switch boots, runs the ZTP script of its `Switch` object and enrolls
   once: it redeems a single-use join token for a client certificate that lets it
   read its own objects only.
2. Device objects (`SwitchVRF`, `SwitchL3Interface`, `SwitchBGP`, ...) name
   their switch. Each is in `managementPolicy: Observe` (default) or `Manage`.
3. The manager compiles the objects of each switch into one `SwitchConfig` in the
   `sonic-switches` namespace. It never connects to the switch.
4. The switchlet watches its `SwitchConfig`. For each new generation it snapshots
   what the generation writes, journals it, applies, verifies, and confirms by
   writing its status over a new connection to kube-apiserver. Only a confirmed
   generation is saved to `config_db.json`; anything else is rolled back, by the
   switchlet or by the watchdog.
5. The switchlet reports `appliedGeneration`, the `Configured`, `Running` and
   `Persisted` conditions, and the device's facts, ports and neighbors in the
   status of the `SwitchConfig`. The manager copies them to the `Switch`, to the
   source objects, and to the `SwitchInterface` objects it creates.

Writes need two opt-ins: the object's `managementPolicy: Manage`, and the
switchlet's local write ceiling, which the cluster cannot raise.

To install: [Install with Kustomize](/installation/kustomize) and
[First switch](/installation/first-switch). In detail:
[Switchlet](/usage/switchlet). Why it is built this way:
[target architecture](/design/target-architecture-revised).

## Push delivery (deprecated)

Removed in the next release. A switch in `configDelivery: Push` works like this:

```mermaid
flowchart LR
  User[User / GitOps] -->|device objects| API[kube-apiserver]
  API --> Manager
  Manager -->|compiles| SC[SwitchConfig<br/>sonic-switches]
  Manager -->|gRPC, mTLS: ApplySwitchConfig| Agent[Agent on the switch]
  Agent -->|transaction| DB[(CONFIG_DB)]
  Watchdog[Rollback watchdog] -.->|deadline passed| DB
```

1. A `Switch` names the switch's management endpoint (`spec.management`).
   The manager dials the agent there, observes the device, and creates a
   `SwitchInterface` per interface it finds.
2. Device objects (`SwitchVRF`, `SwitchL3Interface`, `SwitchBGP`, ...) name
   their switch. Each is in `managementPolicy: Observe` (default) or `Manage`.
3. With `--enable-switchconfig-compiler`, the manager compiles the objects of
   each switch into one `SwitchConfig` in the `sonic-switches` namespace.
4. With `--deliver-switchconfig`, the manager sends each new generation to
   the agent. The agent snapshots what the generation writes, journals it,
   applies, verifies, and waits for the manager's confirmation over a new
   connection. Only a confirmed generation is saved to `config_db.json`;
   anything else is rolled back, by the agent or by the watchdog.
5. The manager reports `appliedGeneration` and the `Configured`, `Running` and
   `Persisted` conditions on the `SwitchConfig`, and `Applied` on each source
   object.

Writes need three opt-ins that must all agree: the manager's flags
(`--observe-only=false` and the `--allow-*` gate of the kind), the object's
`managementPolicy: Manage`, and the agent's local write ceiling, which the
manager cannot raise. Kinds that are not delivered through the `SwitchConfig`
(for example port breakout) are still written by their own reconcilers over
the same gRPC connection.

Install profiles for this model: [Install with Kustomize](/installation/push-delivery).
A walkthrough: [First switch](/installation/push-first-switch).

## Provisioning

The provisioning server (in the manager, off in observe-only mode) serves ZTP
scripts at `GET /ztp`, rendered from `Switch` objects with
`--ztp-mode=generated`, and ONIE installers. See
[Provisioning](/usage/provisioning).
