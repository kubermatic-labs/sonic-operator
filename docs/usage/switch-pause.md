# Pausing a switch

`spec.paused: true` on a `Switch` stops every new write to that switch: the
manager writes no new configuration for it, and its switchlet starts none that
was written before and refuses commands that change the switch, such as
`Reboot`. Use it for a maintenance window, while you investigate a switch by
hand, or to keep one switch out of a change that goes to the rest of the fabric.

```sh
kubectl patch switch leaf-1 --type merge \
  -p '{"spec":{"paused":true,"pauseReason":"CHG-1234: optics replacement"}}'

# resume
kubectl patch switch leaf-1 --type merge -p '{"spec":{"paused":false}}'
```

`spec.pauseReason` is optional free text (up to 256 characters). It is shown
in every message that reports the pause.

## What you see

- `kubectl get switches` has a `Paused` column.
- The `Switch` has the condition `Paused=True`, reason `SwitchPaused`, whose
  message names `spec.paused`, the reason and the command to resume, and says
  whether the switchlet enforces the pause. After the resume it turns
  `Paused=False`, reason `NotPaused`.
- `kubectl sonic status <switch>` shows the state as `<state>,Paused`, a
  `Paused: yes (<reason>)` line and a `Pause enforced by the switch` line.
- Every write the manager holds reports reason `SwitchPaused`:
  - the `Compiled` condition of the `Switch` when the compiler holds a change
    ("The compiled change is held, the SwitchConfig keeps generation N: ...");
  - the `Ready` condition of each object with a held change, as `False`; the
    others keep the status of the generation the switch has;
  - `SwitchArtifact` candidates.
- The switchlet reports reason `SwitchPaused` too:
  - the `Configured` condition of the `SwitchConfig`, as `False`, when it holds
    a generation that was written before the pause. A generation it already
    applied stays reported as applied;
  - a `SwitchCommand` it refused.

Every hold ends with the resume. A refused command does not run later: issue it
again.

## What is held

- **SwitchConfig.** The compiler writes no new `SwitchConfig` generation and
  no first `SwitchConfig` for a paused switch. A switchlet reports the
  device in its `SwitchConfig`, so a new switch that is created
  paused has no device facts and no `SwitchInterface` objects until the
  resume.
- **A written generation.** The switchlet does not start a generation that was
  written before the pause and not started yet.
- **SwitchCommand.** The switchlet refuses `Reboot`, `ReleaseClaims` and
  `ClaimVLANs` (`Refused`, reason `SwitchPaused`). Commands that only read, such as
  `ShowVersion` and `Diff`, still run.
- **Artifacts**: no new version of the switchlet is requested, and one that was
  released but not taken up is not started. A request that the switch already
  took up (`SwitchArtifact.status.switchlet` reports `Preparing` or a later
  phase for it) continues to its end, also when its download has to be repeated.
  To stop it, set `spec.managementPolicy` of the `SwitchArtifact` to `Observe`
  while it is `Preparing`.

What the switchlet reports is still taken over: the `Switch` status, ports and
neighbors.

## Changes already in flight

A pause never strands a change on the switch. A generation that the switchlet
already started is verified and confirmed as usual, or rolled back. The rollback
at the deadline, by the independent watchdog and after a crash or a reboot does
not depend on the pause. A command that already runs ends.

## How the switch learns of the pause

The compiler copies `spec.paused` and `spec.pauseReason` to the annotations
`sonic.k8c.io/switch-paused` and `sonic.k8c.io/switch-pause-reason` of the
switch's `SwitchConfig`. That is no new generation: it carries none of the
configuration the pause holds back, and the switchlet applies nothing because of
it. Do not change these annotations; the compiler puts them back.

The switchlet asks kube-apiserver before it starts a generation or a command
that changes the switch, so the pause holds from the moment it is in the
`SwitchConfig`. That is normally within a second of the change of
`spec.paused`. What starts in between is finished.

- **Without kube-apiserver** the switchlet starts nothing: a generation, a
  command and a release each need an answer from it first. That is the same after
  a restart of the switchlet or the switch. The pause is not stored on the
  switch; the switchlet reads it again when it is connected.
- **A switch without a `SwitchConfig`**, such as one that was created paused,
  cannot tell whether it is paused. It refuses `Reboot`,
  `ReleaseClaims` and `ClaimVLANs` with reason `PauseUnknown`. It does take up a release of the switchlet: the
  manager releases none for a paused switch.
- **A switch that enrolls again** while it is paused, because its
  `spec.provisioningGeneration` was raised, gets a new `SwitchConfig` that
  carries the pause from the start. Its switchlet applies no configuration until
  the resume.
- **A command that no switchlet saw** while the switch was paused, because it was
  not connected, was not refused either. It runs after the resume if it is still
  valid (at most an hour, 5 minutes by default). Withdraw it with
  `kubectl sonic cancel`.
- **An older switchlet** ignores the annotations. It still applies a generation
  written before the pause and still runs `Reboot`. A switchlet that enforces the
  pause lists `pause` in `SwitchConfig.status.driver.capabilities`; the
  `Paused` condition and `kubectl sonic status` say when it does not. Upgrade
  the switchlet, and until then issue no command to a paused switch that you do
  not mean to run. A switch that v0.2.0-beta.1 or earlier installed has to be
  [migrated or reinstalled](provisioning.md#upgrading-a-switch-with-the-old-agent) for this.
- **An older manager** does not write the annotations, and does not remove them.
  Resume every switch before you downgrade the manager, or remove the annotation
  by hand afterwards:
  `kubectl annotate switchconfig -n sonic-switches leaf-1-g1 sonic.k8c.io/switch-paused-`.

## Deletions

Deleting an object does not drop configuration from a paused switch: the
generation that drops it is a new generation and is held by the compiler like any
change. The `Switch`'s `Compiled` condition reports the hold.

## Resume

Set `spec.paused` to `false`. The compiler then writes the newest compiled
revision as one new generation: intermediate changes made while paused are
not written one by one. The same write ends the pause for the switchlet, so a
generation it held is skipped and only the newest one is applied. If nothing
changed meanwhile, or a staged rollout holds the change back, the switchlet
applies the generation it held.

## Staged rollout

A paused switch is not skipped by a [staged rollout](/usage/staged-rollout).
The rollout releases it with its batch like any other switch; the compiler
keeps the released revision pending (`status.pendingSwitchConfig`) and
writes nothing. The batch therefore does not converge, its step message says
which members are paused, and at `progressDeadlineSeconds` the rollout
pauses with reason `ProgressDeadlineExceeded`, lists the switch in
`status.rollout.stalled` and names it as paused by `spec.paused`. This is
deliberate: skipping it would let the next batches, its MLAG peer or the
other spines change while it keeps the old configuration.

To continue, either resume the switch (its released revision is then written and the batch converges), or resume the rollout
(`spec.rollout.resume`) to go on without it. A switch you resume later gets
its revision in order when it is released again.

## Limits

- **Direct changes on the switch** (CLI, `config` commands, a local switchlet
  tool) are not affected.
- The pause is not a lock against other writers of the API: a second manager
  that does not know the field, or one from an older release, writes new
  `SwitchConfig` generations as before. A switchlet that enforces the pause
  holds them as long as the annotation is there.
