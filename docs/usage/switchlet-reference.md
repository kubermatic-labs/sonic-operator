# Switchlet reference

The [switchlet](switchlet.md) runs on the switch: it fetches the
`SwitchConfig` of its switch from kube-apiserver and applies it. It opens no
port. This page describes its flags, what it needs on the switch, and its
transaction engine. [Installing the
switchlet](provisioning.md#installing-the-switchlet) describes how a switch gets it.

The switchlet uses SONiC Redis (CONFIG_DB, APPL_DB, STATE_DB, ASIC_DB) and the
kernel (netlink) as its data sources for switch state. The switchlet image holds only the switchlet binary: no shell, no `ip`, no `docker`, no `python3`.
Checks that must look into a SONiC container need [container
access](#sonic-container-access).

## Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--redis-addr` | `127.0.0.1:6379` | SONiC Redis address. |
| `--write-ceiling` | unset | Local write ceiling, fixed on the switch: `observe-only`, or a comma-separated list of table groups (see [Local write ceiling](#local-write-ceiling)). Unset: the deprecated flags below apply, which default to observe-only. |
| `--read-only` | `true` | Deprecated; use `--write-ceiling`. Write nothing. |
| `--allow-authoritative-vlans` | `false` | Deprecated and without effect: authoritative VLANs are gone. |
| `--allow-breakout` | `false` | Deprecated and without effect. |
| `--allow-network-config` | `false` | Deprecated; ceiling group `network`. |
| `--allow-frr-migration` | `false` | Deprecated and without effect. |
| `--allow-traffic-policy` | `false` | Deprecated; ceiling group `traffic-policy`. |
| `--allow-redundancy` | `false` | Deprecated; ceiling group `redundancy`. |
| `--allow-host-config` | `false` | Deprecated; ceiling group `host`. |
| `--allow-artifacts` | `false` | Deprecated and without effect. |
| `--network-journal-dir` | | Private, persistent, absolute network journal directory. Required for network writes and for all cooperating writers after first use. |
| `--switchconfig-transactions` | `false` | Apply SwitchConfig generations through the transaction engine (see below). Requires `--transaction-journal-dir` and `--network-journal-dir`. |
| `--transaction-journal-dir` | | Private (0700), persistent, absolute transaction journal directory, separate from the other journals. Required with `--switchconfig-transactions`. Must be the directory the installed rollback watchdog watches; the ZTP installation uses `/host/sonic-operator-transaction-journal`. |
| `--transaction-deadline` | `60s` | Commit-confirm deadline of a SwitchConfig generation, on the boot-relative clock. A quarter of it is kept for the confirmation. A generation with a management or system entry has at least 120 seconds. |
| `--allow-transactions-without-watchdog` | `false` | Apply SwitchConfig generations although the independent rollback watchdog is not running. Lab use only: a crashed or hung switchlet then cannot roll back. |
| `--transaction-confirm-settle` | `5s` | How long after verification a confirmation is refused as too early. Capped at half the confirm window (a quarter of the deadline). |
| `--sonic-container-socket` | unset | Docker Engine API socket of the switch, for example `/var/run/docker.sock`, mounted into the switchlet container. Turns on [SONiC container access](#sonic-container-access). Unset: writes of the kinds that need it are refused. |
| `--host-unit-dir` | unset | Directory of the [host units](#host-units)' files, mounted into the switchlet container, for example `/var/lib/sonic-operator-host-units`. Set: the switch's programs the image lacks run on the host as systemd transient units. Unset: management and system changes are refused in the published image. |
| `--host-unit-host-dir` | `--host-unit-dir` | The host unit directory as the host sees it, when the switchlet container mounts it at another path. |
| `--switchconfig-ownership-file` | | Private, absolute path of the local ownership record (see [Ownership and deletes](#ownership-and-deletes)). Requires `--switchconfig-transactions`. Unset: the switchlet never deletes. |

The `--switchlet` flags are described in [Flags](switchlet.md#flags).

`sonic-operator-switchlet migrate check|run|restore` starts no switchlet. It moves a
switch from the agent of v0.2.0-beta.1, see [Upgrading a switch with the old
agent](provisioning.md#upgrading-a-switch-with-the-old-agent).

Keep journal directories across switchlet restarts. They are used to recover
interrupted operations and to track ownership; never delete them to force
recovery.

## SONiC container access

Most checks read Redis and the kernel. Some kinds can only be checked inside a
SONiC container, for example in FRR (`vtysh` in `bgp`), in `iccpd` or in
`swss`. For those the switchlet uses the Docker Engine API, and only when it is
started with `--sonic-container-socket` and the socket is mounted:

```bash
docker run ... -v /var/run/docker.sock:/var/run/docker.sock \
  <switchlet image> ... -sonic-container-socket /var/run/docker.sock
```

Access to the Docker socket is root on the switch, so it is off by default.
The switchlet checks the socket at start and does not start if it does not
answer. It runs only fixed, read-only commands in the containers; nothing
from a request reaches a command.

Without container access these kinds are not available. The switchlet says so in
its log at start. A write of one of them is refused before anything is
written, with a message that names what the check needs and
`--sonic-container-socket`, also when its own preflight needs no container (a
`StaticRoute`, a `BGPPeer` created administratively down, `BGP` fields already
in CONFIG_DB, a `DHCPRelay`): written without its checks it would be reported
only as not verified, and a generation with it confirmed and saved. A
generation with such a kind therefore fails and rolls back. Recovery of a
pending write, a transaction's resave of an entry it already wrote, and the
reads are not refused. Such an entry is reported with a message that starts
with `kept unverified`: a switchlet from before this refusal may have written it
without a check, and a resave saves it again as it is, still unchecked. Turn
on container access to check it. The switchlet never waits for container access.

| Kind | Needs the container for |
| --- | --- |
| `StaticRoute` | FRR route state: protocol, distance, tag, active next hop (`bgp`) |
| `BGP`, `BGPPeer` | FRR configuration, daemons and sessions (`bgp`); traditional mode also renders and hashes its templates there |
| `DHCPRelay` | relay processes and rendered configuration (`dhcp_relay`) |
| `MLAG` | `iccpd`/`mclagsyncd` release and session state (`iccpd`) |
| `EVPN`, `EVPNPeer`, `VXLANTunnel`, `VLANVNI` | FRR release and EVPN configuration (`bgp`, `swss`) |
| `Scheduler` | release check of `orchagent` (`swss`) |
| `BufferPool`, `BufferProfile`, `BufferPG`, `BufferQueue` | release check of `orchagent` and `buffermgrd` (`swss`) |

The kinds that a generation rolls back when they are not in effect (`VRF`,
`L3Interface` including loopbacks, `PortChannel`, `VLAN`) and `Port` need no
container access:

- addresses, links and routes come from the kernel over netlink;
- a `PortChannel`'s LACP runner comes from `STATE_DB` `LAG_TABLE`, which
  `tlm_teamd` in the `teamd` container fills from teamd's state. teamd does
  not report `min_links` there. SONiC applies it only when it creates the LAG,
  so a LAG the generation creates has it. With container access the switchlet also
  reads it from teamd's configuration. Without it, an existing LAG that the
  switchlet did not create is not adopted, because its `min_links` in CONFIG_DB
  may not be what teamd runs.

Restarting the DHCP relay (`DHCPRelay`) goes to
systemd over the system D-Bus, which the switchlet already uses to save the
configuration. So does every `systemctl` the switchlet needed before: unit states,
unit properties (the recovery units, `interfaces-config.service`), restarts
and `daemon-reload`. The management interface's addresses, routes and rules
are read over netlink, and its gateway check is an ICMP echo from a socket
bound to `eth0`. `ShowBGPSummary` and `ShowIPRoute` run `vtysh` in `bgp`
through the Docker Engine API when container access is on. With container
access the SNMP container is inspected, read and started through the API.

## Host units

Management and system configuration, and traditional BGP's check of the
host's activation inputs, need the switch's own programs, which the
published image does not have: `sonic-cfggen` (CONFIG_DB and template
rendering), `python3` (the daemon probe, the traditional BGP check),
`chronyd -p`, `chronyc` or `ntpq`, and the `ip` writes of `eth0`. Started
with `--host-unit-dir`, the switchlet runs them on the host as systemd transient
units over the system D-Bus it already uses:

```bash
docker run ... -v /var/lib/sonic-operator-host-units:/var/lib/sonic-operator-host-units:rw \
  <switchlet image> ... -host-unit-dir /var/lib/sonic-operator-host-units
```

- Only fixed programs at fixed absolute paths run, each with argv built in
  the switchlet; nothing from a request reaches a command. Any other argv is
  refused before a unit starts.
- Each unit is a `oneshot` service named `sonic-operator-host-<program>-<random>`,
  collected when it ends (`CollectMode=inactive-or-failed`). Its stdin,
  stdout and stderr are files in a private directory under `--host-unit-dir`
  (0700), removed afterwards. `--host-unit-host-dir` names that directory as
  the host sees it, when the switchlet mounts it elsewhere.
- `--host-unit-dir` must be a directory of the switchlet's own. The switchlet refuses
  to start with a shared system directory (`/tmp`, `/var/lib`, `/etc`, ...)
  or any directory under `/etc`, `/home` or `/root`, with a link, with a
  directory another user owns, and with an existing directory that is not
  mode 0700 and holds files or has a sticky bit; it never changes the mode of
  such a directory. A missing or empty directory is created or made 0700. It
  checks, lists and changes the directory through one descriptor opened
  without following a link, and refuses a directory replaced meanwhile.
  `/var/lib/sonic-operator-host-units` is the directory to use.
- The generated ZTP script refuses the same directories. On the switch it
  also refuses an existing directory that is a link, is not root's, has a
  special bit, or holds anything but the switchlet's files (`.config-save.lock`,
  `.input-*`, `sonic-operator-host-*`; a directory that is not 0700 may hold
  only `.config-save.lock`). It leaves such a directory unchanged and does not
  start that container. It names the directory in
  `/var/lib/sonic-operator/ztp-host-unit-refused` and, after it ran to its
  end, exits non-zero, so ZTP reports the switch as failed. Other container
  failures only print a message and do not change the exit status, as before.
- The hostname save takes the save lock only in a directory that is the
  switchlet's own by the same rules (opened without following a link, root's, no
  special bit, not writable by others, only the switchlet's files). In any other
  directory it does not create `.config-save.lock` and saves the hostname
  without the lock; the container check above then refuses the directory.
- If the switchlet refuses its directory at start, it stops before it recovers
  its host journal (`--host-journal-dir`). The fatal message says whether a
  host transaction is pending there (or was just pending, when the record
  changed while it was read) and names the journal. The host recovery
  watchdog (`sonic-operator-host-recovery.timer`, every 5 seconds) runs
  without the switchlet and rolls such a transaction back at its deadline. If the
  watchdog is not running, the transaction stays pending until the directory
  is fixed and the switchlet restarts, which then recovers it.
- The switchlet saves the running configuration (`config save` over D-Bus) only
  while it holds an flock on `.config-save.lock` in `--host-unit-dir`. The
  generated ZTP script holds the same lock while it writes the hostname into
  `config_db.json` (see [Provisioning](provisioning.md#generated-ztp-mode)).
  A save that waits too long for the lock fails, naming either holder:
  another save or the ZTP script's hostname save.
- Upgrade note: a `--host-unit-dir` or `--host-unit-host-dir` under `/etc`,
  `/home` or `/root` (for example `/home/admin`) is now refused. A switchlet
  started with one exits at start, and the ZTP script of a Switch whose
  container names one is not rendered (the request fails). Move the
  directory, for example to `/var/lib/sonic-operator-host-units`, before you
  upgrade. The directories the repository's deployments use are not affected.
- Upgrade the switchlet before you run the ZTP script again on a switch. A switchlet
  from before the save lock does not take it, and an older script does not
  either, so the switchlet's save and the script's hostname save are not
  serialised then: a switchlet save that lands between the script's last check
  of `config_db.json` and its rename is overwritten. The window is small, but
  both sides must take the lock to close it.
- `sonic-cfggen` renders only the switch's own templates and the switchlet's
  template input files (`.input-*` directly in `--host-unit-dir`), never
  another file in that directory.
- Units that only read or render run sandboxed: `ProtectSystem=strict` (the
  only writable path is their own directory), `NoNewPrivileges`,
  `PrivateTmp`, `ProtectHome`, `ProtectKernelModules`,
  `ProtectControlGroups`, and `PrivateNetwork` unless they read over the
  network (`sonic-cfggen -d`, `chronyc`, `ntpq`, the traditional BGP check).
  Only the `ip` writes of `eth0` change the host (a MAC address change as one
  `python3` unit that runs `ip` three times), and they also run under
  `ProtectSystem=strict`. The MAC unit ignores SIGTERM until its three steps
  (5s each) ended, and sets its own `TimeoutStopSec=20s`, so a short host
  default cannot kill it with the link down.
- Each unit has a timeout (`TimeoutStartSec` and `RuntimeMaxSec`, at most
  60s, less when the request has less time left). When the request ends
  first, the unit is stopped.
- A unit that changes the host starts only after every earlier unit that
  changes the host, also one of an earlier switchlet process, has ended. Units
  that only read do not hold it up. A restarted switchlet never
  attaches to a unit; the transaction engine reruns the step, and every
  write is idempotent.

Before a management or system change the switchlet checks that each program it
needs exists on the host (`test -x` as a host unit) and, for SNMP, that
container access is on. Otherwise the change, and a rollback that would need
them, is refused before anything is written, naming what is missing. The
SNMP container is read, rendered (`docker exec -i`) and written
(`docker cp -a`) through the Docker Engine API, so SNMP needs container
access.

The files the host write path reads and writes directly must be mounted at
the same paths: `/etc/sonic`, the NTP configuration (`/etc/chrony`), the
templates (`/usr/share/sonic/templates`) and the consumers the host profile
pins (for example `/usr/bin/chrony-config.sh`,
`/usr/local/sbin/chronyd-starter.sh`, `/usr/sbin/chronyd`), and for
management `/etc/network` and
`/etc/systemd/system/interfaces-config.service.d`.

The directories the host write path writes files into must exist and be
writable in the switchlet's container:

| Change | Directories |
| --- | --- |
| Management | `/etc/network`, `/etc/sonic` (`sonic-operator-management.json`), `/etc/systemd/system/interfaces-config.service.d` |
| NTP | `/etc/chrony`, and `/etc/chrony/conf.d` with `makeStep` (chrony); `/etc/ntpsec` (ntpsec) |
| SNMP | `/etc/sonic` (`snmp.yml`) |

The switchlet writes a new file next to the old one and renames it over it, so a
mount of the single file does not do: the directory must be writable. Before
a change, and before a rollback, the switchlet creates and removes a file in each
of them. If one is missing or read-only, the change or rollback is refused
before the CAS and before anything is written, naming the directory. A
read-only `/etc/sonic` is enough for NTP, but refuses management and SNMP
changes.

On the host, a MAC address change is one host unit: it takes `eth0` down, sets
the address and brings `eth0` up again, also when a step failed, so a
deadline cannot leave `eth0` down between the steps.

## What the switchlet needs on the switch

The published image (`Dockerfile`, target `sonic-switchlet`) is distroless: it
holds the switchlet binary and nothing else. For the network kinds the
switchlet starts no program; it uses Redis, netlink, the system D-Bus and the
Docker Engine API instead, or refuses with a message that names the flag or
mount. Only the host write path (management, NTP, SNMP) and traditional
BGP's host check run the switch's own programs, as [host units](#host-units);
without host units they start them directly, which works only where the
programs are (the native unit) and is refused in the published image.

The generated ZTP script ([Provisioning](provisioning.md#generated-ztp-mode))
starts the switchlet with exactly the volumes and arguments of the `Switch`
object's container, always with host networking; it adds nothing on its own.
The systemd unit that ZTP installs runs the switchlet binary on the
host as root, where every file and program is at its place.

### Mounts and flags

| Need | Mount or flag | Used by | Without it |
| --- | --- | --- | --- |
| SONiC Redis on `127.0.0.1:6379` | host networking (always on in generated ZTP) | everything | the switchlet does not start |
| Netlink (links, addresses, routes, rules, VRFs, team devices) | host networking | runtime checks of `VRF`, `L3Interface` (loopbacks too), `PortChannel`; management reads | checks fail, so a transaction rolls back |
| System D-Bus | `-v /var/run/dbus:/var/run/dbus:rw`, root | saving the configuration (every write), unit states and restarts, daemon health, `DHCPRelay` restarts, host units, `Reboot` | a transaction of the network kinds is refused before it writes; daemon health is not checked (logged) |
| Saved configuration | `-v /etc/sonic:/etc/sonic:ro` (read-write for management and SNMP) | transaction snapshots, persistence checks, device info (`sonic_version.yml`) | a transaction of the network kinds is refused before it writes |
| Journals | `/host/sonic-operator-*-journal` from the host, the same path | every write | writes are refused, or the switchlet does not start |
| Docker Engine API | `-v /var/run/docker.sock:/var/run/docker.sock` and `--sonic-container-socket /var/run/docker.sock` | see [container access](#sonic-container-access) | those kinds are refused before they write |
| Host units | `--host-unit-dir` and its mount | management, NTP, SNMP, traditional BGP | refused before they write |

For a first rollout of ports, port channels, VLANs, VRFs, L3 interfaces,
static routes and BGP in FRR unified mode through transactions, the switchlet
needs host networking, root, `/var/run/dbus`, `/etc/sonic` (read-only), the
journal directories under `/host`, and the Docker socket with
`--sonic-container-socket` (static routes and BGP are refused without it).

The read-only
switch commands `ShowBGPSummary` and `ShowIPRoute` (`vtysh` in `bgp`) also
use the Docker Engine API; without container access they fail with a
message that names `--sonic-container-socket`, or, where a `docker`
CLI is on the switchlet's `PATH` (native unit), run it.

## Local write ceiling

The ceiling bounds what the switchlet writes, whatever the `SwitchConfig` asks. It is a
switch-local setting: the cluster cannot raise it.

| Group | Covers | Former flag |
| --- | --- | --- |
| `base` | Interface admin state and alias, plain VLANs (in a SwitchConfig generation together with `network`), config save | `--read-only=false` |
| `network` | Network kinds and SwitchConfig generations | `--allow-network-config` |
| `traffic-policy` | ACL, QoS and buffer kinds; requires `network` | `--allow-traffic-policy` |
| `redundancy` | MLAG and EVPN/VXLAN kinds; requires `network` | `--allow-redundancy` |
| `breakout` | [Port breakouts](switchlet.md#port-breakouts); requires `network` | none |
| `host` | Management and system configuration | `--allow-host-config` |
| `reboot` | The `Reboot` command of a `SwitchCommand` ([Operator commands](switchcommand.md)). It is not a configuration write: a ceiling of only `reboot` stays observe-only for every table | none |

The groups `frr-migration`, `authoritative-vlans` and `artifacts` of
earlier releases are still accepted and cover nothing. Take them
out: some of them make the switchlet ask for their journal directory.

`observe-only` writes nothing, exactly as `--read-only=true` did.

The deprecated flags keep working and map onto a ceiling that permits
exactly what they permitted; the switchlet logs the equivalent
`--write-ceiling` value. If `--write-ceiling` is given together with any
deprecated flag, only the groups both permit are allowed, so adding the
ceiling to an existing unit can never widen it. For example,
`--read-only=false --allow-network-config --allow-traffic-policy` is
`--write-ceiling=base,network,traffic-policy`.

## Ownership and deletes

With `--switchconfig-ownership-file`, every SwitchConfig generation carries its
ownership: the claims (`<kind>/<object UID>`) of every existing object, the observed and shared keys of `spec.ownership`, and an
operator's confirmation.

- **Owned, observed, foreign.** The switchlet writes only the fields its
  network journal records for an object. An entry that would write an
  observed key, or a field of a shared key that is not owned, is refused
  with reason `Observed` or `SharedField` and nothing is written. An entry
  whose field holds a foreign value is refused with reason
  `ForeignConflict`; the foreign value stays.
- **Deletes.** The switchlet keeps the claims of the last applied generation in
  the ownership file. A claim of that generation that a new generation drops
  is deleted inside the new generation's transaction, dependents first, so a
  rollback restores it. A claim that was never recorded is never deleted.
  A delete removes only the fields the object's records created; fields
  that existed before (adopted) and foreign fields stay. It is blocked,
  writes nothing and stays claimed when the kind is outside the write ceiling, an owned field drifted, or
  a key it would remove is still referenced by other configuration. The
  `PORTCHANNEL` and `PORTCHANNEL_MEMBER` rows of a port channel do not keep its
  L3 interface, as long as they hold only fields of the LAG itself:
  `admin_status`, `mtu`, `description`, `tpid`, `learn_mode`, `members@`,
  `min_links`, `lacp_key`, `fast_rate`, `fallback`, `system_mac` and
  `lag_type`. Any other field, such as `mode`, blocks the delete. BGP,
  DHCPRelay and buffer configuration is never deleted by the switchlet: the
  dropped claim is reported as blocked and stays. MLAG, EVPN and EVPNPeer configuration is not deleted either, and reported in the
  same way. Management and system configuration stays without a report, and [its claim is
  given up](host-resources.md#deleting-an-object-and-creating-it-again). A dropped Port claim only removes the switchlet's record; the
  port stays as it is. So does a dropped VLAN claim, unless its `SwitchVLAN`
  had `reconcilePolicy: Owned` with `deletionPolicy: Delete`: then the members
  and the VLAN that the operator added, or that were
  [claimed](vlans.md#claiming-an-adopted-vlan), are removed. A delete of a VLAN that
  still has other members or is still referenced (a VLAN interface, an L2VNI
  mapping, a DHCP relay, an ACL rule, ...) is blocked (`DeleteBlocked`): nothing
  is written, the claim stays, and it is tried again with later generations
  until the references are gone (see [VLANs](vlans.md#deleting-the-vlan-deletionpolicy-delete)).
- **OwnershipUnknown.** A switch that starts without an ownership file and
  holds no network records starts with an empty record. If the file is
  missing or unusable on a switch that holds network records, the switchlet
  reports `OwnershipUnknown`, applies generations without deleting anything,
  and does not write the file. An operator confirms the claims of the
  current generation by annotating the SwitchConfig with
  `sonic.k8c.io/confirm-ownership=<generation>`; once that generation is
  applied, its claims become the record. Configuration of objects dropped
  before the confirmation stays on the switch.

The SwitchConfig `Configured` condition reports `OwnershipUnknown` and
blocked deletes (`DeleteBlocked`). `kubectl sonic release` ends the ownership of configuration that the switch
kept, without deleting it (see
[Releasing kept configuration](switchcommand.md#releasing-kept-configuration)).

## Transactions

With `--switchconfig-transactions`, every SwitchConfig generation runs
through one sequence: snapshot of the table groups it writes (CONFIG_DB, the
network journal and the saved configuration `/etc/sonic/config_db.json`),
an fsynced journal entry, apply, verify, confirm, persist and report.
Apply and verify must finish within the deadline minus the confirm window
(a quarter of the deadline).

- **Verify at runtime.** A generation must be in CONFIG_DB and take effect.
  The switchlet waits up to 15 seconds for the switch to converge and otherwise
  rolls the generation back. It checks this again at confirmation.
  - VRFs, L3 interfaces and port channels must be in effect (APPL_DB, kernel,
    teamd), unless they were configured but not in effect before the
    generation already. That exception covers only entries the generation
    leaves as they are: changing one requires it to work as a whole.
  - The other kinds are only reported in `runtimeVerified`. Their checks also
    depend on something else, such as a reachable next hop, or on evidence
    the platform may not offer. BGP is among them, because its check also
    fails on FRR configuration that was not made by the operator. A check
    that cannot be carried out at all still fails the generation.
  - `swss`, `syncd`, `teamd` and `bgp` must still run and must not have
    restarted, if their systemd units were active before. This needs the
    system D-Bus; without it the switchlet logs that daemon health is not
    checked. A restart by the switchlet itself, to repair traditional BGP, does
    not count. Any other restart between apply and confirm, also a manual
    one, rolls the generation back.
  - Checks of static routes and BGP look into the `bgp` container and need
    [container access](#sonic-container-access) with the published image.
- **Persist after confirm.** Writes inside a transaction do not save the
  configuration. It is saved once, after confirmation, so an unconfirmed
  generation does not reach `config_db.json` and does not come back after a
  reboot during the confirm window.  The save goes to SONiC's host service
  (`org.SONiC.HostService`) over the system D-Bus. Before a transaction of
  the network kinds writes anything, the snapshot checks that the bus
  answers and that the host service is on it (or the bus can start it), and
  that `/etc/sonic/config_db.json` can be read. Otherwise the generation is
  refused with nothing written and not latched; the message names the mount
  (`-v /var/run/dbus:/var/run/dbus:rw`, `-v /etc/sonic:/etc/sonic:ro`) or
  `sonic-hostservice.service`. Before this check such a generation was
  written, verified and confirmed, and failed only at the save, which then
  rolled it back.
- **Snapshots hold the full CONFIG_DB.** A transaction snapshot contains the
  whole CONFIG_DB and the saved `config_db.json`, which may include secrets.
  The files are written with mode 0600 in the 0700 journal directory and
  removed when the transaction is confirmed or rolled back.

- **Commit-confirm.** The switchlet confirms a generation by writing its status
  over a new connection to kube-apiserver. Without that confirmation before the
  deadline, the switchlet restores the snapshot. A change that cuts the path to
  kube-apiserver is therefore rolled back. The confirmation is not taken earlier
  than `--transaction-confirm-settle` after verification, so a cut that shows a few
  seconds late is not confirmed. A cut that shows later than that is not detected.
- **Rollback restores the saved configuration.** Restore puts back the
  CONFIG_DB fields the generation wrote and leaves `config_db.json` alone
  when it is unchanged since the snapshot. Only when it changed (the
  generation reached persist and then failed, or something else saved) is
  the restored running configuration saved, because the switchlet cannot write
  `config_db.json` directly.
- **Writes are frozen** while a generation is in flight, from before its snapshot
  is taken: nothing outside it is written until it is confirmed or rolled back.
- **A generation waits for unfinished operations.** While a management
  change awaits its confirmation, or a network or artifact operation is
  unfinished, a generation is not attempted. It is not latched as failed; the
  switchlet tries it again. An artifact operation that starts while a generation is being applied still fails that generation; its
  rollback finishes.
- **Outside changes are kept.** A rollback does not touch resources the
  generation did not write, also when someone changes them meanwhile.
- **Crash recovery.** On start, a journal entry that never reached persist
  is rolled back and counted as an attempt. Writes are refused until this
  recovery has completed.
- **API outage.** The switchlet does not latch a generation when kube-apiserver was unreachable also after the
  rollback, up to 3 attempts; see
  [API outage during confirmation](/usage/switchlet#api-outage-during-confirmation).
- **Failed-generation latch.** A generation that is rolled back, or that the
  switchlet restarted on twice, is recorded in `status.failedGeneration` and not tried
  again until the `SwitchConfig` changes.

### Independent rollback watchdog

The deadline timer inside the switchlet is backed by an independent watchdog: the
`sonic-operator-host-recovery` binary, run every 5 seconds by its own systemd
timer on the host. It is a separate artifact from the switchlet and is installed
and upgraded separately. When its recovery configuration
(`/etc/sonic/sonic-operator-host-recovery.json`) sets `transactionJournalDir`
(and `networkJournalDir`, the same directories the switchlet uses), every run is
also one pass over the transaction journal, with the same journal code and
table group drivers as the switchlet:

- A generation that passed its deadline on this boot without confirmation is
  restored from its snapshot and latched as failed. The watchdog waits 3
  seconds past the deadline, so a running switchlet rolls back first.
- An incomplete rollback is resumed. One run lasts at most 40 seconds, so a
  rollback that waits longer for SONiC, for example until it has removed the
  ports of a breakout, goes on over several runs. Each run logs what it waits
  for.
- An entry from an earlier boot is rolled back and counted as a crash, as the
  switchlet does on start.
- A generation inside its deadline is left alone, also when the switchlet is not
  running.

After every successful pass the watchdog writes a heartbeat
(`watchdog.json`) into the transaction journal directory. The switchlet refuses
to apply a generation unless the heartbeat is from this boot, at most 20
seconds old and covers every table group it writes; with the watchdog's
timer stopped, apply is refused within 20 seconds.

A watchdog of an earlier release does not know table groups that were added
later, such as `breakout`. Generations without them are applied as before. A
generation with one is refused, with nothing written:
`the rollback watchdog cannot restore table group "breakout"; upgrade it`.
Upgrade the watchdog with a [`SwitchArtifact`](../site-artifacts.md#watchdog-upgrade)
or with a ZTP run.

The watchdog takes the journal lock. The switchlet holds it while it applies and
verifies a generation, not while the generation waits for confirmation, so a
generation that cuts the management path is rolled back also when the switchlet
was killed or hangs during the confirm window. A switchlet that hangs while it
holds the lock (inside apply or verify) blocks the watchdog until it is
killed.

A switchlet started while a recovery configuration is installed refuses to
start unless that configuration names exactly its own journals, including
`transactionJournalDir` when it runs with `--switchconfig-transactions`
(and therefore `--host-journal-dir` as well).

Before every generation the switchlet also checks the installed configuration
itself, and refuses the generation, with nothing written, when:

- `/etc/sonic/sonic-operator-host-recovery.json` does not exist (no watchdog
  is installed);
- it cannot be read safely (not a valid JSON file owned by root with mode
  0600);
- it sets no `transactionJournalDir`, for example on a switch that an earlier
  release set up with the layout `FleetHostV1`. The message names the layout;
  install the switch again;
- its `transactionJournalDir` is not the switchlet's `--transaction-journal-dir`.
  The message names both directories.

Then the heartbeat is checked as described above.
`--allow-transactions-without-watchdog` skips both checks (lab use only).

The generated ZTP script installs the watchdog together with the switchlet, with
every journal on `/host`, which survives a change of the SONiC image (`/var/lib` is
in the per-image overlay); see [Installing the
switchlet](provisioning.md#installing-the-switchlet).

### Unfinished operations of an earlier release

Before a generation, the switchlet looks at pending records in its network journal, for
example of a write that crashed. It completes a record only when its kind is inside
the write ceiling and the generation carries an entry for the same kind, owner and
target. Every other record stays, and the generation is not started: nothing is
written, and the message names each record and why it stays. A pending FRR migration
of an earlier release cannot be completed any more: install the switch again.

### Management and system in a generation

`SwitchManagement` and `SwitchSystem` are applied only inside the transaction
engine. They need `host` in the write
ceiling and `--host-journal-dir`. Each host kind has its own table group
(`management`, `system`), listed after `network` in the plan, so its restore
runs before the network group's, which decides whether the saved
configuration has to be written again. A `SwitchSystem` with `syslog`, `dns` or
`timeZone` also has the group `system-services`. The deadline of these groups is
120 seconds and raises the generation's deadline; see
[How it is applied](host-resources.md#how-it-is-applied).
The watchdog must restore every group of the generation: the switchlet arms a
transaction only when the watchdog's heartbeat lists all its groups, so a
watchdog of an older release refuses host entries instead of meeting a
journal it cannot restore.

### Ports, MLAG and EVPN in a generation

- **Waiting for SONiC.** Some of the switchlet's checks read FRR, the kernel and the
  ASIC database, which lag behind entries written a moment ago. Inside
  a transaction a failed check is repeated for up to 15 seconds, shared by all
  entries of the generation and with the time the checks take themselves. On a
  slow switch a check is made at least twice, which can take longer. If it still
  fails, the generation is rolled back and, like every rolled-back generation,
  not attempted again until the `SwitchConfig` changes. That includes a port
  whose speed, MTU or FEC differs from the configured value: ports are adopted,
  not changed. An EVPN underlay that is down while the generation is applied is
  different: the message says `switch not ready` and names the link, and the
  generation is attempted up to 5 times.
- **Port admin state** of a `SwitchInterface` with `managementPolicy: Manage` and the
  annotation `sonic.k8c.io/manage-admin-state: "true"` is part of its Port entry
  (`managedAdminState`), so it is verified, rolled back and staged with the
  generation and saved only after confirmation. It is set, not adopted: any
  value `up` or `down` may be replaced. Removing the annotation, or
  going back to `Observe`, leaves the port as it is.
