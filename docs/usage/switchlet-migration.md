# Moving a switch to the switchlet

A switch that the manager configured by push is moved to its
[switchlet](switchlet.md) by installing SONiC again. There is no takeover in
place: the switchlet refuses a switch whose journals hold push records
(`PushDeliveryState`).

This page is a part of [Upgrading from a release with push
delivery](/installation/remove-push). Move every switch while v0.2.0-alpha.1
still runs: it is the last release that can talk to a push-managed switch.
Everything here that needs push delivery works only there. Step 1 of that page
lists the switches that are left. A switch that was not moved in time can only
be reinstalled, from [step 3](#3-reinstall-the-switch).

The reinstall erases the switch. It is out of service from step 3 until its
switchlet applied the SwitchConfig in step 4. Move one switch at a time, see
[Order in the fleet](#order-in-the-fleet).

## Before you start

- The manager runs with `--enable-switchconfig-compiler` and
  `--enable-enrollment`, and the CSR approver is deployed. v0.2.0-alpha.1 also
  needs `--enable-switchlet-delivery`, which is off by default there; without it
  the manager ignores `configDelivery: Switchlet`. Later releases do not have this
  flag and do not start with it.
- The provisioning server serves the SONiC installer and the ZTP script, and
  the four artifact flags are set, so that ZTP [installs the
  switchlet](provisioning.md#installing-the-switchlet). Its write ceiling
  (`--switchlet-write-ceiling`, default `base,network`) covers what the switch
  needs: `redundancy` for VXLAN and EVPN, `traffic-policy` for ACLs, QoS and
  buffers, `host` for management and system settings.
- You have `kubectl sonic` of v0.2.0-alpha.1, and console access to the switch.
  The `kubectl sonic` of later releases does not know the removed kinds and says
  nothing about them.

## 1. Check the switch

```sh
kubectl sonic reprovision check leaf-01
```

The command only reads the cluster. It runs the switchlet's own translation on
the SwitchConfig and looks at every object of the switch. It exits with 2 while
there is a blocker. Solve blockers **while the switch is still delivered by push**: afterwards the manager no
longer connects to it.

| Found | What to do |
| --- | --- |
| `Authoritative` SwitchVLAN | Set `deletionPolicy: Orphan`, delete it, wait until it is gone, and create a SwitchVLAN with `reconcilePolicy: Owned` for the same VLAN. The policy cannot be changed in place. |
| `SwitchPortBreakout` | Add its port and mode to `spec.baseConfiguration.breakouts` of the Switch, which [breaks out the port at first boot](provisioning.md#port-breakouts), and delete the object; the ports stay until the reinstall. The check names an entry that differs from the object. |
| `SwitchFRRMigration` | Delete it, wait until it is gone, and set `spec.baseConfiguration.frrMode: Unified` on the Switch. |
| Egress ACLs, BGP passwords, more EVPN peers or L2VNIs than the [limits](switchlet.md#vxlan-evpn-and-dhcp-relay) | The switch cannot move while it needs them. |
| An object that is not in the SwitchConfig | Solve the reason its `Compiled` condition gives, or the reinstalled switch does not get it. |
| `SwitchMLAG` (warning) | The MLAG of the pair is down until both switches are moved. See [Order in the fleet](#order-in-the-fleet). |

The check cannot see the switch. Configuration that is not in the cluster is
lost: objects with `managementPolicy: Observe` only describe it, and what was
configured by hand is recorded nowhere. Keep a copy and compare it with the
SwitchConfig:

```sh
ssh admin@leaf-01 sudo cat /etc/sonic/config_db.json > leaf-01-config_db.json
kubectl get switchconfig -n sonic-switches leaf-01 -o yaml > leaf-01-switchconfig.yaml
```

The first file can hold passwords. Keep it private.

## 2. Drain the switch (optional)

The peers can stay `Up`: the reinstalled switch
[enables them itself](switchlet.md#vxlan-evpn-and-dhcp-relay) once the rest of
its first generation is in effect.

Without draining, the neighbors find out that the switch is gone when the link
goes down or the BGP hold timer ends, and traffic is lost until then. To move the
traffic away first, set every `SwitchBGPPeer` of the switch to
`adminState: Down`, and wait until push delivery applied it and the neighbors
use other paths. Set the peers back to `Up` after the reboot into ONIE in step 3
and before the switch enrolls; the first generation then brings them up. If you
set them later, that is one more generation.

## 3. Reinstall the switch

Change the Switch in one step, right before the reboot, because it opens the
[provisioning window](provisioning.md#enrollment) (30 minutes by default). Use
the current `provisioningGeneration` plus one, or 1 if it is not set:

```sh
kubectl patch switch leaf-01 --type=merge -p '{"spec": {
  "configDelivery": "Switchlet",
  "provisioningGeneration": 1,
  "serialNumber": "ABC1234567",
  "macAddress": "aa:bb:cc:00:00:01",
  "ztp": {"sourceAddress": "2001:db8:100::11"},
  "baseConfiguration": {"frrMode": "Unified"}
}}'
```

Leave `frrMode` out if the switch runs no BGP. The patch keeps the `breakouts`
you added in step 1. Without them the reinstalled switch has the default ports
of its platform, and a SwitchConfig that uses other ports is refused. They
cannot be changed later without another reinstall
([#158](https://github.com/kubermatic-labs/sonic-operator/issues/158)). Remove the push agent
from `spec.containers`, or ZTP starts it again. Do not set
`nextBootMode: InstallOS`: every later reboot would install SONiC again.

Then boot the switch into ONIE install mode, from its boot menu or, on a platform
that boots with GRUB, on the switch:

```sh
sudo mkdir -p /onieboot && sudo mount LABEL=ONIE-BOOT /onieboot
sudo grub-editenv /onieboot/grub/grubenv set onie_mode=install
sudo grub-editenv /host/grub/grubenv set next_entry=ONIE
sudo reboot
```

ONIE installs SONiC, SONiC runs the ZTP script, and the script sets the base
configuration, installs and starts the switchlet and saves the configuration
([First boot](provisioning.md#first-boot)). If a step fails, nothing is saved
and ZTP runs the script again. If the window closed before the switch enrolled,
set `spec.enrollment.reopenWindow` to a new value; run `sudo ztp run -y` if ZTP
does not repeat the script by itself, and the script by hand if the switch has
an `/etc/sonic/config_db.json` already.

**The journals must be gone.** Push delivery keeps its journals under `/host`
(`sonic-operator-host-journal`, `-vlan-journal`, `-breakout-journal`,
`-network-journal`, `-transaction-journal` and
`-switchconfig-ownership`), or where the flags of the agent put them:

- `/host` is SONiC's own partition. An installation **from ONIE** is expected
  to create it again, and with it the journals are gone. That is the behaviour
  of the installer of the platform; this project cannot test it without
  hardware. Check it on the first switch of each platform and image, before
  the ZTP script runs or by the age of the files:
  `sudo ls -la --time-style=full-iso /host /host/sonic-operator-*`.
- `sonic-installer install` from a running SONiC adds an image and **keeps**
  `/host`. It does not replace the reinstall.
- The ZTP script keeps journals it finds, and does not say so. It stops only
  if a `SwitchArtifact` installed the agent before
  (`/host/sonic-operator-host-bootstrap`), or if there is a transaction journal
  (`/host/sonic-operator-transaction-journal/journal.json`) but no saved
  configuration.

If push records are left, the switchlet applies nothing and reports
`PushDeliveryState`. Do not delete journals by hand on a switch that was not
reinstalled: its configuration would then belong to nobody. Install again
through ONIE.

## 4. Check the enrollment

```sh
kubectl get switch leaf-01 -o jsonpath='{.spec.provisioningGeneration} {.status.enrolledProvisioningGeneration}{"\n"}'
kubectl sonic status leaf-01
```

Both generations are equal, `SwitchletConnected` is `True`, the applied
generation is the current one, and `Configured` is `True`.

| `Configured` is `False` with | Cause |
| --- | --- |
| `PushDeliveryState` | The journals were not cleared, see step 3. |
| `NotSupportedBySwitchlet`, `InvalidSpec` | Something the check reports. Change the object. |
| `RoutingModeMismatch` | The base configuration did not set the FRR mode, see [Base configuration](provisioning.md#base-configuration). |
| a rolled back generation | The message names the entry and the reason. The generation is not tried again until the SwitchConfig changes. |

## 5. Create the SwitchConfig again

```sh
kubectl delete switchconfig -n sonic-switches leaf-01
```

Do this at least a minute after the enrollment. The manager creates the
SwitchConfig again from the objects, and the switch keeps its configuration and
its sessions meanwhile. The switchlet applies the new object, and before that
always looks for push records in its network journal. For the old object it does
not look if the switch says that push applied its generation already. Step 7
needs this evidence. Wait until `kubectl sonic status leaf-01` shows the current
generation as applied.

## 6. Check the peers

If you drained the switch in step 2, check that every peer is `Up` again. Set
all that are not at once: the EVPN and BGP peers can go into one generation.

## 7. Remove the finalizers of push delivery

Push delivery leaves finalizers that only a connection to the push agent could
release:

- `sonic.k8c.io/network-recovery` stands for an operation in the network journal
  that may be unfinished. With SwitchConfig delivery (`--deliver-switchconfig`)
  the manager removes it itself, as long as the switch is delivered by push.
- `sonic.k8c.io/vlan-authority` stands for a VLAN whose members the agent owns,
  in the VLAN authority journal.

While the journal exists, removing the finalizer would lose the only record of
that state in the cluster. Once the reinstall cleared the journal, there is
nothing left to recover. The objects work with the finalizers, but cannot be
deleted.

```sh
kubectl sonic reprovision finalizers leaf-01
kubectl sonic reprovision finalizers leaf-01 --yes
```

The first command prints what it would remove, the second one removes it. The
command removes only these two finalizers and the annotation
`sonic.k8c.io/network-request`, only from objects of this switch. It refuses,
and changes nothing, unless all of this holds:

- `configDelivery` is `Switchlet`, and the switch enrolled for its current
  `provisioningGeneration`;
- the switchlet is connected;
- the SwitchConfig was created more than a minute after the enrollment (step 5),
  and its switchlet applied the current generation. So the network journal the
  switchlet uses holds no push records.

The cluster cannot show the reinstall itself. With `--yes` you confirm that
SONiC was installed again through ONIE.

The switchlet does not check the VLAN authority journal, nor records of kinds it
does not apply (`SwitchFRRMigration`). If objects depend on them, the
command refuses until you looked on the switch and repeat it with
`--journals-checked`:

```sh
sudo ls /host/sonic-operator-vlan-journal
sudo cat /host/sonic-operator-network-journal/network.json
```

There must be no `vlan-*.json`, and no record of the kinds the command names. An
`Authoritative` SwitchVLAN stays out of the SwitchConfig also without its
finalizer: delete it and create an `Owned` one.

You need `list` on every kind with a `spec.switchRef`, `get` on `switches` and
`switchconfigs`, and `patch` on the kinds that carry the finalizers.

## 8. Verify the switch

Before the next switch:

- `kubectl sonic status leaf-01`: connected, the applied generation is the
  current one, no failed generation, `Configured`, `Running` and `Persisted` are
  `True`;
- on the switch, `show ip bgp summary` and, with EVPN,
  `show bgp l2vpn evpn summary` in `vtysh`: every session is established, with as
  many prefixes as before;
- the neighbors see their sessions and port channels up, and traffic flows;
- the saved copy of `config_db.json` holds nothing that you still need and that
  is missing now;
- `kubectl sonic reprovision finalizers leaf-01` finds no object;
- the objects of the switch have `Ready=True`, reason `Applied`. Another reason
  is explained in [Status of the network and host
  objects](switchlet.md#status-of-the-network-and-host-objects).

## Order in the fleet

A [staged rollout](staged-rollout.md) orders SwitchConfig generations. It does
not cover reinstalls: nothing stops you from reinstalling two switches at once.

1. Start with one switch whose loss is harmless, of each platform and SONiC
   image, and check there that the journals are gone (step 3).
2. Then the leaves, one at a time. Never reinstall both switches of an MLAG pair,
   or two leaves that serve the same hosts, at once. Verify the first one before
   the second one. A `SwitchMLAG` is
   [released](redundancy.md#how-mlag-is-applied) only when both switches
   of the pair use switchlet delivery: from the reinstall of the first one until
   both are moved, the pair has no working MLAG, and what is attached through it
   has no redundancy. Move both in one maintenance window, and find out
   beforehand how the attached hosts behave without MLAG.
3. Then the spines, one at a time. The others must carry the traffic alone.

In v0.2.0-alpha.1, push and switchlet switches can run next to each other for as
long as you need.

## Going back

Only with v0.2.0-alpha.1; later releases refuse `Push`.

- **Before the reboot in step 3**: set `configDelivery` back to `Push`. The push
  agent still runs and nothing on the switch changed. If you drained the switch,
  set the peers to `Up`.
- **After the reinstall**: set `configDelivery: Push` and raise
  `provisioningGeneration` by one, which revokes the switchlet's access (the
  generation cannot decrease). Set the peers to `Down`, install SONiC again
  through ONIE, and install the push agent as before. Set the peers to `Up` once
  the generation with them `Down` is applied: push delivery does not enable new
  peers itself. Without the second reinstall the
  switch holds the records of the switchlet, which push delivery does not own.

Objects that were replaced in step 1 stay replaced. An `Owned` SwitchVLAN works
with both ways of delivery.
