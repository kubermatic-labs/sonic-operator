# Management and system settings

`SwitchManagement` and `SwitchSystem` let you manage host-level settings of a SONiC
switch from Kubernetes:

- `SwitchManagement` owns the eth0 management addresses and gateways and, when you
  specify it, a management-only MAC override.
- `SwitchSystem` owns configured NTP inputs, the SNMP location, contact,
  read-only community and read-only SNMPv3 user settings, the remote syslog
  servers, the DNS servers and the time zone.

Use them when you want management networking, time, SNMP, syslog and DNS settings declared and
verified alongside the rest of your switch configuration.

## Overview

| Property | Behavior |
| --- | --- |
| Default policy | `Observe` for both kinds: no setting is written. Every confirmed `SwitchConfig` generation, also one with observed objects only, saves the whole running configuration of the switch, unsaved changes by hand included. |
| Resources per switch | One `SwitchManagement` and one `SwitchSystem` may claim a Switch. |
| First claim | Refused with `ForeignConflict` when it would change or remove settings that are on the switch. See [Taking over existing settings](#taking-over-existing-settings). |
| Claim binding | Bound to the switch's name and the setting, not to the Kubernetes object. |
| Deletion | Orphan. Native configuration is left in place, and the claim ends. See [Deleting an object and creating it again](#deleting-an-object-and-creating-it-again). |
| Not provided | Command execution, raw database replacement, ownership transfer, delete RPC. |

## Taking over existing settings

The first generation that sets NTP, SNMP, syslog, DNS, the time zone or the management interface of a switch
may add settings, but it does not change or remove any that are there. Otherwise it
is refused, nothing of these settings is written, and the generation is rolled back. The
`Configured` condition of the `SwitchConfig` has reason `RolledBack` and a message with
`ForeignConflict` that names the rows:

```text
ForeignConflict: the switch has system settings that are not the operator's and that
the object would change or remove; none of them was changed: NTP_SERVER|192.0.2.7,
SNMP_COMMUNITY (2 rows, names not shown; list them on the switch with ...)
```

| Part | Compared rows in CONFIG_DB |
| --- | --- |
| `SwitchSystem` with `spec.ntp` | `NTP_SERVER`, and the inputs of `NTP\|global` listed under [NTP](#ntp) |
| `SwitchSystem` with `spec.snmp` | `SNMP\|LOCATION`, `SNMP_COMMUNITY`, `SNMP_USER`, and `SNMP\|CONTACT` if the object sets a contact |
| `SwitchSystem` with `spec.syslog` | `SYSLOG_SERVER`, and the servers in the running `/etc/rsyslog.conf` |
| `SwitchSystem` with `spec.dns` | `DNS_NAMESERVER`, and the servers and search domains in the running `/etc/resolv.conf`, also those from DHCP |
| `SwitchSystem` with `spec.timeZone` | `timezone` of `DEVICE_METADATA\|localhost`, and the running time zone |
| `SwitchManagement` | the `MGMT_INTERFACE` rows of `eth0`, with their gateways |

SONiC's own defaults count as well, because the switch cannot tell them from a
setting somebody chose. Many images start with the SNMP location `public` and the
community `public`. The one exception is the time zone `UTC`, which every image sets:
the first claim may replace it.

The names of SNMP communities and users are never shown. To list them on the switch:

```sh
sudo sonic-db-cli CONFIG_DB KEYS 'SNMP_COMMUNITY|*'
sudo sonic-db-cli CONFIG_DB KEYS 'SNMP_USER|*'
```

There are two ways to go on:

- **Take the settings over.** Declare them in the object exactly as they are on the
  switch; the value of a community goes into the Secret. Once that generation is
  applied, they are the operator's, and you can change them in the object to what you
  want.
- **Give them up.** Remove them from CONFIG_DB on the switch, for example with
  `sudo config ntp del 192.0.2.7` or
  `sudo sonic-db-cli CONFIG_DB DEL 'SNMP_COMMUNITY|<community>' 'SNMP|LOCATION'`. For
  SNMP, also remove the values from `/etc/sonic/snmp.yml`: SONiC imports that file
  into CONFIG_DB whenever the SNMP container starts. A refused generation is not
  attempted again, so change the object afterwards, or set it to `Observe` and back to
  `Manage`. Use this also for what an object cannot declare, such as a second
  community. Do not do this with the management interface: take its addresses over and
  change them in the object. For fields that an object cannot declare, see [Settings of
  eth0 that an object cannot declare](#settings-of-eth0-that-an-object-cannot-declare).
  Syslog and DNS servers can also be set outside CONFIG_DB: see [Syslog, DNS and time
  zone](#syslog-dns-and-time-zone).

After the first claim, the object owns the whole set: a change replaces it, and
rows that somebody adds by hand are removed with the next change.

- Each part (NTP, SNMP, syslog, DNS, time zone) is claimed separately. If you add `spec.snmp` to a `SwitchSystem` that
  only had `spec.ntp`, that is a first claim of SNMP. So is adding it again after a
  generation without it.
- The claim is kept in the switch's host journal. It ends with the first applied
  generation that does not have the settings, see [Deleting an object and creating it
  again](#deleting-an-object-and-creating-it-again).
- A switch that was managed before this check existed keeps its claims. Upgrading the
  switchlet refuses nothing that it has applied before. One case cannot be told apart:
  if a release without this check rolled back the generation that added `spec.ntp` to a
  `SwitchSystem`, or if `spec.ntp` or `spec.snmp` was removed from one, that part still
  counts as claimed at the first change after the upgrade.

### Settings of eth0 that an object cannot declare

A `SwitchManagement` can declare the addresses of `eth0` and their gateways. If a
`MGMT_INTERFACE` row has another field, such as `forced_mgmt_routes@`, the switch refuses
the object. **Leave the object on `Observe` then**, and the management interface as it is.

Removing such a field by hand can cut the switch off:

- `forced_mgmt_routes@` lists networks that SONiC reaches over `eth0`. If the cluster, or
  another server the switch connects to, is in one of them, the switchlet can lose its
  connection although the address stays.
- Redis deletes a row together with its last field, and the address goes with it.

If you have to remove it, use the console, not SSH:

1. Look at the row, and make sure that neither the cluster nor you reach the switch
   through these routes:

   ```sh
   sudo sonic-db-cli CONFIG_DB HGETALL 'MGMT_INTERFACE|eth0|192.0.2.10/24'
   ```

2. If the row has no `gwaddr`, add the placeholder first, so that a field remains:

   ```sh
   sudo sonic-db-cli CONFIG_DB HSET 'MGMT_INTERFACE|eth0|192.0.2.10/24' NULL NULL
   ```

3. Remove the field:

   ```sh
   sudo sonic-db-cli CONFIG_DB HDEL 'MGMT_INTERFACE|eth0|192.0.2.10/24' 'forced_mgmt_routes@'
   ```

4. Check that the switch still has its address and reaches the cluster. Then declare the
   addresses and gateways as they are, and set the object to `Manage`.

### Deleting an object and creating it again

When you delete a `SwitchSystem` or `SwitchManagement`, its settings stay on the switch.
The next generation is without them. Once the switch has confirmed it, the settings are
no longer the operator's: you can change them on the switch by hand, and an object that
you create later is a first claim. It is refused with `ForeignConflict` if it would change
or remove anything that is on the switch then, also what the deleted object had set.
Declare the settings as they are first, and change them once that generation is applied.
A refusal rolls back the whole generation of the switch, with the network changes in it,
and it is not attempted again until an object changes.

- The same happens whenever a generation is without the settings: the object is set to
  `Observe`, or it is left out because it is invalid, conflicts with another object or
  refers to a missing Secret (`Compiled` is `False`). To change an SNMP community, change
  the value in the Secret. Do not delete the Secret and create it again.
- A Secret that exists but cannot be read is not a missing Secret. The settings are not
  left out then, see [When a Secret cannot be read](#when-a-secret-cannot-be-read).
- If the object is deleted and created again before the switch applies a generation
  without it, it keeps the claim and there is no first claim.
- If the generation is rolled back, the claim is restored with it.
- The switch gives up a claim only if its switchlet has `host` in its write ceiling, keeps
  the [ownership record](switchlet-reference.md#ownership-and-deletes), and can read the
  settings for a rollback. Otherwise the generation is applied without that and the claim
  stays. If the settings cannot be read, the switchlet log names the cause. A generation
  that changes a port breakout gives up no claim either. The log names each claim that an
  applied generation left. It names none if `host` is not in the write ceiling, if the
  ownership record is unknown or not kept, or if the switchlet did not make the claim,
  for example if a manager wrote the settings itself.
  The next generation tries again. An object that you create before that replaces what is
  on the switch without a refusal.
- An earlier release never gave up a claim. After the upgrade, the first generation without
  the settings does.
- A switch that was [migrated from the old agent](provisioning.md#upgrading-a-switch-with-the-old-agent)
  starts without claims, because the migration archives the host journal. Every setting is
  a first claim there.

### When a Secret cannot be read

The manager reads the Secrets that `spec.snmp` refers to. What happens if that fails
depends on the error:

| Error | What the manager does | `Compiled` |
|---|---|---|
| The Secret or the key does not exist, the value is empty, or the Secret is being deleted | Writes a generation without the whole `SwitchSystem`, NTP included. The switch gives up its claim, see above. | `False` with reason `SecretUnavailable` on the `SwitchSystem` |
| Any other error: a timeout (10 seconds for one read), a missing permission, an unavailable kube-apiserver, a `404` that a proxy sends instead of kube-apiserver | Writes nothing. The switch keeps its `SwitchConfig` and its claim. | `False` with reason `SecretReadFailed` on the `Switch` and on its objects |

While the reason is `SecretReadFailed`, **no** change reaches the switch, network changes
included. The manager retries with backoff, at least every 30 seconds, and the held changes
are written with the first retry that can read the Secret. The message names the Secret and the cause,
never its content:

```sh
kubectl get switch <switch> -o jsonpath='{.status.conditions[?(@.type=="Compiled")].message}'
```

The message names these causes: a timeout, a refused connection, a DNS error, a rejected TLS
certificate, `Forbidden`, `Unauthorized`, an answer that is not one of the Kubernetes API, and
the reason and HTTP status of any other API error. For the rest, the manager's log has the
Go types of the error in the line `Referenced Secret cannot be read`.

A `Subnet` that is deleted meanwhile waits for its ports to leave the switch, for at most 10
minutes. See [Tenant intent](/usage/intent).

If the cause is `Forbidden`, waiting does not help: allow the manager's service account the
verb `get` on Secrets in the namespace that the message names. The manifests in `config/`
grant it for the whole cluster. If you cannot, set the `SwitchSystem` to `Observe` or remove
`spec.snmp`. Both end the claim of the SNMP settings, and `Observe` also that of NTP.

## Prerequisites

`managementPolicy: Manage` needs `host` in the
[write ceiling](switchlet-reference.md#local-write-ceiling) of the switchlet, which is not in the
default ceiling of a switch that ZTP installs, and `--switchconfig-transactions`,
`--host-journal-dir` and, for the published image, `--host-unit-dir`.

You also need:

- A qualified host profile installed on the switch (see
  [Qualified native inputs](#qualified-native-inputs)). A `SwitchSystem` with only
  `syslog`, `dns` and `timeZone` does not need it.
- The [rollback watchdog](switchlet-reference.md#independent-rollback-watchdog), built from the
  same release: its heartbeat must cover the `management` and `system` table groups,
  and `system-services` for `syslog`, `dns` and `timeZone`.
  The ZTP installation installs both.

## Status

The conditions follow from [what the switchlet
reports](switchlet.md#status-of-the-network-and-host-objects).

Before it confirms a generation, the switchlet checks for management:

- kernel addresses
- source policy rules
- connected and default routes in SONiC's `default` policy table
- the active MAC, when managed
- gateway reachability

Saved CONFIG_DB and the generated `/etc/network/interfaces` are checked
independently.

## NTP

NTP supports the chrony and NTPsec image families.

The operator reconciles these NTP global inputs and the configured server set:
`admin_state`, `authentication`, `dhcp`, `server_role`, `src_intf`, `vrf`.

Native readiness requires all of:

- the qualified generated config
- an active service
- the daemon's actual configured sources
- proof that the running daemon consumes the declared generated file

An NTPsec DHCP-file override or a chrony alternate-config argument cannot satisfy
this proof.

**Qualified configuration.** The current image profiles qualify:

- NTP enabled
- DHCP enabled
- server role disabled
- authentication disabled
- eth0/default source routing

Other global transitions, authenticated NTP, pools and per-server options fail
closed.

**Server names.** NTPsec source readback requires numeric server addresses. NTPsec
hostnames are rejected in image-specific preflight, before any CAS, generated-file
write or activation. chrony supports the original server names.

Configured-source convergence is separate from synchronization with a peer, so an
empty server set is valid.

### Clock step at start (chrony)

Some platforms, such as the Dell Z9100, have no readable RTC (`hwclock` fails), so
the clock starts far off after a reboot. The qualified `chrony.conf.j2` ships
`makestep` commented out, so chronyd would slew for days. Declare a step instead:

```yaml
spec:
  ntp:
    servers: ["192.0.2.10"]
    makeStep:
      thresholdSeconds: 1   # step when the offset exceeds 1 s ...
      limit: 3              # ... during the first 3 clock updates after start
```

- The switchlet owns `/etc/chrony/conf.d/sonic-operator-makestep.conf`. It writes the
  file with fixed content (`makestep <thresholdSeconds> <limit>` plus a header) and
  restarts chronyd through the normal activation. Omitting `makeStep` removes the
  file.
- Any other directive in `conf.d`, `sources.d` or `/run/chrony-dhcp` still fails
  closed. A hand-written file at the owned path is replaced in `Manage`, and it
  never counts as declared configuration in `Observe`.
- The daemon probe reports the drop-in's digest and file identity, and the
  activation receipt records that identity. A drop-in rewritten or removed without
  a chronyd restart does not prove runtime.
- NTPsec has no equivalent setting, so `makeStep` is rejected for the NTPsec
  backend.

## SNMP

- Communities come from namespaced Kubernetes Secret key references. Omitting the
  reference declares an empty community set.
- An empty contact leaves the native contact input unowned.
- Read-write communities, read-write SNMPv3 users and `noAuthNoPriv` users are
  rejected by this profile.
- Secret values never appear in status, events, logs, annotations or recovery
  journals. Native command stderr is discarded, and RPC/controller errors use fixed
  messages.

**Runtime proof** compares the generated config, checks a durable causal activation
receipt and, when a community exists, performs an authenticated SNMP GET for the
configured location and contact. Each SNMPv3 user gets its own authenticated (and,
for `authPriv`, encrypted) SNMPv3 GET.

### SNMPv3 users

`spec.snmp.users` owns the complete `SNMP_USER` table: declared users are written,
and users that are no longer declared are removed. Omitting the list declares no
users. Every user is read-only.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchSystem
metadata:
  name: sw-mgmt-001-system
spec:
  switchRef:
    name: sw-mgmt-001
  managementPolicy: Manage
  snmp:
    location: rack-a
    users:
      - name: monitor              # securityLevel defaults to authPriv
        authPasswordSecretRef:
          namespace: sonic-operator-system
          name: sw-mgmt-001-snmp-v3
          key: auth
        privPasswordSecretRef:
          namespace: sonic-operator-system
          name: sw-mgmt-001-snmp-v3
          key: priv
```

| Field | Values |
| --- | --- |
| `name` | 4–32 characters: `A-Z a-z 0-9 . _ -` |
| `securityLevel` | `authPriv` (default) or `authNoPriv` |
| `authProtocol` | `SHA` (HMAC-SHA-96, default) |
| `privProtocol` | `AES` (AES-128-CFB, default for `authPriv`). Not allowed with `authNoPriv`. |
| Passphrases | 8–64 printable ASCII characters without whitespace, `"`, `'`, `\`, `#`, `@` or `:` |

SONiC's `snmpd.conf.j2` renders passphrases as unquoted Net-SNMP tokens, so the
switchlet rejects anything outside these rules instead of quoting it. Like communities,
passphrases are stored in plaintext in CONFIG_DB and `/etc/sonic/config_db.json`,
which is how SONiC stores them natively.

#### Persisted USM users

Net-SNMP writes every loaded user, with its localized keys, to
`/var/lib/snmp/snmpd.conf` inside the SNMP container when it starts and stops. It
reads that file *after* the rendered `/etc/snmp/snmpd.conf`. A plain restart would
therefore keep a rotated user's old key and leave removed users loaded in USM.

- If the persistent file contains `usmUser` records, activation runs
  `systemctl stop snmp.service`, removes only those records with a bounded
  `docker cp` round trip that keeps the file's owner and mode, and then runs
  `systemctl start snmp.service`. Engine ID, boot counter and other persistent state
  are kept. Without persisted users, activation still uses a plain restart.
- The daemon probe reports the persisted user *names* (never keys). Runtime proof
  requires them to match the declared users exactly.
- Backup (`snmpd.0.conf`) or local (`snmpd.local.conf`) files in the persistent
  directory are also read by Net-SNMP and fail closed.

### `/etc/sonic/snmp.yml`

The SNMP startup chain imports `/etc/sonic/snmp.yml` before rendering CONFIG_DB.
`SwitchSystem` therefore also owns this file: it verifies existing YAML semantically
and atomically writes its typed, JSON-compatible YAML with mode 0600 before
activation. This prevents a removed community from being reimported on restart. No
other tool may own the content of this file.

### Daemon identity checks

Both qualified SNMP images use the compiled default config path rather than `-c`.
Read-only host-root probes verify the exact native argv, executable identity, mapped
Net-SNMP library bytes and the absence of configuration overrides. These probes need
permission to read the target's `/proc` environment and `map_files`; if proof is
missing, the check fails closed. Comparing mapped bytes handles the overlayfs
device-ID difference on the older image without accepting a replaced or deleted
loaded library.

### Activation receipts

Daemon load proof does not compare file times against a reconstructed process start
time. Instead, private activation records under `native-runtime/` in the host
journal directory bind the owner, target, revision and profile identity to the boot
ID, PID, boot-relative start ticks and opaque file identity.

- File timestamps are compared only for equality, so clock steps in either
  direction cannot certify an unrestarted rewrite or invalidate an unchanged receipt.
- Credentials and credential-derived config digests are never stored in receipts.
- A daemon that is already running without a receipt reports
  `RuntimeVerified=false`. `Manage` performs a qualified activation to establish
  proof. A reboot, a different process or a modified config requires a fresh
  activation. `Observe` cannot create this proof from matching files or Redis.
- A receipt of an earlier revision of the same object still counts when every
  setting and file is as declared. A change that alters no setting, for example of
  `managementPolicy`, therefore restarts nothing.

### Stopped SNMP container

A stopped SNMP container is inspected, and its fixed consumer files are hash-checked
using bounded `docker cp` archive reads. Its candidate template is validated with
host `cfggen` from a private temporary file.

- Only that qualified existing container ID may be started. No image is pulled and
  no container is created.
- A failed start is retried in the next Get/Ensure cycle.
- Unknown entrypoints, unqualified consumer bytes and malformed archives stay blocked.

### Start limit of snmp.service

SONiC allows `snmp.service` 3 starts in 20 minutes. Each change of a `SwitchSystem`
with `spec.snmp`, also of its NTP settings, restarts the service, and so does its
rollback. When systemd refuses a start, the message contains `ServiceStartLimitHit`
and says when another start is allowed. The switchlet does not reset or bypass the
limit.

| When | What you see | What the switch runs |
| --- | --- | --- |
| The start is refused while a generation is applied | The generation is `RolledBack` with the message. It is not attempted again until the SwitchConfig changes. | The previous settings. The rollback starts the stopped SNMP container with `docker start`, so SNMP answers, but `snmp.service` stays `failed` (`start-limit-hit`). |
| `snmp.service` is still failed when the next SNMP change arrives | The generation is `NotApplied` with the message. Nothing is written, and it is retried on its own. | The previous settings. |
| The restart of a rollback is refused | `rollback incomplete, retrying`, with the message. The next attempt starts the stopped container. | The previous settings once the rollback has finished; `snmp.service` stays `failed`. |

The manual step, on the switch:

1. After the time in the message, run `systemctl start snmp.service`. To do it at
   once, run `systemctl reset-failed snmp.service` first. Waiting alone is not
   enough: nothing else starts the service.
2. A `NotApplied` generation is then applied. After `RolledBack`, change the setting
   again, so that there is a new generation.

systemd does not report how many starts are left. The switchlet can therefore refuse
a change in advance only after a start has been refused, not when the last allowed
start has been used. To stay below the limit, make several SNMP changes in one step.

The NTP daemon (`chrony.service` or the NTPsec service) is restarted the same way. A
start limit there is reported with the same message, but not checked in advance.

## Syslog, DNS and time zone

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchSystem
metadata:
  name: leaf1
spec:
  switchRef:
    name: leaf1
  managementPolicy: Manage
  syslog:
    servers:
      - address: 192.0.2.10
      - address: 2001:db8::10
        port: 1514
        protocol: tcp      # udp or tcp
        severity: warn     # and everything more severe
  dns:
    servers: ["192.0.2.53", "2001:db8::53"]
    replaceDHCP: true      # see below
  timeZone: Europe/Berlin
```

Each part is optional. A part that you leave out is not touched, and a part that you
remove again stays on the switch as it is.

SONiC's `hostcfgd` puts these settings into effect while the switch runs. The switchlet
writes CONFIG_DB, waits for that, and restarts `rsyslog-config` or `resolv-config`, or
sets the time zone itself, if it does not happen within about 20 seconds. A generation is
confirmed only when the switch runs the declared settings.

| Part | CONFIG_DB | What the switchlet verifies on the switch |
| --- | --- | --- |
| `syslog` | `SYSLOG_SERVER` | `/etc/rsyslog.conf` forwards to exactly these servers with their severities (the switch's global severity for a server without one), and `rsyslogd` was started after the file was written. Whether a server receives the messages is not checked. |
| `dns` | `DNS_NAMESERVER` | `/etc/resolv.conf` has exactly these servers. Whether they answer is not checked. |
| `timeZone` | `timezone` of `DEVICE_METADATA\|localhost`; no other field of this row is written | `/etc/localtime` is the declared zone |

- **Syslog servers** are IP addresses, because SONiC 202611 does not resolve names there. A
  field that you do not set is not written; SONiC then uses port 514, UDP, and the
  switch's global severity. An empty list declares that there are no servers. A server on
  the switch with a source address, a VRF or a filter cannot be declared, and a first claim
  is refused. Forwarding rules in `/etc/rsyslog.d` are neither read nor changed.
- **Taking syslog servers over.** The first claim is refused unless every server in
  `/etc/rsyslog.conf` and in `SYSLOG_SERVER` has the same address, port, protocol and
  severity as a declared one. A server for which you declare no severity must run with the
  switch's global severity (`SYSLOG_CONFIG|GLOBAL`, or every message if that is not set).
  The message names the address, port, protocol and severity to declare. If somebody
  edited `/etc/rsyslog.conf` so that it differs from CONFIG_DB, and you want to give that
  up, run `sudo systemctl restart rsyslog-config` on the switch, then change the object.
- **DNS servers** are one to three IP addresses. SONiC sorts them, so their order has no
  meaning.
- **DNS servers from DHCP.** With a static DNS server, SONiC no longer uses the servers and
  search domains that `eth0` got from DHCP. The first claim is therefore refused while
  the switch uses servers or search domains from DHCP that are not declared. Set
  `dns.replaceDHCP: true` if the declared servers should take their place. Set it also if
  a reinstalled switch starts with DHCP: it then gets its DNS servers back without a manual step.
  `replaceDHCP` never replaces a server that somebody set by hand.
- **DNS servers set by hand outside CONFIG_DB.** `/etc/resolv.conf` is generated by
  `resolvconf`. It has the servers from `DNS_NAMESERVER` or DHCP and, in addition, those in
  the files `head`, `base` and `tail` in `/etc/resolvconf/resolv.conf.d`. The first claim is
  refused if one of these is not declared, because no CONFIG_DB row can take its place. To
  give such a server up:

  1. Find the file on the switch:

     ```sh
     grep -rE 'nameserver|search|domain' /etc/resolvconf/resolv.conf.d /run/resolvconf/interface
     ```

  2. Remove the line there, for example with `sudo vi /etc/resolvconf/resolv.conf.d/head`,
     and run `sudo systemctl restart resolv-config`. If no file has the server, somebody
     edited `/etc/resolv.conf` itself, and the restart alone removes it.
  3. Change the object, so that there is a new generation. The switch does not attempt the
     refused one again.

  You can also declare the server and keep it. But while the file has it, the switch
  uses it in addition to the declared ones: a generation that then drops it from the object is
  rolled back, until you remove it from the file. The search domains in these files cannot
  be declared.
- **The time zone** must be one that `timedatectl list-timezones` lists on the switch.
  Otherwise the generation is refused before anything is written. The same happens if
  `/etc/localtime` is not a link to a time zone, because a rollback could not restore it.

A rollback restores the rows, waits until the switch runs what it ran before, including the
servers from DHCP, and sets the time zone back. If a service does not follow, the rollback
stays incomplete and is repeated; the message names the setting and the manual step.

These settings need a switchlet and a rollback watchdog of a release that knows them:

- An older switchlet ignores them. The `SwitchSystem` then has `Applied` `False` with
  reason `NotSupportedBySwitchlet`. NTP and SNMP of the same object are applied.
- With an older watchdog, a generation that has them is refused with nothing written:
  `the rollback watchdog cannot restore table group "system-services"; upgrade it`. See the
  [known gaps](switchlet.md#known-gaps).

## How it is applied

`SwitchManagement` and `SwitchSystem` in `Manage` policy are part of the switch's
`SwitchConfig` generation, together with the network kinds. The switchlet applies
them only inside its transaction engine (snapshot, journal, rollback watchdog,
apply, verify, confirm, persist); see also [System and
management](/usage/switchlet#system-and-management).

The transaction snapshot has the settings, SNMP credentials included, like the
saved configuration that holds the same values. Keep the transaction journal
directory private (0700).

- **Deadline.** A generation with a management or system entry has a 120-second
  commit-confirm deadline instead of the default 60 seconds (the longest deadline of
  the generation's table groups wins; deadlines are not added up). 30 seconds of the
  120 are kept for the confirmation, so applying and verifying may take 90.
  For management, a changed MAC cycles the link, the switchlet pings every gateway, and the switchlet must reach kube-apiserver again over a new connection. For system, the
  switchlet renders the NTP and SNMP configuration with `sonic-cfggen` several times and
  restarts the NTP daemon and the SNMP container, which took more than 45 seconds on a
  Dell Z9100. When the time runs out,
  the rollback reason says `out of time` and names the deadline.
- **Rollback.** An unconfirmed or failed generation restores the host tables the
  generation's host kinds write (`MGMT_INTERFACE` rows of eth0; `NTP`, `NTP_SERVER`,
  `SNMP`, `SNMP_COMMUNITY`, `SNMP_USER`; `SYSLOG_SERVER`, `DNS_NAMESERVER` and the
  time zone), the native files
  (`/etc/network/interfaces`, the boot MAC files, the NTP configuration and drop-in,
  `/etc/sonic/snmp.yml`) byte for byte, the management addresses, routes and MAC,
  restarts the NTP or SNMP daemon when it changed, and restores the object's claim
  in the host record. Rows of other interfaces and every other table stay as they
  are. Nothing is saved to `config_db.json` before the generation is confirmed.
- **A rollback that is interrupted.** Before its first write, the rollback records
  under `native-runtime/` what it still owes: the restart of the NTP or SNMP daemon, or
  the management interface. When it is repeated, also after a crash or a reboot, it
  does that work even though the settings are restored already. It is done only when
  the NTP daemon runs (unless the restored settings disable NTP) and snmpd runs the
  restored users.
- **A daemon that does not restart.** The rollback restores everything else, the
  management interface and the network settings included, but it stays incomplete:
  `rollback incomplete, retrying` names the service, and other writes stay frozen. Find
  the cause on the switch, for example with `systemctl status chrony.service`. The
  restart is repeated and the rollback then finishes on its own.
- **Address moves.** A change after which the switch still reaches kube-apiserver is
  kept, any other is rolled back. Nothing else needs the management address: update
  what you use to reach the switch.
- **Snapshot.** A management generation whose snapshot cannot read the
  management runtime (addresses, routes, MAC) is refused before anything is
  written. An SNMP rollback restarts the daemon only through the stop, scrub
  and start of its persisted USM users; when that fails, the rollback is
  retried until the daemon runs exactly the restored users.
- **In place already.** A setting that the switch holds for the object and that is
  verified (configuration, runtime, gateway, persistence) is not sent again.
- **Claims.** A setting that the switch's host record holds for another object is
  refused (`ConflictingClaim`). The configuration stays when its object is deleted, and the
  claim is given up, inside the transaction of the generation that drops it. That
  generation has the 120-second deadline too.
- **Unfinished management change.** While the host journal holds a management
  change that awaits its recovery, no generation is applied. The watchdog rolls it back
  at its deadline.
- **External programs.** The host kinds need the switch's programs
  (`sonic-cfggen`, `python3` for the daemon check, `chronyd`, `chronyc` or
  `ntpq`, and `ip` for the `eth0` writes) and the qualified host profile. The
  published switchlet image has none of them; with `--host-unit-dir` the switchlet
  runs them on the host as systemd transient units (see
  [Host units](switchlet-reference.md#host-units)). SNMP also needs
  [SONiC container access](switchlet-reference.md#sonic-container-access). When one is
  missing, the change, and a rollback that needs it, is refused before
  anything is written, naming what is missing, and the
  generation is rolled back.

## The rollback watchdog

Management changes can cut off connectivity, so rollback runs on the switch itself,
independently of the switchlet and Kubernetes. The ZTP installation installs the
watchdog; the steps below are for a switchlet that you install yourself.

### Installation

1. Build and install `sonic-operator-host-recovery` separately from the switchlet.
2. Install and enable the service and timer from `config/switchlet/`.
3. Do not include it in switchlet self-updates. It must keep running while the switchlet is
   down.
4. Create its configuration at `/etc/sonic/sonic-operator-host-recovery.json`,
   owned by root with mode 0600:

```json
{
  "journalDir": "/host/sonic-operator-host-journal",
  "redisAddress": "127.0.0.1:6379",
  "networkJournalDir": "/host/sonic-operator-network-journal"
}
```

Requirements for this configuration:

- These paths must match every reader and writer. The switchlet also needs
  `"transactionJournalDir": "/host/sonic-operator-transaction-journal"`, the
  switchlet's transaction journal, so that the watchdog is also the independent
  rollback watchdog of SwitchConfig transactions.
- The host journal directory must already exist as a private, root-owned directory.
- The switchlet requires exactly the same configuration before it enables host writes.
- Keep `--host-journal-dir` configured on every cooperating switchlet after first use.
- Overlapping journal locations are rejected.
- Existing data in `/var/lib/sonic-operator/host` needs a deliberate migration. It is
  never adopted, copied or removed automatically.

The standalone command uses `NewRecoveryEngine(RecoveryConfig, backend)` to bind the
host journal and every configured dependency journal before creating the native
backend and engine, so dependency recovery uses the same host path even when the
switchlet is absent.

### Writer exclusion

Host mutation acquires locks in this order, and holds them through snapshot,
publication and dispatch:

1. config mutex
2. network journal
3. host journal

A read of the host settings can take seconds on a slow switch, so it does not hold
the host journal lock meanwhile. The switchlet reads the host record, observes the
switch without the lock, and then takes the lock again: it returns the observation
only if the record file, the artifact reservation, the transaction journal and the
host installation are the same as before. Otherwise it discards the observation and
observes once more under the lock. It observes under the lock from the start while a
management change, a SwitchConfig transaction or an artifact operation is pending,
and for management settings of a switch with an imported boot MAC hook. A switchlet runs
one such observation at a time.

While management has a pending transaction, other network and
interface writers are blocked. Your deployment tooling must keep these shared guards
in place. A writer that is already pending prevents host intent publication.

If a network operation is pending as well, the local watchdog may finish that one
already-recorded dependency under all locks and the host baseline/candidate scope,
using its existing fingerprint and activation checks. It never substitutes a new
desired operation. Multiple pending dependencies stay `RecoveryBlocked` instead of
being replayed.

`CheckPending(dir)` does not acquire a reverse host lock. It syncs the directory,
reads an authenticated record while keeping its open-file identity, syncs again, and
then confirms the directory entry still has that identity before accepting
completion or absence. A changed entry or a failed post-read sync keeps the fence in
place. A configured directory that is missing or inaccessible is an error, not
evidence that nothing is pending.

### Rollback

Before activation, the host engine fsyncs a typed rollback record with the previous
working management configuration, active MAC, owner, target, transaction ID and
deadline.

- On Linux, deadlines use boot ID and uptime, so NTP clock corrections cannot
  postpone recovery.
- A reboot invalidates the old deadline, and the previous state is restored at the
  next watchdog run. Process restarts keep the transaction.
- The timer checks every five seconds. Recovery is bounded by the service timeout,
  and candidate activation is bounded inside the rollback window.

### Behavior on lost connectivity

- The switch rolls back locally, without Kubernetes.
- A rolled-back generation is latched so the link does not flap through repeated
  retries. Fix the cause and change the declaration before trying again.
- Recovery can resume after a partial write. It restores only typed management
  fields, regenerates native interfaces, restores the MAC and policy routes, and
  verifies the save.

## Qualified native inputs

### Host profile

Install the image and template qualification as
`/etc/sonic/sonic-operator-host-profile.json` using your artifact tooling. Without a
matching qualification, the corresponding native ownership claim is refused.

| Field | Content |
| --- | --- |
| `imageSHA256` | Exact bytes of `sonic_version.yml` |
| `interfacesSHA256` | Interfaces template |
| `ntpBackend` | `chrony` or `ntpsec` |
| `chronySHA256` / `ntpsecSHA256` | NTP template for the selected backend |
| `snmpSHA256` | The SNMP container's `/usr/share/sonic/templates/snmpd.conf.j2` |
| `consumerSHA256` | Map of fixed consumer names to hashes (below) |

`consumerSHA256` keys identify the installed generators, startup programs and native
consumers. Their paths are fixed in code.

| Area | Keys |
| --- | --- |
| Interfaces | `interfaces-generator` |
| NTP | `ntp-generator`, `ntp-startup`, `ntp-daemon` |
| SNMP | `snmp-init`, `snmp-startup`, `snmp-importer`, `snmp-supervisor-template`, `snmp-daemon`, `snmp-library` |

The two profiles in `config/switchlet/profiles/` contain hashes measured read-only on the
supported image families:

| SONiC image | NTP backend | Template |
| --- | --- | --- |
| `202411.1216684-48c2d4c3e` | NTPsec | `ntp.conf.j2` |
| `202511.1217682-4784cca11` | chrony | `chrony.conf.j2` |

Rules for profiles:

- If a switch still has a legacy MAC activation, generate a new immutable profile
  that adds its `legacyMACHooks` entry from measured import metadata. Never patch the
  live profile or the measured base profile.
- Every recovery reader must understand `macOwned`, `observedActiveMAC`, causal
  receipts and artifact reservations before publication.

### Legacy MAC hooks

If a switch already has a management MAC helper, your tooling must first import it unchanged. A `legacyMACHooks` entry then allows adoption of the equal
state while the old boot hook stays in place.

| Field | Description |
| --- | --- |
| `kind` | `management-mac-python` or `management-mac-shell` (deprecated legacy names: `dc-management-only`, `set-management`) |
| `hookSHA256` | Exact hook hash |
| `helperSHA256` | Exact helper hash |
| `baseMAC` | Switch base MAC |
| `mac` | Management MAC set by the hook |
| `addresses` | Original typed address list |
| `hostname` | Required for `management-mac-python`, optional for the legacy `dc-management-only`; must not be set for the shell helper |

- `management-mac-python` requires `hostname` because that helper selects its MAC by
  hostname. Qualification fails unless the switch reports that hostname.
- All executable paths are fixed by the kind. The profile cannot supply a command or
  path.
- Address and MAC changes stay blocked while a conflicting legacy activation exists.
- Equal-state adoption writes the equivalent typed boot input and the new fixed
  drop-in without changing the active MAC or cycling eth0. Only after that should the
  old hook be removed.

### Managed boot files

| File | Purpose |
| --- | --- |
| `/etc/sonic/sonic-operator-management.json` | Typed management boot input |
| `interfaces-config.service.d/90-sonic-operator-management.conf` | Fixed systemd drop-in that activates it |

Both are generated from the resource. If you omit the MAC, that field is not owned.
The local boot helper restores management policy-table routes after an actual MAC
link cycle. Device, base and front-panel MAC values are never changed.

## Testing

Unit tests cover closed validation, credential redaction, no-op adoption, native
drift, partial-dispatch recovery, wall-clock changes and reboots, fresh-connection
confirmation and blocked retry. Native fixture tests distinguish Redis, generated
files, addresses, routes and MAC. Controller tests cover Secret resolution; the envtest suite validates installed
CRD schemas.

Local integration tests use a disposable Redis fixture with per-child ACL identity,
independent kernel and saved-file state, and real worker termination at 13 rollback
boundaries. They cover field-delta CAS, gateway-less NULL rows, legacy dependency
recovery and publication interleavings.

### Read-only qualification against real switches

`TestNativeReadOnlyQualification` is opt-in and skipped by default. It runs the real
native backend through a command-allowlisted SSH adapter, verifies the current
management runtime and system configuration/persistence, and rejects an unapplied
synthetic declaration. The profile is supplied in memory. The test never installs a
profile or calls mutation, save, restart or CAS methods. System runtime adoption
stays unproven without a causal activation receipt.

It reads its targets from these environment variables (see the test for details):

| Variable | Purpose |
| --- | --- |
| `SONIC_HOST_READONLY_QUALIFY` | Set to `1` to enable the test |
| `SONIC_HOST_READONLY_TARGETS` | Switches to inspect |
| `SONIC_HOST_SSH_ROOT` | Workspace root; the SSH configuration references its identity key relative to it |
| `SONIC_HOST_SSH_CONFIG` | SSH configuration to use |
| `SONIC_HOST_READONLY_MAC_HOOKS` | Legacy MAC hook declarations for the targets |

```sh
SONIC_HOST_READONLY_QUALIFY=1 \
SONIC_HOST_SSH_ROOT=/path/to/sonic \
GOMAXPROCS=3 go test -p 2 ./internal/switchlet/host \
  -run '^TestNativeReadOnlyQualification$' -v -count=1
```
