# Operator commands and kubectl sonic

Operator commands go through the Kubernetes API, so RBAC and the API audit
log apply to them. There is no other command path to a switch: the
`kubectl sonic` plugin writes the switch's `SwitchCommand` object, the
switch's switchlet runs the request and writes the result to its status.

This needs an enrolled switch whose [switchlet](switchlet.md) runs with
`--switchlet-commands`, which is off by default. To let ZTP install switchlets
with it, start the manager with its own flag `--switchlet-commands`; see
[Installing the switchlet](provisioning.md#installing-the-switchlet). A
[switchlet upgrade](../site-artifacts.md#switchlet-upgrade) keeps the setting.
Without it a request stays unanswered; `kubectl sonic status` and `preflight`
work. To turn it on for one switch only, see
[Turn on operator commands on one switch](#turn-on-operator-commands-on-one-switch).

## Turn on operator commands on one switch

The manager's flag applies to every switch that runs the ZTP script. For a single
switch, add a systemd drop-in on it, while no generation is being applied. Do not
edit the unit itself: the script and the supervisor then refuse to replace it.

```sh
unit=/etc/systemd/system/sonic-operator-switchlet.service
sudo mkdir -p "$unit.d"
printf '[Service]\nExecStart=\n%s --switchlet-commands\n' "$(grep '^ExecStart=' "$unit")" |
  sudo tee "$unit.d/switchlet-commands.conf"
sudo systemctl daemon-reload
sudo systemctl restart sonic-operator-switchlet
```

The drop-in holds a copy of the whole command line, which wins over the unit. When
the unit changes, for example its write ceiling after another run of the ZTP
script, run the commands again. To turn operator commands off, remove the file,
reload systemd and restart the service.

Turn them off before a [switchlet upgrade](../site-artifacts.md#switchlet-upgrade)
from the cluster, and on again afterwards. The artifact supervisor accepts the new
version only if it runs with the command line of the unit; with the drop-in it
rolls the upgrade back.

## SwitchCommand

There is one `SwitchCommand` per switch in `sonic-switches`, with the
[name of the switch's objects](provisioning.md#names-of-the-switchs-objects)
(`status.switchObjects.name` of the Switch). It holds at most one pending request:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchCommand
metadata:
  name: leaf1-g1
  namespace: sonic-switches
  labels:
    sonic.k8c.io/switch: leaf1
  ownerReferences:
  - apiVersion: sonic.k8c.io/v1alpha1
    kind: Switch
    name: leaf1
    uid: <uid of the Switch>
    controller: true
spec:
  request:
    id: 20261212t150405-1a2b3c4d
    command: ShowInterface
    interface: Ethernet0
    timeoutSeconds: 30
    issuedAt: "2026-12-12T15:04:05Z"
    notAfter: "2026-12-12T15:09:05Z"
status:
  requestID: 20261212t150405-1a2b3c4d
  command: ShowInterface
  phase: Succeeded
  reason: Completed
  executedBy: switch:leaf1:3f2a9c0d1e2b:1
  bootID: 6f1c3c1e-58d4-4b6a-9a51-0f0e5d3c2b1a
  output: |
    {...}
```

- `spec.request.id` identifies the request. The switch runs each id at most
  once.
- For a `Reboot`, the switch itself guarantees that, independent of
  `status` and of the object: before it runs a `Reboot` it writes the id
  to its record of executed requests (see
  [The switch's record of executed Reboots](#the-switchs-record-of-executed-reboots)),
  which survives restarts of the switchlet, reboots, and a replacement of
  the switchlet whose record directory is mounted from the host. An id in the
  record is refused (`Refused`, reason `AlreadyRun`), also when another
  request ran in between, when the `SwitchCommand` was deleted and created
  again, or when `status` was reset. If the record cannot be read or
  written, or is full, no `Reboot` runs (`Refused`, reason
  `RecordUnavailable`); this is checked before `status` says `Running`.
  Read commands still run. A `Reboot` found `Running` after a restart is
  judged by the record alone, never by `status` (see below).
- A request is immutable. kube-apiserver refuses a new request while the
  previous one has not finished (`status.requestID` equals its id and
  `status.phase` is `Succeeded`, `Failed` or `Refused`), and a new request
  whose id equals `status.requestID`: the switch already reported that id
  and would never run it. Removing `spec.request` allows a new request
  with a new id at once, but a request the switch already started runs to
  its end; `kubectl sonic cancel` therefore removes only a request the
  switch has not started or has finished, and `kubectl sonic cancel
  --abandon` a started one only once it is overdue (see
  [A request that is never reported](#a-request-that-is-never-reported)).
- The switchlet runs one request at a time. It sets `status.phase: Running`,
  with the kernel's boot ID (`/proc/sys/kernel/random/boot_id`) in
  `status.bootID`, before it runs anything, and runs nothing if that write
  fails. A request it finds `Running` after a restart is not run again. It
  is reported `Failed`, reason `Interrupted`, except a `Reboot` after which
  the switch runs in another boot: if the current boot ID differs from the
  boot ID in the switch's record entry of that request, the reboot is
  reported `Succeeded`, reason `Rebooted`, with both boot IDs in
  `status.message`. `status.bootID` is never taken as evidence: others may
  be able to write it. The record entry is written before every reboot, so
  a `Reboot` whose id the record does not hold never ran (the switchlet
  stopped between the `Running` write and the record, or someone else
  wrote `status`), unless the record was created after the request was
  issued (an earlier record may have been lost; then no claim is made
  either way). The switch records that id first, so that it does not run
  later, and only then reports it `Failed`/`Interrupted` with a message
  that says so. While the id cannot be recorded (the record is read-only,
  full or the disk is full), `status` stays `Running`, its message says
  why, and the switch tries again. Without evidence (the same boot, no
  boot ID in the record, a boot ID that cannot be read, or a record that
  cannot be read) a `Reboot` is reported `Failed`/`Interrupted`; the switch
  does not run it while it cannot read its record. The boot ID does not move with steps of the wall
  clock, unlike a boot time. The switchlet cannot tell a boot the request
  caused from another restart after it. A `Running` request of a
  `SwitchCommand` of another `Switch` object of the same name is left as it
  is.
- For read commands, at most once relies on the integrity of `status`.
  Whoever may write `switchcommands/status` (the switch itself, and any
  cluster user granted it, such as an approver ServiceAccount with broad
  status rights) can reset `status.requestID` and so make the switch run a
  still pending read again; a `Reboot` is protected by the switch's record.
  Grant that write to nobody but the switch.
- One switchlet serves a switch. A second switchlet process for the same
  switch (for example a second switchlet started by hand) that does not share
  the record would find the first one's `Running` request and report it
  `Interrupted` while it still runs. If both share the record, a process
  that handles a `Reboot` holds an `flock` on the file
  `executed-requests.json.claim` in the record directory, from before it
  admits the request until its result is written: the other process leaves
  that `Reboot` and its status alone meanwhile (it logs "not handling it
  now" and tries again), so it neither records the id as never started nor
  reports the `Running` status as `Interrupted`. The kernel releases the
  lock when the process ends, so a `Running` request left by a process that
  died is judged as after a restart. A `Reboot` runs at most once either
  way. Run one switchlet per switch.
- The switch runs requests only from a `SwitchCommand` whose controller
  owner reference is its own `Switch` object: the tag in the switch's
  identity is derived from that object's UID. A `SwitchCommand` left behind
  by a deleted `Switch` of the same name is refused with reason
  `NotForThisSwitch`. `kubectl sonic` creates the object with that
  reference on first use. The CSR approver, which writes the switch's other
  objects, does not create it: whoever can create a `SwitchCommand` can run
  commands.
- `status.output` keeps the first 64 KiB of output (switchlet flag
  `--switchlet-command-output-bytes`, at most 256 KiB);
  `status.outputBytes` is the full size and `status.outputTruncated` says
  whether it was cut.
- `spec.request.timeoutSeconds` (1 to 300, default 30) bounds the run.
  A command that does not finish in time is `Failed`, reason `Timeout`.
- A result kube-apiserver cannot store (the encoded object above 1 MiB, for
  example output that JSON escapes heavily, or a write refused as invalid
  or forbidden, or refused six times) is written without its output, with
  `status.message` saying so, so that it does not hold up later requests.
  If even that cannot be written the result is given up; the request is
  never run again. The result of a started request is written only over a
  `status` of that request: if `status` describes another request by then,
  the result is dropped.

### Validity

A request carries `spec.request.issuedAt` and `spec.request.notAfter`, the
window in which the switch may start it. The switch refuses a request it
comes to after `notAfter` (`Refused`, reason `Expired`), for example
because its switchlet was down or not running with `--switchlet-commands`
when the request was issued, and never runs it later. kube-apiserver keeps
`notAfter` after `issuedAt` and at most 1h after it, and requires both on a
`Reboot`. A `Reboot` without them (one stored before these fields existed)
is refused as `Expired` too. A request of another command without them is
valid until it is removed.

`issuedAt` is the issuer's clock, `notAfter` is checked against the
switch's clock. The switch refuses a request whose `issuedAt` lies more
than 2 minutes after its own clock (`Refused`, reason `NotYetValid`), so a
read starts at most 1h plus 2 minutes after the switch's clock read its
`issuedAt`. A switch's clock is often hours off right after a boot, until
NTP corrects it: a switch clock behind the issuer's by d starts reads up to
d after `notAfter`, one ahead by more than the validity refuses every
request as `Expired`. A `Reboot` is checked against kube-apiserver's clock
as well (below), and nothing that keeps a `Reboot` from running twice
depends on the switch's clock.

Before a `Reboot` the switch also reads kube-apiserver's clock, from the
HTTP `Date` header of a read of its `SwitchCommand` over its own
connection (its client certificate, the pinned kube-apiserver CA), and
refuses the request (`Refused`, reason `ClockMismatch`) when its clock and
kube-apiserver's differ by more than 2 minutes (plus half the round trip
and the header's one-second resolution), and as `Expired` or `NotYetValid` when
the request is outside its window on kube-apiserver's clock. A switch
whose clock is behind therefore does not start a `Reboot` that has really
expired. A request whose `Date` header cannot be read is retried; one
without a usable header is refused. Reads are checked against the switch's
clock only. What remains: the check is as good as kube-apiserver's clock
and its `Date` header (a second's resolution plus half the round trip), and the
times the switch writes to `status` (`startTime`, `completionTime`) are its
own clock, up to 2 minutes off from kube-apiserver's for a `Reboot` and
unbounded for a read. `issuedAt` and `notAfter` are not set by kube-apiserver: a user who may write
`SwitchCommand` and sets `issuedAt` in the future while no switchlet serves
the switch can still schedule a request for when the switch's clock
reaches that time (minus 2 minutes), within the 1h window. That user may
run the command at that time anyway.

`kubectl sonic` sets `issuedAt` to now and `notAfter` to `--valid-for`
later (default 5m, at most 1h). When it gives up waiting (`--wait`) or is
interrupted (Ctrl-C), it removes its request if the switch has not started
it yet, and says whether it did; this is best effort (the removal may fail,
or the switch may start the request in between, and then it runs to its
end). `--no-wait` prints until when the switch may start the request.

A request refused as `Expired`, `NotYetValid` or `ClockMismatch` never runs
later; once the clocks are fixed, issue it again (`kubectl sonic` gives it a
new id).

### The switch's record of executed Reboots

The switch keeps the ids of the `Reboot` requests it started in a record on
its own storage: switchlet flag `--switchlet-command-record-dir` (default
`/host/sonic-operator-switchlet-commands`), one file
`executed-requests.json` with each id, `issuedAt`, `notAfter`, the time the
switch started it (on its own clock, for people only), the boot ID and the
object's UID.

- The directory is `0700` and owned by the switchlet's user; the file is
  `0600`, owned by that user, replaced atomically (written, fsynced,
  renamed, the directory fsynced). The directory is created with its
  missing parents (each `0700`, each parent fsynced after it). The switch
  walks the path from `/` one component at a time, never following a
  symbolic link, and works through the opened directory, so the path
  cannot be swapped between check and use. `/` and every parent must be
  owned by root or the switchlet's user and must not be writable by its group
  or everyone, unless it has the sticky bit (like `/tmp`): otherwise
  another user could rename the record away. A record that is missing is
  never read as an empty one.
- Every change of the record (create, add, rebase) holds an exclusive
  `flock` on the directory, from reading the file to replacing it, so two
  switchlets that share the directory (which they must not: one switchlet
  serves a switch) cannot write over each other's entries. Every holder
  keeps the lock for one read-modify-write. A switchlet that cannot take the
  lock within 2 seconds while it checks a new `Reboot` writes nothing and
  tries again later (the request is refused as `Expired` if it is no
  longer valid by then); one that cannot take it within 30 seconds when it
  records a `Reboot` it already marked `Running` refuses that `Reboot`
  with reason `RecordUnavailable` ("another process held its lock ... for
  longer than the switchlet waits"); the kernel releases the lock when the
  process that holds it ends, so a switchlet that died leaves none behind.
  Each write also carries a random name, so that a write over this switchlet's
  own by one that did not read it is noticed like a record that went back
  (see below), and a rebase (see `since` below) names the state it started
  from, so that another switchlet that shares the record does not take it for
  a record that went back and rebase it again in turn.
- It must be on host storage that survives a reboot, a replacement of the
  switchlet and a change of the SONiC image. On SONiC that is `/host`, the
  partition that holds every installed image; `/var/lib` is in the overlay
  of one image, so after an upgrade, or a fallback to the other image, it
  holds another, older record or none. When the switchlet runs in a container,
  mount the directory from the host at the same path (for example
  `-v /host/sonic-operator-switchlet-commands:/host/sonic-operator-switchlet-commands`).
  When the switchlet starts without a record, it logs a warning if the
  directory itself does not exist (as in a container without the mount,
  after every replacement) or if the old default directory below holds a
  record.
  A switchlet replaced with the directory mounted keeps working with the same
  record. Earlier releases used `/var/lib/sonic-operator/switchlet-commands`:
  nothing is migrated. A switch that starts with the new default creates a
  new record there (see below), so it refuses every `Reboot` for about an
  hour after the upgrade (see [Upgrading](#upgrading)); keep the old flag
  value instead if that hour matters or if you must not lose the
  reporting of a `Reboot` that is running during the upgrade.
- Reading the record never changes it, and no entry expires. The switch's
  wall clock is not trusted for anything that keeps an id in the record:
  it is often hours off after a boot until NTP corrects it, and it may
  step back as well.
- The record holds at most 256 entries. Only to make room for a new one,
  the switch drops one entry that cannot make a request run twice, in this
  order:
  - an entry of a request found `Running` that this switch never started
    (see [A request that is never reported](#a-request-that-is-never-reported));
    its `issuedAt` and `notAfter` are whatever status showed, so such an
    entry is dropped first (the oldest of them), at any time; only when
    there is none, the oldest of the following;
  - an entry whose `notAfter` kube-apiserver's clock, read by the switchlet
    just before (the clock check above), is more than an hour past, while
    neither its `issuedAt` nor its start time lies after that clock. The
    switch starts a `Reboot` only while kube-apiserver's clock is not past
    its `notAfter`, so a replay of that request is refused as `Expired`;
  - an entry issued more than 1h7m after kube-apiserver's clock: the
    switch never admitted it (it admits a request issued at most 2 minutes
    ahead). Earlier releases recorded requests found `Running` without
    checking them.

  This holds as long as kube-apiserver's clock does not step back by more
  than an hour. An entry without a `notAfter` is never dropped. When the
  record is full and no entry may be dropped, every `Reboot` is refused
  (`RecordUnavailable`, "it is full"). To clear it: stop the switchlet, remove
  from the file the entries whose `notAfter` lies more than an hour in the
  past on a correct clock (keep the file `0600` and valid JSON), and start
  the switchlet again. Do not delete the file: see below.
- The record is trusted only from a time on kube-apiserver's clock on, its
  `since`, which only ever moves forward. A `Reboot` issued before `since`
  plus 1h2m is refused, with reason `RecordUnavailable`: it may have run
  against an earlier state of the record. The hour covers a
  kube-apiserver replica whose clock was up to an hour behind when `since`
  was read (the same tolerance as for dropping entries); the 2 minutes
  cover an issuer whose clock is ahead. `since` is set:
  - when the record is created: when the switchlet starts, or when a
    `Reboot` comes, and there is none. The switchlet reads
    kube-apiserver's clock three times, each within 2 minutes of the
    switch's own clock, and takes the latest (when a `Reboot` comes, the
    reading of its clock check is a fourth). A missing record may mean
    that one was lost: a new disk, a switchlet container without the
    directory mounted, a removed directory. The switchlet logs a warning, louder
    when the `SwitchCommand`'s status shows a request this switch handled.
    On a new switch the record is created when the switchlet first starts,
    so this affects only a `Reboot` issued before or within an hour after
    that;
  - when the record goes back to an older or another copy while the
    switchlet runs (the file keeps an epoch and a count of its writes);
  - for a record of an earlier release, which has none: when the switchlet
    starts. Such a record may have dropped entries early on the switch's
    clock.

  Issue a refused reboot again; `kubectl sonic` gives it a new id. A
  `since` read from a kube-apiserver whose clock was ahead keeps refusing
  every `Reboot` until that clock passes it; to reset it, stop the switchlet,
  remove the record and start the switchlet again (it creates a new record).
- A `Reboot` issued before the switchlet started plus 7 minutes is refused
  as well, with reason `RecordUnavailable`. Across a restart of the
  switchlet the record may have come back as an older copy without being
  noticed: the switch booted another SONiC image (with an earlier
  release's `/var/lib` default), a disk or VM snapshot was restored, or an
  older copy was put back while the switchlet was stopped. Every request that
  ran before was issued before the switchlet started, so none runs again.
  The start is estimated on kube-apiserver's clock from the latest of the
  switchlet's readings minus the time since it started (on a monotonic
  clock, not the wall clock). Only readings within 2 minutes of the
  switch's own clock count (the clock check above); a `Date` that fails
  that check changes nothing. The estimate never lies after a later
  reading: one from a reading that was ahead is lowered to the next
  reading, so it refuses `Reboot`s for at most 7 minutes after the clock
  is right again. This covers a kube-apiserver clock that
  stepped back by up to 5 minutes between the run and the replay; a
  record that came back older together with a larger step is not
  covered. In practice: after the switch is back from a reboot, or the
  switchlet restarted, wait until the switchlet has run for a few minutes
  before the next `Reboot`.
- A `Reboot` found `Running` after a restart of the switchlet, without an
  entry in the record, is reported as never started (and recorded as such)
  only when the record vouches for it by the rules above, judged with a
  reading of kube-apiserver's clock that passed the clock check; otherwise
  (also when the clocks are more than 2 minutes apart) it is reported
  `Interrupted` with a message that the switch cannot tell, and it is not
  recorded. While kube-apiserver's clock cannot be read at all, it stays
  `Running`, and its message says that the switch cannot tell yet.

### A request that is never reported

A request the switch started stays `Running` until the switch reports it,
and while it is `Running` kube-apiserver refuses a new request. It may never
be reported: the switch does not come back after a `Reboot`, the switch
gave up writing the result (see above), the `Switch` is gone, or the switch
no longer serves this `SwitchCommand`.

- A request is due to be reported its timeout plus 15 minutes after
  `status.startTime`. A switchlet that is running and gave up the result of
  a request finishes it then itself, `Failed`, reason `Interrupted`, with a
  message saying that its outcome is not known to the cluster; it checks
  at every resync of its watch (10 minutes), and writes only over a
  `status` that still shows that request unfinished. It is never run
  again.
- `kubectl sonic cancel SWITCH` refuses a started request (exit 2): removing
  it would not stop it. The error says until when the switch should report
  it. `kubectl sonic run`, `show`, `diff` and `reboot` refuse a new request
  while one is pending, and say what can be done: remove one the switch has
  not started with `cancel`, wait for a started one, or abandon it once it
  is overdue.
- `kubectl sonic cancel SWITCH --abandon` removes a started request once it
  is overdue, and refuses before that. Overdue is counted on
  kube-apiserver's clock only: from the time kube-apiserver recorded for
  the latest write of the `SwitchCommand`'s status (the `managedFields`
  entry of the `status` subresource; the switch started the request by
  then) plus the request's timeout plus 15 minutes, against the `Date` of
  the response to a read of `/version` from the server in the kubeconfig.
  When the kubeconfig points at a proxy (`kubectl proxy`, an access
  gateway), that `Date` is the proxy's clock, and an abandon may come
  early by as much as that clock is ahead. `status.startTime` is the switch's clock,
  which may be hours off, and is not used for it. Without such a time the
  request is not abandoned. It does **not** stop the request: it may still
  be running, or may have run (a `Reboot` may have rebooted the switch),
  and the plugin prints a warning that says so. It writes, in the same
  update (with the `resourceVersion` it read), the annotation
  `sonic.k8c.io/abandoned-request` (`<id> <command> <phase> since <start>,
  abandoned at <time>`); the API audit log records who did it.
  `sonic-operator-switchcommand-editor-role` permits it; `status` is not touched. The
  switch ignores the annotation.
- The overdue check is advisory: whoever may edit the `SwitchCommand` (the
  same `sonic-operator-switchcommand-editor-role`) can remove `spec.request` with `kubectl
  edit` without it, and can write the annotation. `kubectl sonic status`
  therefore shows the annotation as a claim: "marked abandoned by
  annotation".
- Removing a `Running` `Reboot` and issuing a new one makes the switch
  reboot again when it comes back: the new request has a new id, and the
  switch runs it. Abandon a `Reboot` only when the switch is not coming
  back, or when a second reboot is acceptable.
- At most once per id still holds after an abandon: the switch's record
  refuses a `Reboot` id it started, kube-apiserver refuses a new request
  whose id `status.requestID` holds, and `kubectl sonic` gives every new
  command a new id. If the abandoned request is still running, the switch
  runs the next request after it, one at a time, and the abandoned
  request's result, if it is written, names its own id.
- Deleting the `SwitchCommand` also clears it; `kubectl sonic` creates it
  again on the next command. Prefer `--abandon`: it keeps `status` and
  records what was done.

### Commands

The allowlist is fixed (`internal/switchcommand`). There is no shell and no
free-form command line. The only values a user supplies are an interface
name, a VRF name, claims, and VLAN IDs with their members; all are checked
against strict patterns by kube-apiserver and again on the switch before they are
used.

| Command | What runs on the switch | Arguments |
| --- | --- | --- |
| `ShowVersion` | the switchlet's device read | |
| `ShowInterfaces` | the switchlet's interface list | |
| `ShowInterface` | the switchlet's interface read and its LLDP neighbor | `interface`, e.g. `Ethernet0`, `PortChannel1`, `Vlan100`, `Ethernet0.10` |
| `ShowPorts` | the switchlet's port list | |
| `ShowBGPSummary` | `/usr/bin/docker exec bgp vtysh -c "show bgp vrf all summary json"` | |
| `ShowIPRoute` | `/usr/bin/docker exec bgp vtysh -c "show ip route [vrf <vrf>] json"` | `vrf`: `default`, `mgmt` or `Vrf…` |
| `Diff` | the SwitchConfig, translated by the switchlet, read back entry by entry | |
| `Reboot` | a cold reboot through SONiC's host service (D-Bus `org.SONiC.HostService.reboot`) | |
| `Import` | the running configuration, read back as specs of the operator's kinds; see [Importing the running configuration](#importing-the-running-configuration) | |
| `ReleaseClaims` | the switchlet drops its ownership records of dropped configuration; see [Releasing kept configuration](#releasing-kept-configuration) | `claims`, 1 to 16, e.g. `BGP/switchlet-4f…` |
| `ClaimVLANs` | the switchlet records adopted VLANs and their members as the operator's; see [Claiming adopted VLANs](#claiming-adopted-vlans) | `vlans`, 1 to 16, each with its `vlanID`, the `switchVLANUID` of its `SwitchVLAN` and all of its `members` |

The exec commands run their argv directly with an empty environment. They
need the `docker` CLI and the `bgp` container on the switch; in the
distroless switchlet image they fail with `CommandFailed`.

Every command except `Reboot`, `ReleaseClaims` and `ClaimVLANs` only reads and
runs under every write ceiling, `observe-only` included. `ReleaseClaims` needs the
group `network` and the group of each claim's kind. `ClaimVLANs` needs the groups
`base` and `network`. `Reboot` runs only if the switch's
`--write-ceiling` includes the group `reboot`. No deprecated `--allow-*`
flag and no other group implies it, and a ceiling of only `reboot` stays
observe-only for every configuration write. Outside the ceiling the request
is `Refused`, reason `OutsideWriteCeiling`.

A `Reboot` is also `Refused`, reason `TransactionInFlight`, while a
SwitchConfig transaction is in flight: while the switchlet applies a
generation, during its commit-confirm window, while the transaction journal
holds an unfinished transaction (rolling back included), or when the
journal cannot be read within a few seconds. Nothing runs then; issue the
reboot again once the generation is confirmed or rolled back. While a reboot
runs, and after the host service accepted it while the switch shuts down,
the switchlet applies no generation, until the process ends or, if the
switch does not go down, for 10 minutes; a second `Reboot` in that time is
refused.

`ReleaseClaims`, `ClaimVLANs` and `Import` are refused in the same cases. While one
runs, the switchlet applies no generation; an `Import` holds them up only while it
reads the configuration, not while it works on what it read.

`Reboot`, `ReleaseClaims` and `ClaimVLANs` are also `Refused` while the switch is
[paused](/usage/switch-pause), reason `SwitchPaused`, and when the switch has no
`SwitchConfig` that would tell it whether it is paused, reason `PauseUnknown`.
A refused request does not run after the resume; issue it again. A switchlet
without the capability `pause` (`SwitchConfig.status.driver.capabilities`) does
not refuse them.

`Diff` never writes: it calls the switchlet's read of each entry
(`GetNetworkResource`). Values of keys that may hold secrets are replaced by
`<redacted>`, because the output is readable by everyone who may read the
`SwitchCommand`: keys with a word such as password, secret, token or psk
(at `_`, `-`, `.` and camelCase), and keys whose last word is `key` or that
name a community, except flags and selectors such as `send_community` and
`match_ext_community`, and `lacp_key`.

The `Diff` output is a compact JSON report that always fits the output
limit. Entries in sync are only counted (`inSyncEntries`); entries that
differ or could not be read are listed with their desired and observed
values. If those do not fit either, the report is cut at an entry boundary:
`truncated: true`, with `omittedEntries` and `omittedExtraClaims` counting
what is not listed, and `status.message` says that the report was cut.
`kubectl sonic diff` then shows a partial diff, says so, and exits with 1.
Raise `--switchlet-command-output-bytes` to see everything.

### Importing the running configuration

`kubectl sonic import SWITCH` prints manifests that describe what a switch runs,
to bring a switch that is configured already under the operator:

```sh
kubectl sonic import leaf-01 > leaf-01-config.yaml
```

The manifests go to standard output and everything else to standard error. The
command changes nothing on the switch and creates no object. Like every command,
it writes its request into the `SwitchCommand`, so it needs the same rights, and
it needs the right to list every kind below, because it has to know what exists.
Those kinds are cluster-scoped, so that right takes a ClusterRoleBinding; see
[Access for imports](#access-for-imports).

**What is printed.** Every object has `managementPolicy: Observe`. The switch
checks each one before it reports it, with the code that applies it: set to
`Manage`, the object writes nothing to CONFIG_DB. Outside CONFIG_DB, a managed
`SwitchSystem` can rewrite the files of the daemons, such as
`/etc/sonic/snmp.yml` for SNMP and the chrony or NTPsec configuration for NTP, and
restart them. Kinds: `SwitchSystem`, `SwitchManagement`,
`SwitchInterface`, `SwitchPortChannel`, `SwitchVLAN`, `SwitchVRF`,
`SwitchL3Interface`, `SwitchStaticRoute`, `SwitchBGP`, `SwitchBGPPeer`,
`SwitchVXLANTunnel`, `SwitchVLANVNI`, `SwitchEVPN`, `SwitchEVPNPeer`,
`SwitchDHCPRelay`, `SwitchMLAG`, `SwitchACLPolicy`, `SwitchACLBinding`,
`SwitchQoSMap`, `SwitchScheduler`, `SwitchQoSBinding`, `SwitchBufferPool`,
`SwitchBufferProfile`, `SwitchBufferPG` and `SwitchBufferQueue`. A `SwitchVLAN`
is `Additive` with `deletionPolicy: Orphan`. For the operator to remove an imported
VLAN or its members later, [claim it](#claiming-adopted-vlans) once it is managed.

**What is listed on standard error.** Configuration that is in no manifest, by
table, key and field, with the reason and without values. The operator leaves it
as it is. Common reasons:

| Listed | Why |
| --- | --- |
| `PORT` rows: `admin_status` | A `SwitchInterface` sets the admin state only with `managementPolicy: Manage` and the annotation `sonic.k8c.io/manage-admin-state: "true"`. See [Port admin state](/usage/network-resources#port-admin-state). |
| BGP and its peers | The operator writes its own prefix lists (`SONIC_OPERATOR_*`) with every BGP instance and peer. BGP that was configured by hand does not have them, so adopting it would change it. The same is true of EVPN peers and their route maps, and of every BGP setting outside the unified FRR mode. |
| A port channel | It has no `min_links` or `fast_rate`; the operator would add them. |
| A static route | Its key has no VRF, or its `distance` is `0`, as `config route add` stores it. |
| `SNMP`, `SNMP_USER` | The switch has SNMPv3 users. Their names and passwords are not reported, so write `spec.snmp` yourself. |
| `NTP`, `SNMP` or `MGMT_INTERFACE` | The switch would refuse the settings: it has no [host profile](/usage/host-resources), or one that does not cover them. One refused object rolls back the whole generation, so install the profile and import again. |
| `SYSLOG_SERVER` | A server has a source address, a VRF or a filter, or is a name; a `SwitchSystem` cannot declare that. |
| `DEVICE_METADATA`: `timezone` | It is `UTC`, which every image sets. Set `spec.timeZone` yourself if the operator should manage it. |
| `MCLAG_DOMAIN` | A `SwitchMLAG` names the other node: use `--mlag-peer SWITCH`. |
| A table with a number of rows, `keys withheld` | The table holds credentials, or it is neither the operator's nor one of SONiC's that the switchlet knows. On the switch, `sudo sonic-db-cli CONFIG_DB KEYS 'TABLE\|*'` lists its rows. |

**Secrets.** SNMP communities and users, passwords and keys do not leave the
switch. If it has an SNMP community, the `SwitchSystem` refers to the Secret
`<switch>-snmp`, key `community`, in the namespace `--secret-namespace` (default
`sonic-operator-system`), and the command says how to create it. For what is in no
manifest, no value is shown, and a reason that would name one is withheld. The keys
and field names are shown for the operator's and SONiC's tables; in any other table,
and in tables for credentials, the rows are only counted. The names of tables are
always shown. What somebody wrote into a free text of a manifest, such as the SNMP
location, is in the manifest.

**Objects that exist.** Configuration that an object of the switch is about
already, with any `managementPolicy`, is not printed again. Standard error names the
object and the fields in which it differs from the switch, without values: another
value on the switch, only on the switch, or only in the object. A community, the `mac` of a `SwitchManagement`, and the
mappings that a `mappingSelector` selects are listed as `not compared`: that is not a
difference. To import the
configuration anew, delete the object first.
The exception is a `SwitchInterface` as the manager created it: observing, without
the annotation, and without speed, MTU or FEC. It is printed under its name, and
applying it adds those fields.

**Before you set a `SwitchSystem` or `SwitchManagement` to `Manage`,** import again
and compare: they hold whole sets, and the switch [refuses them with
`ForeignConflict`](/installation/existing-switch#ntp-snmp-and-the-management-interface),
or replaces its settings if it [still holds the claim of such an
object](/usage/host-resources#deleting-an-object-and-creating-it-again), when it has
something that they do not.

The names are `<switch>-<kind>-<what it is about>`, such as `leaf-01-vlan-10`, and
the same in every run. Applying the output changes no setting of the switch, but it
makes a new `SwitchConfig` generation, and the switchlet saves the whole running
configuration with it, unsaved changes by hand included. kube-apiserver checks every object in a dry run; whoever may
not create the objects gets the output with a note that it was not checked.

The switchlet must report the capability `config-import`
(`SwitchConfig.status.driver.capabilities`), which it does with
`--switchlet-commands`. A report that does not fit
`--switchlet-command-output-bytes`, even compressed, is refused and never cut.

### Releasing kept configuration

When a generation drops an object, the switch may keep its configuration: it
never deletes some kinds (BGP, DHCP relay, buffers, MLAG, EVPN), and it blocks
a delete that is not safe (see
[Ownership and deletes](switchlet-reference.md#ownership-and-deletes)). The `SwitchConfig`
then reports `Configured=False`, reason `DeleteBlocked`, and names the claims
(`<kind>/<owner>`) and the CONFIG_DB keys they cover. `kubectl sonic diff`
lists all of them as `Extra`.

`ReleaseClaims` ends the ownership:

```sh
kubectl sonic release leaf1 BGP/switchlet-4f1c... --yes
```

- **It deletes nothing.** The switch drops its ownership records of the
  claims and never touches CONFIG_DB or the saved configuration. The
  configuration stays as it is and is foreign from then on: the operator
  neither changes nor deletes it. If you do not want it, remove it by hand,
  before or after the release.
- An object created again later is treated like any other object on a switch
  with foreign configuration: equal values are adopted, and different ones
  are refused as `ForeignConflict`.
- Every claim is named exactly; there is no wildcard. All claims of a
  request are released, or none.
- The switch refuses the release (`Refused`), and changes nothing:
  - `NotReleasable`: the current generation of the `SwitchConfig` is not the
    one the switch applied last; that generation still wants a claim; the
    switch does not hold a claim, because it is released already or was never
    held (the message names all such claims; issue the release for the others
    alone); the switch lost its ownership record
    (`OwnershipUnknown`: confirm the claims first); the switchlet runs without
    `--switchconfig-ownership-file`; another operation on the switch is
    unfinished; or a record that stays needs the claim's (an ACL binding its
    policy, an EVPN peer its BGP peer and the global EVPN object, the global
    EVPN object its L2VNI mappings: name both claims);
  - `TransactionInFlight`: a generation is being applied or waits for its
    confirmation;
  - `OutsideWriteCeiling`: the write ceiling does not include the kind;
  - `SwitchPaused` or `PauseUnknown`: see [Commands](#commands).
- If a generation cannot be applied because of kept configuration, go back to
  a generation that applies, release the claims, and then make the change.
- Like a `Reboot`, it needs `issuedAt` and `notAfter`. It is not in the record
  of executed Reboots: a repeated release finds nothing to release. A release
  that was cut off (`Interrupted`) can be issued again.
- `Failed` does not always mean that nothing was released. The message says which
  it is, also when the release took longer than its timeout:

  | The message says | State | What to do |
  | --- | --- | --- |
  | `this command released nothing` or `nothing was released` | The command changed nothing | Fix the cause it names and issue the release again |
  | `the claims are released`, but a file `could not be synced to disk` | The release took effect. A power loss may undo it: the switch then holds the claims again | Check the switch's storage and issue the release again |
  | `the claims are released`, but the ownership record `still lists them` or `cannot be read back` | The release took effect. The `SwitchConfig` may go on naming the claims, or the switch reports `OwnershipUnknown` | Check the switch's storage and issue the release again; for `OwnershipUnknown`, confirm the claims first |
  | `the claims may be released already` | Unknown: the switch cannot read its record back | Check the switch's storage and issue the release again |

  Repeating the release is safe in every case: it never touches CONFIG_DB, and the
  switch syncs its records to disk before it answers. If the answer is
  `NotReleasable` because the switch does not hold a claim that you released
  before, that claim is released.
- A claim listed with empty `keys` in the result had no records left, usually
  because an earlier release dropped them.
- The API audit log records who issued it, with the claims, and the switchlet logs
  the request id and the claims. `status.output` lists the released claims
  and their CONFIG_DB keys.

### Claiming adopted VLANs

The operator does not remove a VLAN or a member that was on the switch before
its `SwitchVLAN`. `ClaimVLANs` ends that for the named VLANs: the switch records
them and their members as the operator's, so that `reconcilePolicy: Owned` and
`deletionPolicy: Delete` apply to them (see
[Claiming an adopted VLAN](vlans.md#claiming-an-adopted-vlan)).

```sh
kubectl sonic claim leaf1 100 200 --yes
```

`kubectl sonic` reads the `SwitchVLAN`s, and names each one's UID and members in
the request:

```yaml
spec:
  request:
    command: ClaimVLANs
    vlans:
    - vlanID: 100
      switchVLANUID: 8f5c1d1e-7a40-4c0e-9d53-1f0f3f1a2b3c
      members:
      - interfaceName: Ethernet0
        taggingMode: untagged
```

- **It changes no configuration**, only the switch's ownership records.
- All VLANs of a request are claimed, or none.
- The switch refuses the claim (`Refused`), and changes nothing:
  - `NotClaimable`: the current generation of the `SwitchConfig` is not the one
    the switch applied last, does not manage the VLAN, or has it for another
    `SwitchVLAN` than the one named; the members in the
    request, in that generation, in the switch's record and in CONFIG_DB are not
    the same; a row of the VLAN has a field that is not the operator's; the
    switch lost its ownership record (`OwnershipUnknown`); CONFIG_DB is being
    loaded; or another operation on the switch is unfinished. The message
    names the rows;
  - `NotSupported`: the switchlet runs without `--switchconfig-ownership-file`;
  - `TransactionInFlight`, `OutsideWriteCeiling`, `SwitchPaused` and
    `PauseUnknown`: see [Commands](#commands).
- A switchlet that predates claims refuses the command as `InvalidRequest`.
  `kubectl sonic claim` does not issue it for one: it needs the capability
  `vlan-claim` in `SwitchConfig.status.driver.capabilities`.
- It needs `issuedAt` and `notAfter`. A claim that was cut off (`Interrupted`) is
  recorded completely or not at all; issue it again.
- `Failed`, reason `CommandFailed`, does not always mean that nothing was claimed.
  If the switch wrote its record but could not sync it to disk, or cannot read it
  back, the message says that the VLANs are, or may be, the operator's. Check the
  switch's storage and issue the claim again; repeating it is safe.
  After any other failure, a `Timeout` included, the message says
  `this command recorded nothing` or `nothing was recorded`. That is about this
  command only: an earlier claim may still have taken effect.
- The API audit log records who issued it, with the VLANs and members.
  `status.output` lists the CONFIG_DB keys of each VLAN, and under `added` those
  that the operator did not own before.

## Who may run commands

Writing a switch's `SwitchCommand` is running a command on it. Grant it only
to operators who may do that:

- `config/rbac/switchcommand_editor_role.yaml` (`sonic-operator-switchcommand-editor-role`):
  create, update, patch and delete on `switchcommands`, and read access to
  `Switch`, `SwitchConfig`, `SwitchVLAN` and `SwitchCommand`.
- `config/rbac/switchcommand_viewer_role.yaml` (`sonic-operator-switchcommand-viewer-role`):
  read access to `Switch`, `SwitchConfig` and `SwitchCommand`, for
  `kubectl sonic status` and `result`; no commands.

Three more roles only read, and complete these two:

- `config/rbac/kubectl_sonic_read_role.yaml` (`sonic-operator-kubectl-sonic-read-role`):
  `get` and `list` on `switches`, for every command.
- `config/rbac/kubectl_sonic_claim_read_role.yaml`
  (`sonic-operator-kubectl-sonic-claim-read-role`): `list` on `switchvlans`, for `claim`.
- `config/rbac/kubectl_sonic_import_read_role.yaml`
  (`sonic-operator-kubectl-sonic-import-read-role`): `list` on every kind that `import`
  prints.

`sonic-operator-kubectl-sonic-read-role` is not a smaller viewer role: it reads the
`Switch` objects, and no `SwitchCommand` or `SwitchConfig`. A user who may only use
`status` and `result` needs both.

The installation binds none of these roles: they give nobody a right until you bind
them.

The names here are those of the documented installation: `config/default`, and the
install profile that includes it, put the `namePrefix` `sonic-operator-` before the names in
`config/rbac`. If your kustomization has another prefix, use that one. Check with
`kubectl get clusterroles | grep -E 'switchcommand|kubectl-sonic'`: kube-apiserver also
accepts a binding to a role that does not exist, and it grants nothing.

Bind the editor or the viewer role with a RoleBinding in `sonic-switches`. That is not
enough on its own: `Switch` is cluster-scoped, and every command except `preflight`
reads it. Bind the other three with a ClusterRoleBinding. See the next section.

### Access for each command

A RoleBinding does not grant reading cluster-scoped objects such as `Switch` and
`SwitchVLAN`, also when the role lists them. `kubectl sonic` then ends with
`forbidden`. These are the rights that each command uses:

<!-- command-rights -->
| Command | In `sonic-switches` | In the whole cluster |
| --- | --- | --- |
| `status` | `list` on `switchconfigs`; `list` on `switchcommands` | `list` on `switches` |
| `status SWITCH` | `get` on `switchconfigs`; `get` on `switchcommands` | `get` on `switches` |
| `result` | `get` on `switchcommands` | `get` on `switches` |
| `show`, `run`, `diff`, `release`, `reboot` | `get`, `create`, `update` on `switchcommands` | `get` on `switches` |
| `cancel` | `get`, `update` on `switchcommands` | `get` on `switches` |
| `claim` | `get`, `create`, `update` on `switchcommands`; `get` on `switchconfigs` | `get` on `switches`; `list` on `switchvlans` |
| `import` | `get`, `create`, `update` on `switchcommands`; `get` on `switchconfigs` | `get` on `switches`; `list` on every kind it prints |

- `status` also works without the rights on `switchcommands`, and then shows no
  commands.
- `create` on `switchcommands` is needed only for the first command of a switch,
  which creates its `SwitchCommand`.
- `import` also asks kube-apiserver in a dry run whether it accepts the objects.
  That takes `create` on their kinds, and `patch` on `switchinterfaces`: the rights to
  configure switches. Without them it prints the same objects, with a note that they
  were not checked.
- `cancel --abandon` also reads `/version` of kube-apiserver, which Kubernetes lets
  everyone read by default.
- With the [admission policies](#separate-reboots-releases-and-claims), `reboot`,
  `release` and `claim` each need one more role.
- `preflight` reads other objects of the cluster; see
  [Cluster requirements](provisioning.md#cluster-requirements).

Every user needs this ClusterRoleBinding, also one who may only use `status` and
`result`. It lets nobody run a command:

<!-- read-access -->
```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: alice-sonic-read
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: alice
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: sonic-operator-kubectl-sonic-read-role
```

> **Warning:** The next YAML names the editor role, which lets the user run commands,
> `Reboot` included (see
> [Separate reboots, releases and claims](#separate-reboots-releases-and-claims)). For
> a user who may only use `status` and `result`, write `viewer` instead of `editor` in
> both names.

Together with the ClusterRoleBinding, this RoleBinding gives `alice` every command
except `claim` and `import`:

<!-- command-access -->
```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: alice-switchcommand-editor
  namespace: sonic-switches
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: alice
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: sonic-operator-switchcommand-editor-role
```

Do not bind `sonic-operator-switchcommand-editor-role` itself with a ClusterRoleBinding only to
grant the reads: that grants commands in every namespace.

### Access for claims

`claim` also lists the `SwitchVLAN`s. Apply this in addition to the YAML in
[Access for each command](#access-for-each-command):

<!-- claim-access -->
```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: alice-sonic-claim-read
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: alice
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: sonic-operator-kubectl-sonic-claim-read-role
```

If the policy `config/switchcommand-claim` is installed, the user also needs
`sonic-operator-switchcommand-claim-role`, bound with a RoleBinding in
`sonic-switches`; see
[Separate reboots, releases and claims](#separate-reboots-releases-and-claims).

### Access for imports

> **Note:** This role shows most of the network's configuration, for every switch:
> management addresses, SNMP user names, the names of Secrets, ACLs, BGP peers and more.
> It shows no secret values: those are only in the Secrets, which it cannot read.

`import` also lists every kind it prints, to know which objects exist. Apply this
in addition to the YAML in [Access for each command](#access-for-each-command):

<!-- import-access -->
```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: alice-sonic-import-read
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: alice
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: sonic-operator-kubectl-sonic-import-read-role
```

### Separate reboots, releases and claims

> **Warning:** RBAC cannot see a `SwitchCommand`'s spec. On its own,
> `sonic-operator-switchcommand-editor-role` grants **every** command, `Reboot` included,
> on every switch whose write ceiling includes the group `reboot`. The
> plugin's refusal of `kubectl sonic run SWITCH Reboot` is client-side only.

To separate reboots from the other commands on the server, apply the
optional admission policy (Kubernetes 1.30 or later, ValidatingAdmissionPolicy
v1):

```sh
kubectl apply -k config/switchcommand-reboot
```

It admits a `SwitchCommand` with a new `Reboot` request only from a user who
may `create` the virtual subresource `switchcommands/reboot` of that
`SwitchCommand`, checked with kube-apiserver's authorizer. Only
`config/rbac/switchcommand_reboot_role.yaml` (`sonic-operator-switchcommand-reboot-role`)
grants that; bind it next to the editor role to the operators who may
reboot. Reads, `Diff` and `kubectl sonic cancel` are not affected, and the
switch's write ceiling still applies on top. The policy and the role are
tested against kube-apiserver: the editor role alone is refused a reboot and
still runs reads; editor plus reboot role is admitted.

`config/switchcommand-release` and `config/rbac/switchcommand_release_role.yaml`
(`sonic-operator-switchcommand-release-role`, virtual subresource `switchcommands/release`)
separate `ReleaseClaims` from the other commands in the same way.
`config/switchcommand-claim` and `config/rbac/switchcommand_claim_role.yaml`
(`sonic-operator-switchcommand-claim-role`, virtual subresource `switchcommands/claim`) do so for
`ClaimVLANs`. The three policies are independent; without them,
`sonic-operator-switchcommand-editor-role` alone may release claims and claim VLANs. Bind each of
the three roles with a RoleBinding in `sonic-switches`, in addition to the
[access for the command](#access-for-each-command).

The switch itself holds `get`, `list` and `watch` on its own
`SwitchCommand` and `get`, `update` and `patch` on its status, restricted by
name (the per-switch Role, see [The switchlet](switchlet.md)). It cannot
issue a request, create a `SwitchCommand` or touch another switch's.

## Upgrading

- **The roles for reading come with the installation.** The docs of `v0.2.0-beta.3`
  had you create the ClusterRole `kubectl-sonic-claim-read`, and later docs also
  `kubectl-sonic-read` and `kubectl-sonic-import-read`. They keep working, but nothing
  updates them. kube-apiserver does not let you change the role of a binding, so the
  new bindings have other names and take effect next to the old ones. In this order
  nobody loses access in between; do steps 2 to 5 for each user, here `alice`:
  1. Upgrade the installation, and check that the three roles exist. A binding to a role
     that does not exist grants nothing:

     ```sh
     kubectl get clusterroles | grep 'kubectl-sonic-.*read-role'
     ```

  2. Look at the RoleBindings of the user. For a user who gets access through a group,
     look for the group here and in step 4:

     ```sh
     kubectl -n sonic-switches get rolebindings -o wide | grep -w alice
     ```

     This step and the next are only about a RoleBinding to the editor or viewer role. For
     the reboot, release and claim roles, see the next entry of this list. Leave a
     RoleBinding to the editor or viewer role if that role exists, whatever the name of the
     binding. Only if it names a ClusterRole that `kubectl get clusterroles` does not show,
     `switchcommand-editor-role` or `switchcommand-viewer-role` from the docs of
     `v0.2.0-beta.3`, delete that RoleBinding by its name. It granted nothing:

     ```sh
     kubectl -n sonic-switches delete rolebinding alice-switchcommand-editor
     ```

  3. Apply the new bindings. As printed they are for the prefix `sonic-operator-`; for
     another one, see the note on the name prefix under
     [Who may run commands](#who-may-run-commands).
     - For every user, only the **ClusterRoleBinding** of
       [Access for each command](#access-for-each-command). If the user claims VLANs or
       imports, also the one of [Access for claims](#access-for-claims) or of
       [Access for imports](#access-for-imports).
     - **Do not apply the RoleBinding if you left a RoleBinding to the editor or viewer
       role in step 2.** As printed it lets the user run commands, `Reboot` included, next
       to a RoleBinding that only allows viewing. Only if you deleted a RoleBinding to the
       editor or viewer role in step 2, create it again with the same one of the two roles:
       the viewer role for a user who had `switchcommand-viewer-role`.
  4. Check that the ClusterRoleBindings name the roles of step 1, and that the
     RoleBindings give the user the editor or the viewer role as intended:

     ```sh
     kubectl -n sonic-switches get rolebindings -o wide | grep -w alice
     kubectl get clusterrolebindings -o wide | grep -w alice
     ```

  5. Only then delete the old bindings:

     ```sh
     kubectl delete clusterrolebinding --ignore-not-found alice-kubectl-sonic-read alice-kubectl-sonic-claim-read alice-kubectl-sonic-import-read
     ```

  6. The old roles are `kubectl-sonic-read`, `kubectl-sonic-claim-read` and
     `kubectl-sonic-import-read`; the names of the shipped ones end in `-role`. When this
     shows no binding of any user any more:

     ```sh
     kubectl get rolebindings,clusterrolebindings -A -o wide | grep -E 'ClusterRole/kubectl-sonic-(claim-|import-)?read( |$)'
     ```

     delete the old roles:

     ```sh
     kubectl delete clusterrole --ignore-not-found kubectl-sonic-read kubectl-sonic-claim-read kubectl-sonic-import-read
     ```
- **Bindings to roles without the name prefix grant nothing.** The docs of
  `v0.2.0-beta.3` also named the viewer, reboot, release and claim roles without the
  prefix, such as `switchcommand-reboot-role`. List the bindings and the roles:

  ```sh
  kubectl get rolebindings,clusterrolebindings -A -o wide | grep switchcommand-
  kubectl get clusterroles | grep switchcommand-
  ```

  Every binding to a `switchcommand-*-role` that the second command does not show
  grants nothing. Delete it and create it again with the name that the command shows.
- **Commands include claims.** Whoever holds `sonic-operator-switchcommand-editor-role` can
  also claim VLANs on a switch once its switchlet reports `vlan-claim`. To limit
  that, apply `config/switchcommand-claim` before the upgrade and bind
  `sonic-operator-switchcommand-claim-role` to those who may.
- **Kept configuration is reported.** A switchlet of an earlier release said
  nothing about configuration of dropped objects that the switch kept. After
  the upgrade, such a switch reports `Configured=False`, reason
  `DeleteBlocked`, and a staged rollout counts it as unhealthy until the
  claims are released.
- **The record of executed Reboots moved.** Earlier releases kept it in
  `/var/lib/sonic-operator/switchlet-commands`; the default of
  `--switchlet-command-record-dir` is now
  `/host/sonic-operator-switchlet-commands`, and nothing is migrated. A
  switch whose switchlet is upgraded across this change starts with a new,
  empty record, and a new record refuses every `Reboot` issued before it
  was created plus 1h2m (see
  [The switch's record of executed Reboots](#the-switchs-record-of-executed-reboots)):
  for about an hour after the upgrade every `Reboot` of that switch is
  refused with reason `RecordUnavailable` ("it is trusted from ..."), and
  the switchlet logs a warning that the old directory holds a record. Other
  commands are not affected. Either plan for that hour (issue the `Reboot`
  again afterwards; `kubectl sonic` gives it a new id), or keep the old
  location for now with `--switchlet-command-record-dir=/var/lib/sonic-operator/switchlet-commands`
  and move to `/host` at a time when no `Reboot` is needed for an hour.
  The old location is in the overlay of one SONiC image, so it does not
  survive a change of the image; the new one does.

## Audit

kube-apiserver records every write of a `SwitchCommand` with the user who
made it, if its audit policy says so. `config/audit/switchcommand-policy.yaml`
holds the rules: the request body of every create, update, patch and delete
of `switchcommands` (level `Request`), and metadata of the status writes.
Merge them into the cluster's `--audit-policy-file`. The rules are tested
against kube-apiserver: each command shows up with the issuing user, and a
refused attempt by a user without write access shows up with code 403.

## kubectl sonic

Build it and put it on `PATH`:

```sh
make kubectl-sonic
cp bin/kubectl-sonic /usr/local/bin/
```

| Command | What it does |
| --- | --- |
| `kubectl sonic status` | One line per switch: state, `SwitchletConnected`, SwitchConfig generation, applied and failed generation, `Configured`, last command. |
| `kubectl sonic status SWITCH` | The same for one switch, with the conditions of `Switch` and `SwitchConfig`. |
| `kubectl sonic diff SWITCH` | Runs `Diff` and prints each entry that is `Drifted`, `Missing` or `Error`, the differing values (`-` running, `+` desired), configuration the switch owns that the generation does not contain (`Extra`), and the count of entries in sync. A report cut at the output limit is shown as a partial diff. Exits with 1 when anything differs or the report is partial, and with 2 when an entry is `Error` or the switch cannot translate the SwitchConfig (and on any other error). `--raw` prints the switch's report as indented JSON, with the same exit codes. |
| `kubectl sonic show SWITCH version\|interfaces\|interface NAME\|ports\|bgp-summary\|ip-route [--vrf VRF]` | Runs a show command and prints its output. |
| `kubectl sonic run SWITCH COMMAND [--interface] [--vrf]` | Runs any read command of the allowlist by its name. |
| `kubectl sonic reboot SWITCH --yes` | Cold-reboots the switch (see the warning under [Who may run commands](#who-may-run-commands)). |
| `kubectl sonic release SWITCH CLAIM... --yes` | Ends the ownership of dropped configuration that the switch kept; the configuration stays (see [Releasing kept configuration](#releasing-kept-configuration)). |
| `kubectl sonic claim SWITCH VLAN... --yes` | Takes full ownership of adopted VLANs and their members, so that Kubernetes can remove them; the configuration does not change. Without `--yes` it prints what would be claimed (see [Claiming adopted VLANs](#claiming-adopted-vlans)). |
| `kubectl sonic import SWITCH [--mlag-peer SWITCH] [--secret-namespace NAMESPACE]` | Prints manifests for the running configuration, all with `managementPolicy: Observe`, and lists on standard error what they do not cover (see [Importing the running configuration](#importing-the-running-configuration)). It always waits for the result. |
| `kubectl sonic result SWITCH` | Prints the last result again. |
| `kubectl sonic cancel SWITCH` | Removes the pending request if the switch has not reported starting it (the switch does not start it after that), or if the switch finished it, and says which. A request the switch is running cannot be cancelled: `cancel` leaves it in place and exits with 2. |
| `kubectl sonic cancel SWITCH --abandon` | Also removes a started request that the switch has not reported by its timeout plus 15 minutes after kube-apiserver recorded its start, without stopping it, and records that in an annotation (see [A request that is never reported](#a-request-that-is-never-reported)). |
| `kubectl sonic preflight` | Checks the cluster requirements before the first switch enrolls. Exits with 1 when a required one is not met, and with 2 when one was not checked. See [Cluster requirements](provisioning.md#cluster-requirements). |

Common flags: `--kubeconfig`, `--context`, `-n` (default `sonic-switches`),
`--raw-output`, `--timeout` (run time on the switch), `--wait` (how long to
wait for the result), `--valid-for` (see [Validity](#validity)) and
`--no-wait`.

Everything the plugin reads from the cluster (names, labels, spec and
status of `Switch`, `SwitchConfig` and `SwitchCommand`, and errors that
embed them) passes one escaping step before it reaches standard output or
standard error, in every subcommand: control characters (C0 and C1
controls, Unicode bidi controls, the line and paragraph separators) and
characters that print as nothing or as a plain space (format characters,
Unicode category Cf, such as zero-width space and joiner, word joiner,
byte order mark and soft hyphen; the other default-ignorable characters,
such as Hangul fillers, the combining grapheme joiner and variation
selectors; spaces other than the space itself, such as no-break, thin and
ideographic spaces; the braille pattern blank) are printed as `\x1b`,
`\u200b` or `\U000e0100`, and bytes that are not UTF-8 as `\xNN`, so that
what a switch reports cannot drive the terminal or make two values print
alike. Every value printed on one line (names, phases, reasons,
`status.message`, hints, annotations, the tables of `kubectl sonic status`,
the lines of `kubectl sonic diff`, and every error) has its tabs, newlines
and backslashes escaped as `\t`, `\n` and `\\` too, so that it cannot add a
column, or a line that looks like the plugin's own, and the text `\x1b`
does not print like an escaped ESC; a message cut to fit a table is cut
between characters and escapes. Every value is escaped exactly once, also
in an error that wraps another. The values `kubectl sonic diff` lists
under an entry are JSON literals (`"100G"`, `100`), escaped the JSON way
only: JSON's own escapes (`\"`, `\\`, `\n`), and `\uXXXX` for every other
character above. In a command's output a backslash is kept
as it is, so that the output stays readable: there the text `\x1b` prints
like an escaped ESC. Only a command's output (`status.output`) prints
newlines as they are. The one exception to escaping is a command's output (`status.output`) with
`--raw-output` to a file or another program, which is passed on as the
switch reported it; without `--raw-output`, and on a terminal always, it is
escaped too. Whoever uses `--raw-output` takes the risk that the raw output
reaches a terminal later, through `less -R`, `tee`, `cat` of the file and
the like: escape sequences in it then drive that terminal. `diff --raw` is
valid JSON in which the encoder escapes every control character in strings
as `\uXXXX`, C1 and bidi controls included.

The plugin reads `Switch`, `SwitchConfig`, `SwitchVLAN` and `SwitchCommand` objects and
writes only `SwitchCommand`, with two exceptions: `import` lists the objects of
every kind that configures a switch and sends the new ones to kube-apiserver as a
dry run, which stores nothing, and `preflight` reads other objects
of the cluster and, with `--sign-test-certificate`, creates, approves and
deletes one CertificateSigningRequest. The plugin never connects to a switch.
`diff`, `show`, `run`, `release`, `claim`, `import` and `reboot` need a switchlet with `--switchlet-commands`,
which the ZTP installation sets only when the manager runs with
`--switchlet-commands`. For one switch only, see
[Turn on operator commands on one switch](#turn-on-operator-commands-on-one-switch).
