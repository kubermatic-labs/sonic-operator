# Upgrading from a release with push delivery

v0.2.0-beta.1 removes push delivery: the manager opens no connection to a switch
any more. v0.2.0-alpha.1 is the last release that has it. Every switch fetches
its configuration from kube-apiserver through its [switchlet](/usage/switchlet).
This page is for installations that come from v0.2.0-alpha.1 or older. A new
installation starts with [Install with Kustomize](/installation/kustomize).

## Before the upgrade

Do these steps while v0.2.0-alpha.1 still runs. It can still talk to the
push-managed switches; the new release cannot.

### 1. Upgrade to v0.2.0-alpha.1 and list the push-managed switches

If you run an older release, upgrade to
[v0.2.0-alpha.1](https://github.com/kubermatic-labs/sonic-operator/releases/tag/v0.2.0-alpha.1)
first: older releases do not have the check and the base configuration that
step 2 uses. Then list the delivery of every `Switch`:

```sh
kubectl get switches -o custom-columns='NAME:.metadata.name,DELIVERY:.spec.configDelivery,SWITCHLET:.status.conditions[?(@.type=="SwitchletConnected")].reason'
```

| `DELIVERY` | `SWITCHLET` | The switch is |
| --- | --- | --- |
| `Push` or `<none>` | any | push-managed. Push is the default of v0.2.0-alpha.1, which does not fill in the field. |
| `Switchlet` | `SwitchletDeliveryDisabled` | push-managed: the manager runs without `--enable-switchlet-delivery` and ignores the field. |
| `Switchlet` | another reason | set to the switchlet. `LeaseRenewed` means that its switchlet is connected. |

Set the field to `Push` on every switch with `SwitchletDeliveryDisabled` that was
not installed with a switchlet. Do it before you enable
`--enable-switchlet-delivery` for step 2, and before the upgrade:

```sh
kubectl patch switch <name> --type=merge -p '{"spec":{"configDelivery":"Push"}}'
```

Otherwise the manager takes the switch for one with a switchlet: it stops
configuring it, and the new release does not report it as `PushRemoved`. You need
not set the field where it is empty: the new release
[recognizes such a switch](#a-switch-that-is-still-set-to-push).

### 2. Move every switch to the switchlet

Follow [Moving a switch to the switchlet](/usage/switchlet-migration) for every
push-managed switch of step 1, up to and including the step that removes the
finalizers. It installs the switch again. Use the `kubectl sonic` of
v0.2.0-alpha.1 for its check: the new one does not know the removed kinds and
says nothing about them.

A switch that you do not move keeps running with the configuration it has, but
nothing configures it any more; see
[A switch that is still set to push](#a-switch-that-is-still-set-to-push).

### 3. Delete the objects of the removed kinds

`SwitchFRRMigration` and `SwitchPortBreakout` are gone. What replaces them is part
of the base configuration that a switch is installed with:
`spec.baseConfiguration.frrMode` and `spec.baseConfiguration.breakouts` of the
`Switch`. Copy what you need, then delete the objects while the old manager runs,
so that it removes their finalizers. Deleting them changes no switch.

```sh
kubectl get switchfrrmigrations,switchportbreakouts -o yaml > removed-kinds.yaml
kubectl delete switchfrrmigrations,switchportbreakouts --all --wait=true
```

If an object stays because of its finalizer and its switch was reinstalled or is
gone, remove the finalizer:

```sh
kubectl patch switchfrrmigration <name> --type=merge -p '{"metadata":{"finalizers":null}}'
```

Then delete the two CRDs. `kubectl apply` of the new release does not do it, and
the new release does not need them:

```sh
kubectl delete crd switchfrrmigrations.sonic.k8c.io switchportbreakouts.sonic.k8c.io
```

Deleting a CRD deletes the objects that are left of it. Nothing else deletes
them: if you skip this step, they stay in the cluster and have no effect.

### 4. Replace authoritative VLANs

`SwitchVLAN.spec.reconcilePolicy: Authoritative` is gone. Such a `SwitchVLAN` was
never part of a `SwitchConfig`. Delete it with `deletionPolicy: Orphan` and create
one with `reconcilePolicy: Owned`; the migration guide of step 2 describes it.
`Owned` removes the members that the switch added for the operator, and keeps
others.

### 5. Save and delete file-based SwitchArtifacts

A `SwitchArtifact` or `SwitchArtifactRollout` that declares files (`files`,
`bootstrap`, `agent`) worked only through the manager's connection. Save the
objects and the binaries they name: the API server drops these fields once the
new CRDs are applied. Then delete the objects. That changes nothing on a switch.

```sh
kubectl get switchartifacts,switchartifactrollouts -A -o yaml > switchartifacts.yaml
kubectl get switchartifacts,switchartifactrollouts -A \
  -o jsonpath='{range .items[?(@.spec.files)]}{.kind}{" "}{.metadata.namespace}{"/"}{.metadata.name}{"\n"}{end}{range .items[?(@.spec.template.files)]}{.kind}{" "}{.metadata.namespace}{"/"}{.metadata.name}{"\n"}{end}'
```

What the files did is now part of the installation of the switch; only the
switchlet is still replaced on a running switch, see
[Switchlet releases](/site-artifacts). An object that you leave holds back no
other switch. It is `Ready=False` with the reason `PushRemoved`, a rollout is
`Degraded` with `InvalidSpec`, and both can be deleted at any time. ConfigMaps and
Secrets with the content are not deleted; remove them when you no longer need
them.

### 6. Check for finalizers of push delivery

```sh
kubectl get $(kubectl api-resources --api-group=sonic.k8c.io --verbs=list -o name | paste -sd,) -A \
  -o jsonpath='{range .items[*]}{.kind}{"/"}{.metadata.name}{" "}{.metadata.finalizers}{"\n"}{end}' |
  grep -E 'network-recovery|vlan-authority'
```

The list should be empty. See
[Finalizers of push delivery](#finalizers-of-push-delivery) for what is left.

### 7. Remove flags, environment and files

Take the [removed flags](#removed-flags) out of the manager's Deployment and out
of the units or containers of agents you start yourself. The profiles
`config/install/observe-only` and `config/install/push-managed` and the
component `agent-client-cert-manager` are gone: base your overlay on
`config/install/switchlet`. After the upgrade you can delete the client
certificate of the manager (`SONIC_AGENT_TLS_*`) and the PKI that issued it, and
close the agents' port 50051.

## Upgrade

Install the new release as in [Install with Kustomize](/installation/kustomize).
Then check:

```sh
kubectl sonic status
kubectl get switches -o custom-columns='NAME:.metadata.name,STATE:.status.state,SUPPORTED:.status.conditions[?(@.type=="DeliverySupported")].reason'
```

`SUPPORTED` is empty for a switch that is delivered by its switchlet, and
`PushRemoved` for one that is still set to push.

## A switch that is still set to push

The new manager treats a `Switch` as push-managed if

- `spec.configDelivery` is `Push`, or
- the field is not set, and an earlier manager handled the `Switch`: its status
  says `Push`, or it has the operator's finalizer or a `status.state` but no word
  about the delivery. The latter is what a `Switch` of v0.2.0-alpha.1 or older
  looks like if nobody set the field.

It never takes such a switch for a switchlet. It reports it and leaves everything
else alone:

- The `Switch` is `Failed`, with the condition `DeliverySupported=False`, reason
  `PushRemoved`. The manager writes an event and an error line to its log once per
  start. `kubectl sonic status` shows `PushRemoved` as the delivery.
- Its `SwitchConfig`, its Secret and its objects stay as they are. The objects
  are `Compiled=False` and `Ready=False` with the reason `PushRemoved`.
- Other switches are not affected. It is no member of a staged rollout. Its MLAG
  peer waits, as for a peer without a `SwitchMLAG`.
- The switch keeps its configuration, and an old agent on it keeps running
  without a manager that calls it.

The API server accepts no new `Push`. A stored one can be edited and deleted.

The way out is the reinstallation:
[Moving a switch to the switchlet](/usage/switchlet-migration) from its step 3.
Do not just set the field to `Switchlet`: no switchlet runs there.

## Finalizers of push delivery

Push delivery put `sonic.k8c.io/network-recovery` and
`sonic.k8c.io/vlan-authority` on objects. They say that the journals on the switch
may hold an operation that was not finished. The new manager cannot ask the
switch, so it never removes them. An object with one of them works, but cannot be
deleted; its condition `Ready` has the reason `SwitchletRecoveryPending` or
`SwitchletAuthorityPending` and says what to do:

- The switch was reinstalled: `kubectl sonic reprovision finalizers <switch>`
  shows the objects, and removes the finalizers with `--yes`.
- The switch is gone: remove the finalizer by hand with `kubectl patch`, as
  above.

The annotations `sonic.k8c.io/network-target`, `sonic.k8c.io/network-request` and
`sonic.k8c.io/host-target` have no effect any more.

## Removed flags

The manager and the agent do not start with a removed flag; the error names each
one and what replaces it. Neither changes a switch in that state: the old pod
keeps running during a rolling update, and a switch keeps its configuration.

### Manager

| Flag | Instead |
| --- | --- |
| `--deliver-switchconfig` | Nothing. Every switch fetches its `SwitchConfig`; `--enable-switchconfig-compiler` writes it. |
| `--enable-switchlet-delivery`, `--switchconfig-recovery-on-switch`, `--switchconfig-ownership` | Nothing. The switchlet always works this way. |
| `--allow-network-config`, `--allow-traffic-policy`, `--allow-redundancy`, `--allow-host-config` | The write ceiling of each switchlet: `--switchlet-write-ceiling` of the manager sets it for switches that ZTP installs from then on. |
| `--allow-artifacts` | `--allow-switchlet-upgrades`, for a new version of the switchlet. Files change with a new installation of the switch. |
| `--allow-authoritative-vlans` | `reconcilePolicy: Owned`. |
| `--allow-breakout` | `spec.baseConfiguration.breakouts`, applied when the switch is installed. |
| `--allow-frr-migration` | `spec.baseConfiguration.frrMode`, applied when the switch is installed. |

The environment variables `SONIC_AGENT_TLS_CERT_FILE`, `SONIC_AGENT_TLS_KEY_FILE`,
`SONIC_AGENT_TLS_CA_FILE` and `SONIC_AGENT_TLS_SERVER_NAME` are ignored.

`--observe-only` stays. It holds back the provisioning server and
`SwitchArtifact`s, not a switchlet.

### Agent

A switchlet that ZTP installed has none of these flags in its unit. They are in the
units and containers of push-managed switches, which are installed again anyway.

| Flag | Instead |
| --- | --- |
| `--port`, `--bind-address`, `--tls-cert-file`, `--tls-key-file`, `--tls-client-ca-file` | Nothing. The agent opens no port. |

`--switchlet` is required: an agent that was started for push delivery does not
become a switchlet with a new binary. It stops with an error instead, and the
switch keeps its configuration. `--read-only` and the `--allow-*` flags of the agent
are deprecated as before; use `--write-ceiling`.

## What is gone

- Reading a switch before managing it: `managementPolicy: Observe` means "do not
  touch". The switchlet writes nothing the object names, and does not report on
  it. `kubectl sonic show` and `kubectl sonic diff` read a switch on request.
- `status.observed` of the objects, `status.gatewayVerified` and `status.recovery`
  of `SwitchManagement` and `SwitchSystem`, a verdict in `RuntimeReady`, and the adoption digests
  that showed a conflict before the first write. A conflict fails the generation,
  which the switch rolls back; the message names the object.
- Reading every object again each minute. `kubectl sonic diff` compares a switch
  with its `SwitchConfig` on request.
- `spec.management.port` and `spec.management.credentials` of a `Switch` have no
  effect and need not be set.
- Changing port breakouts or the FRR mode of a running switch.
- `SwitchBGP.spec.mode: Traditional`. The switchlet applies every `SwitchBGP` as
  `Unified`; on a switch in the other mode the generation is refused or rolled back.
- Replacing files, units and certificates of a running switch with `SwitchArtifact`,
  except the switchlet itself.
- Membership control over VLAN members that the operator did not add.
