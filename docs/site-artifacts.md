# Switchlet releases

A `SwitchArtifact` declares which version of the switchlet a switch runs. A
`SwitchArtifactRollout` declares it for many switches, in batches.

It can also declare the version of the [rollback watchdog](#watchdog-upgrade).
Nothing else on a switch is replaced this way. The artifact supervisor is
upgraded [with ZTP](usage/provisioning.md#installing-the-switchlet). Other files of a site,
such as platform packages, are part of the SONiC image or of the installation:
they change when the switch is installed again.

A switch that v0.2.0-beta.1 or earlier installed cannot be upgraded with a
`SwitchArtifact`. Migrate or reinstall it, see [Upgrading a
switch with the old agent](usage/provisioning.md#upgrading-a-switch-with-the-old-agent).

## Switchlet upgrade

A `SwitchArtifact` can replace the switchlet of a switch. The switch goes back
to the previous version by itself when the new one does not work. The manager
never connects to the switch: the running switchlet reads its own
`SwitchArtifact`, downloads the declared file, checks its digest, and asks the
artifact supervisor on the switch to install it.

### Turning it on

It is off by default and needs both sides:

1. The switch has the supervisor and its policy: start the manager with
   `--supervisor-artifact-url` and `--supervisor-artifact-digest` and [run
   ZTP](usage/provisioning.md#installing-the-artifact-supervisor). The switch
   then lists `switchlet-upgrade` in `status.driver.capabilities` of its
   `SwitchConfig`.
2. The manager runs with `--allow-switchlet-upgrades` and
   `--observe-only=false`.

Also apply `config/switch-access` of the same release: its admission policies
and the CSR approver's permissions must match the approver's image.

### Who may declare a release

**Whoever may create or change a `SwitchArtifact` in `sonic-switches`, or a
`SwitchArtifactRollout` there, decides which program runs as root on the
switches.** Only the SHA-256 digest is checked, and it comes from the same
object. Bind the ClusterRole `sonic-operator-switchartifact-editor-role`
(`config/rbac/switchartifact_editor_role.yaml`; `sonic-operator-` is the
`namePrefix` of `config/default`) with a RoleBinding in `sonic-switches`, and only to
those who release software for the fleet.

- A switch can only read the `SwitchArtifact` of its own name and report in
  `status.switchlet` and `status.watchdog`. It can neither declare nor change a release
  (`config/switch-access/switch_policy.yaml`).
- The manager's ServiceAccount can write `SwitchArtifact` objects too, because
  a rollout does.
- Signatures are not checked: the enrollment bootstrap can carry a public key,
  but nothing delivers a signature to the switch.

### Declaring a release

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchArtifact
metadata:
  name: leaf-01             # the name of the Switch
  namespace: sonic-switches
spec:
  switchName: leaf-01
  managementPolicy: Manage
  switchlet:
    url: https://files.example/v0.3.0/host-artifact-switchlet-linux-amd64
    sha256: <64 hex digits, without sha256:>
```

The switch must reach the URL (`http` or `https`, no user name). Who
may read the object sees the whole URL, so do not put a lasting credential in
it. Messages from the switch name only its host.

For many switches use a [`SwitchArtifactRollout`](#fleet-rollout) in
`sonic-switches` with `template.switchlet`. It names each `SwitchArtifact` after
its switch and works through the batches.

The manager releases a generation (`status.releasedGeneration`) when the switch
is connected, has the capability, and is not paused, and when no other spine or
MLAG member of its group is changing. Until then `Ready` is False and names the
reason. Each generation is carried out at most once.

`status.switchlet` is what the switch reports:

| Phase | Reason | Meaning and what to do |
| --- | --- | --- |
| `Preparing` | none | The switch downloads the release |
| `Preparing` | `DownloadFailed` | Tried again. Check that the switch reaches the URL |
| `Preparing` | `DigestMismatch` | The file is not the declared one. It was deleted, not run. Correct `sha256` or the file; it is tried again |
| `Preparing` | `Refused` | The supervisor refused; the message says why. Tried again |
| `Preparing` | `WaitingForPreviousRelease` | A release of an earlier `SwitchArtifact` still ends on the switch |
| `Preparing` | `WaitingForWatchdog` | The [rollback watchdog](#watchdog-upgrade) of the same generation goes first; see `status.watchdog` |
| `Staged` to `AwaitingConfirmation` | | The supervisor works; see below |
| `Confirmed` | none or `AlreadyRunning` | The switch runs the release |
| `RolledBack` | `HealthUnverified`, `SwitchletUnproven` | The previous version was restored; see below |
| `RolledBack` | `WatchdogFailed` | The declared rollback watchdog was not installed, so the switchlet was not replaced either; see `status.watchdog` |
| `Conflict` | | The installed files changed after the release was staged. Nothing was installed. Find out what changed them, then declare a new generation |
| `Withdrawn` | | The release was changed, set to `Observe` or deleted before the switchlet was installed. The message says whether its rollback watchdog was |

`final: true` means that the switch does not try this generation again.
`runningSHA256` is the switchlet that runs now. When it differs from a
confirmed release, for example after a reinstallation, `Ready` is False with
reason `NotRunning`: set `managementPolicy` to `Observe` and back to `Manage`
to declare the release again.

**Deleting the `SwitchArtifact`** withdraws a release that the switch has not
handed to the supervisor. After that the update runs to its end, and the
finalizer `sonic.k8c.io/switchlet-upgrade` keeps the object, and with it the
spine and MLAG gate, until the switch reports the end. The finalizer also goes
when the `Switch` is deleted, or 30 minutes after the deletion if the switch
is no longer connected. Deleting never changes the installed version.

### What the supervisor does

**Only the binary changes.** The unit keeps its options and flags; the
credentials of the enrollment, the watchdog and every journal stay as they
are. The watchdog changes only if the release [declares
one](#watchdog-upgrade), and the supervisor only [with
ZTP](usage/provisioning.md#installing-the-switchlet).

**The new version proves itself.** After the restart the new switchlet asks
the supervisor over its root-only socket whether a proof is wanted. It then
reads its `SwitchConfig` and the transaction journal, renews its Lease over a
new connection to kube-apiserver, and reports that. The supervisor accepts the
report only from the main process of `sonic-operator-switchlet.service` (the
kernel names the caller), only if that process was started after the
installation, and only if it runs the installed binary with the command line
of the installed unit. So neither the replaced version nor a manager can
confirm the upgrade.

**No proof within five minutes** of the installation restores the previous
binary and unit and restarts the switchlet. What follows depends on why:

| Journal reason | Meaning | Installed again? |
| --- | --- | --- |
| `HealthUnverified` | The new version was not running at the deadline | No. Declare a new generation |
| `SwitchletUnproven` | It ran but did not reach kube-apiserver, or the supervisor or the switch went down first | When the restored version has reached kube-apiserver, at most three installations in all |

An outage of kube-apiserver therefore costs one attempt, however long it
lasts. A restored version that is older than this mechanism does not report;
the candidate then needs a new generation. The restored switchlet logs the
phase and the reason (`switchlet upgrade: the last new version was not kept`).
A version that was confirmed and fails later is not rolled back.

**Transactions.** An upgrade waits while a SwitchConfig transaction is in
flight, and no transaction starts from the installation until the upgrade is
confirmed or rolled back. The wait does not shorten the time for the proof. A
wait of more than five minutes ends the request with nothing installed; the
same request may be made again and no attempt is counted.

**Checks before anything runs.** The digest of the binary is checked after the
download, when it is staged, and again before it is installed. The version it
replaces must be one that ZTP installed or an upgrade confirmed. Refused are a
binary that cannot give the proof or could not be upgraded again (a switchlet
older than this feature), an installed unit that the supervisor did not
generate, and a request from any process but the running switchlet.

**After a reboot** the supervisor restores the version confirmed last before
the switchlet starts.

## Watchdog upgrade

The rollback watchdog puts the previous configuration back when the switchlet
cannot. It is a program of its own, so a new switchlet does not change it. A
`SwitchArtifact` can declare a version of it next to the switchlet:

```yaml
spec:
  switchName: leaf-01
  managementPolicy: Manage
  switchlet:
    url: https://files.example/v0.3.0/host-artifact-switchlet-linux-amd64
    sha256: <64 hex digits>
  watchdog:
    url: https://files.example/v0.3.0/host-artifact-watchdog-linux-amd64
    sha256: <64 hex digits>
```

It has been tested in the virtual lab on SONiC 202511 and 202611, not on hardware
yet. The lab covers an upgrade that is confirmed and one that is rolled back. A power
loss, a boot into another SONiC image and a transaction in flight during the upgrade
were only simulated in tests.

**Turning it on.** Start the manager with `--allow-watchdog-upgrades` in addition
to `--allow-switchlet-upgrades`. The switch must list `watchdog-upgrade` in
`status.driver.capabilities` of its `SwitchConfig`. For that both its switchlet and
its supervisor must know this feature: upgrade the switchlet first, without
`spec.watchdog`, and run ZTP with the supervisor of a release that has it. The
rules for [who may declare a release](#who-may-declare-a-release) are the same.

`spec.switchlet` is required. To replace only the watchdog, declare the switchlet
that runs already. It is then not replaced.

**The order.** The watchdog goes first. The switchlet is replaced only after the
new watchdog is confirmed, and never at the same time. If the watchdog fails, the
generation ends there and the switchlet stays.

**What the switch does:**

1. It checks that the installed watchdog works and is one that ZTP installed or
   an upgrade confirmed. There must be something to go back to.
2. It rehearses the new version: the new watchdog has to roll back a prepared
   change in a scratch directory. It reads the journals of the switch with it, and
   writes nothing outside that directory.
3. It waits until no SwitchConfig transaction is in flight, for at most five
   minutes, and until the installed watchdog completes its passes, and installs the new version. From then on no transaction starts.
4. It keeps the new version after three good passes of the timer within three
   minutes. After the first bad pass, a reboot, or too much time it puts the
   previous version back.

At every moment, also after a power loss, a complete watchdog is installed. The
[design](design/watchdog-upgrade.md) says what happens after a crash at every
step. Only the program changes, not its systemd units or its configuration. If a
release needs other units, run ZTP; the switch refuses the upgrade when the
installed units are not the ones its supervisor knows.

`status.watchdog` is what the switch reports:

| Phase | Reason | Meaning and what to do |
| --- | --- | --- |
| `Preparing` | none, `DownloadFailed`, `DigestMismatch`, `Refused`, `WaitingForPreviousRelease` | As for the switchlet. Tried again |
| `Staged`, `Rehearsed` | | Nothing is installed; it waits for a transaction in flight |
| `Rehearsing` | | The new version rolls back the prepared change |
| `Installing`, `Proving` | | It is installed and must make three good passes |
| `Confirmed` | none or `AlreadyInstalled` | The declared version is installed |
| `RollingBack` | the reason below | The previous version is being restored |
| `RollingBack` | `PreviousDamaged` | It cannot be restored, because its saved copy is damaged. The switch applies no configuration any more. Reinstall SONiC through ONIE |
| `RolledBack` | `NotStarted` | A transaction did not end in time, the installed watchdog did not work, for example because Redis was down, or the switch rebooted, perhaps into another SONiC image, before the installation. Tried again |
| `RolledBack` | `RehearsalFailed`, `RehearsalInterrupted` | The new version was never installed |
| `RolledBack` | `ProofFailed`, `ProofTimeout`, `ProofInterrupted` | The previous version was restored |
| `RolledBack` | `RestoredUnproven` | The previous version was restored but does not work either. The switch applies no configuration until it does. See `journalctl -u sonic-operator-host-recovery.service` |
| `Conflict` | `SourceConflict` | Somebody else changed the installed file. Nothing was installed |
| `Withdrawn` | | The release was withdrawn before the watchdog was requested |
| any | `OtherImage` | The upgrade began in another SONiC image, and may have installed something there; see below |

**A failed version is not tried again.** Except for `NotStarted`, `final` is then
`true`; declare another generation. `installedSHA256` is the watchdog that is
installed now. If it differs from a confirmed release, for example after a
reinstallation, `Ready` is False with reason `WatchdogNotInstalled`: set
`managementPolicy` to `Observe` and back to `Manage`.

A version also fails if something else breaks its rehearsal or one of its three
passes, for example a restart of Redis at that moment. The switch cannot tell the
two apart safely. Look at the log, and declare another generation.

**Another SONiC image.** `/host` with the state of an upgrade is common to the SONiC
images of a switch, but the installed watchdog is not. If the switch boots another
image before an upgrade has ended, for example after a power loss, it depends on the
phase:

- Before `Installing` nothing was installed. The upgrade ends with `NotStarted`,
  and the same release is tried again in the image that runs now. The switchlet
  still waits for it.
- From `Installing` on the new version may be installed in the first image. The
  running one changes nothing and applies no configuration until the first image has
  ended the upgrade; the reason is `OtherImage`.

In the second case the message names the image to boot (`sudo sonic-installer
set-default <image>`, then `sudo reboot`). The upgrade ends there, and you can go back.
If that image is gone, reinstall SONiC through ONIE. A confirmed version is installed
in the image that confirmed it only; the other one has the watchdog of its ZTP run.

The supervisor logs every step (`journalctl -u
sonic-operator-artifact-supervisor.service`).

## Fleet rollout

A `SwitchArtifactRollout` releases one declaration to many switches in batches and pauses when a switch rolls it back. It does not talk to a switch: it writes the `SwitchArtifact` of each switch it releases, and the switchlet and the supervisor of the switch do the rest as for a single `SwitchArtifact`. An unconfirmed candidate is still rolled back by the supervisor at its deadline, whatever the rollout does.

The controller runs when the manager has `--observe-only=false` and `--allow-switchlet-upgrades`. A rollout with `template.watchdog` also needs `--allow-watchdog-upgrades`; without it the rollout is `Degraded` with reason `InvalidSpec`. A watchdog that fails counts as a rolled back switch.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchArtifactRollout
metadata:
  name: switchlets
  namespace: sonic-switches
spec:
  selector:
    matchLabels:
      role: leaf
  stages:
  - name: canary
    selector:
      matchLabels:
        rollout.example.com/canary: "true"
  spineSelector:                # required, not empty; may match no Switch
    matchLabels:
      role: spine
  batchSize: 4
  pauseOnFailure: true          # default
  progressDeadlineSeconds: 900  # default
  template:                     # a SwitchArtifact spec without switchName
    managementPolicy: Manage
    switchlet:
      url: https://files.example/v0.3.0/host-artifact-switchlet-linux-amd64
      sha256: <64 hex digits>
```

- **SwitchArtifacts.** The rollout writes one `SwitchArtifact` per switch, with the name of the switch, in its own namespace, which must be `sonic-switches`. It is labelled `sonic.k8c.io/artifact-rollout=<rollout>` and annotated with the revision (`sonic.k8c.io/artifact-rollout-revision`, a digest of the template) and with the groups of the switch at the time of the write: `sonic.k8c.io/artifact-spine: "true"` for a spine, and `sonic.k8c.io/artifact-mlag-group` with the switch and its MLAG peers, comma-separated in name order. It never deletes one, also not when the rollout is deleted or a switch leaves the selection.
- **Taking over an existing SwitchArtifact.** Label it `sonic.k8c.io/artifact-rollout=<rollout>`. The rollout then writes that object. A switch that any other `SwitchArtifact` declares (in any namespace) is held back: phase `Paused`, reason `Held`, and the message names that object.
- **Order.** Every switch of a stage is released before any switch of a later stage; switches no stage selects come last; within a stage, name order. A switch that is held back holds back the later stages, but not the other switches of its stage. At most one spine, and one member of each MLAG pair (from `SwitchMLAG`), is released per batch. A spine or MLAG member is not released while any `SwitchArtifact` of another spine or of its MLAG peer has an unobserved generation or is neither confirmed nor rolled back (phase `Paused`, reason `Blocked`, the message names that `SwitchArtifact` and what the artifact controller last reported for it). An `Observe` `SwitchArtifact` changes nothing on its switch, so it holds back nothing on its own; while a `Manage` `SwitchArtifact` of the same switch is changing too, it is named with "Observe declaration not running on the switch; set Manage or delete it". The rollout checks every `SwitchArtifact`, of any namespace and owner, including another rollout's and those of switches it does not select.
- **Spines.** `spineSelector` is required, and the API server refuses an empty one (`spineSelector: {}` matches every Switch, not none). For a fabric without spines, select a label no Switch carries:

  ```yaml
  spineSelector:
    matchLabels:
      sonic.k8c.io/no-spines: "true"
  ```

  A switch is a spine when the `spineSelector` of any `SwitchArtifactRollout` in the cluster matches it, so that all rollouts take the same switches as spines.
- **The groups outlive the rollout.** A switch is also a spine while any of its `SwitchArtifact`s carries `sonic.k8c.io/artifact-spine: "true"`, and the switches an `sonic.k8c.io/artifact-mlag-group` annotation lists are MLAG peers, also after the `SwitchMLAG` is gone. So editing or deleting the rollout that released a spine, or deleting a `SwitchMLAG`, does not let another rollout release a second member of the group while the first is still changing. The next write of a `SwitchArtifact` sets the annotations from the selectors and `SwitchMLAG`s of that time. A hand-written `SwitchArtifact` may carry them too. Remove a stale annotation by hand when a switch is no longer a spine or MLAG member and its `SwitchArtifact` is not written again.
- **A SwitchArtifact without a Switch** (an orphan) is in every group, since its labels and MLAG pairs are unknown. While it has not been confirmed or rolled back, it holds back every spine and MLAG release of every rollout, and the release of every other `SwitchArtifact`; the message reads "Switch X does not exist; delete the SwitchArtifact ns/name once the device is gone". An orphan whose last state was confirmed or rolled back (`status.confirmedGeneration` or `status.rolledBackGeneration` equals its generation) holds back nothing.
- **A release recorded but not yet written** (its write failed, or the manager stopped in between) passes the same checks again before it is written. If another spine or MLAG peer started changing in the meantime, or the rollout was paused (by a failure, the deadline, an abort or `spec.paused`), it is dropped: nothing of it reached the switch, and the switch is released again in order later.
- **One decision at a time.** The rollout controller runs with a single worker, and the checks above rely on it: one rollout's step reads the `SwitchArtifact`s another rollout's step wrote. Run a single active manager (`--leader-elect` when more than one replica runs).
- **The artifact controller applies the same gate.** Before it releases a `SwitchArtifact`, hand-written or a rollout's, the artifact controller checks the same spine and MLAG groups: it does not release while a `SwitchArtifact` of another member may be changing. Such a `SwitchArtifact` waits with reason `WaitingForGroup` on its conditions (the message names what it waits for) and reports phase `Unknown`, so that it does not look confirmed to the other gates; it is checked again every 15 seconds. Of two that wait for each other, the one first in `namespace/name` order goes first. The gate checks of the controller's workers are serialized, and a `SwitchArtifact` yields only to a `WaitingForGroup` marker that this manager process wrote itself and that has not passed the gate since; a marker found in the stored status but not written by this process (for example one left by a manager that stopped while it wrote a release) counts as changing. After a restart or a leader hand-off, nothing is yielded to until markers are written again, which delays a release by one pass but never lets a stale marker through. The tie-break is per process, so it relies on a single active manager, as the rollout controller does: `--leader-elect`, the default of the shipped manager deployment (`config/manager`), keeps it so when more than one replica runs. A hand-written `SwitchArtifact` of a spine waits while another spine's `SwitchArtifact` is unconfirmed, for any reason (a `Manage` declaration the switch does not confirm, a switch that is not connected), and an unconfirmed orphan holds back everything.
- **A switch leaves the selection** (label or selector changed, or the `Switch` deleted) after it was released: it stays in the batch, marked "left the selection" in the message, until its `SwitchArtifact` is confirmed or rolled back, or the progress deadline moves it to `status.stalled`. A release whose `SwitchArtifact` was never written is dropped, since nothing of it reached the switch.
- **A batch completes** when the `SwitchArtifact` of each switch in it reports, for its current generation, phase `Confirmed` and that the released switchlet runs. Only then is the next batch released. While a batch waits, the message carries what the artifact controller last reported for a `SwitchArtifact` it could not go on with (for example a refusal of the switch's supervisor), and so does the pause at the progress deadline.
- **Complete** means every selected switch confirmed the revision. A switch whose `SwitchArtifact` declares the revision but is unconfirmed and in no list of the status (for example a write that the client saw fail and the API server committed later) is added to `status.stalled`, and the rollout is `Degraded` until it is confirmed or rolls back.
- **A switch rolls back** its candidate (`status.rolledBackGeneration` of the `SwitchArtifact` equals its generation): the switch is listed in `status.failed` with the revision and the digest it rolled back, and with `pauseOnFailure` the rollout pauses with reason `Failed`; the message names both. No further batch is released until `spec.resume` is set to a new value. A failure resumed past does not pause the rollout again. A `SwitchArtifact` the API server refuses to write (for example because an admission policy denies it) is recorded the same way, with reason `Rejected`.
- **The progress deadline** passes before a batch completes (default 900 seconds, longer than the supervisor's five-minute deadline): the switches move to `status.stalled` and the rollout pauses with reason `ProgressDeadlineExceeded`. A stalled switch that later rolls back is recorded as a failure. A release whose `SwitchArtifact` could not be written by then (for example, the API server kept failing) is dropped from the batch, and the pause message carries the last write error.
- **Resume** (`spec.resume` set to a new value) continues without waiting for failed or stalled switches and ends an abort. **Abort** (`spec.abort` set to a new value) releases nothing until the next resume; switches already released keep their declaration. If the rollout has both values but no `status` (it was restored from a backup without its status, or created again from Git), the manager cannot tell which came last: the rollout is aborted until you set `spec.resume` to another value, and the message says so. **`spec.paused: true`** stops new batches; a released batch still completes.
- **A new template** starts again from the first stage. A paused rollout stays paused until it is resumed: fix the template and resume in one edit.
- **Creating a rollout writes SwitchArtifacts.** The first batch is released as soon as the rollout exists, so permission to create a `SwitchArtifactRollout` amounts to permission to create and update `SwitchArtifact`s in its namespace. Grant it like that, and create a rollout with `spec.paused: true` to review its first batch in the status before anything is written.
- **A SwitchArtifact deleted in flight** keeps its finalizer, and with it the gate of its groups, until the switch settled (see [Declaring a release](#declaring-a-release)). If the finalizer is removed by hand, or the `Switch` is gone, the release stays in the batch until the progress deadline, marked as deleted in the message, and is not recreated; then the rollout pauses with reason `ProgressDeadlineExceeded` and the release moves to `status.stalled`, where it stays until `spec.resume` is set to a new value. Until then no rollout releases another member of the switch's groups, as they were recorded in the release (`spine`, `mlagGroup`). Check that the switch settled, then resume. Deleting the rollout that holds the record lifts this protection.
- **A deleted SwitchArtifact is recreated.** If a `SwitchArtifact` the rollout wrote is deleted while its switch is still selected, the next batch that reaches the switch creates a new one. Take the switch out of the selection first if that is not wanted.
- **An invalid spec** (a selector the controller cannot parse, or a rollout without `spec.template.switchlet`) is reported with phase `Degraded`, reason `InvalidSpec` and the error in the message, and nothing is released. During a pause that only a resume ends (`Failed`, `ProgressDeadlineExceeded`), the reason is kept and the message keeps the pause, so fixing the spec does not end the pause. A resume set in the same edit as an invalid spec takes effect once the spec is valid again.
- **Status writes rejected by the schema.** On API servers without CRD validation ratcheting, a rollout stored before a schema rule it breaks (for example an empty `spineSelector`, stored before the rule existed) has every status write rejected, so `InvalidSpec` cannot be shown in its status. The controller then emits a `Warning` Event with reason `StatusRejected` on the rollout (`kubectl get events --field-selector involvedObject.name=<rollout>`); fix the spec so that it passes the current schema.
- `kubectl get switchartifactrollouts` shows the phase, reason, batch number and the pending and updated switch counts; `-o wide` adds the revision and the message.
