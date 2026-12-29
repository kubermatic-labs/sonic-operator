# Pausing a switch

`spec.paused: true` on a `Switch` stops the manager from starting any new
write to that switch. Use it for a maintenance window, while you investigate
a switch by hand, or to keep one switch out of a change that goes to the rest
of the fabric.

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
  message names `spec.paused`, the reason and the command to resume. After
  the resume it turns `Paused=False`, reason `NotPaused`.
- `kubectl sonic status <switch>` shows the state as `<state>,Paused` and a
  `Paused: yes (<reason>)` line.
- Every write the manager holds reports reason `SwitchPaused`:
  - the `Compiled` condition of the `Switch` when the compiler holds a change
    ("The compiled change is held, the SwitchConfig keeps generation N: ...");
  - the `Ready` condition of each object with a held change, as `False`; the
    others keep the status of the generation the switch has;
  - `SwitchArtifact` candidates.

The hold ends with the resume.

## What is held

- **SwitchConfig.** The compiler writes no new `SwitchConfig` generation and
  no first `SwitchConfig` for a paused switch. A switchlet reports the
  device in its `SwitchConfig`, so a new switch that is created
  paused has no device facts and no `SwitchInterface` objects until the
  resume.
- **Artifacts**: no new version of the switchlet is requested. A request that
  the switch already took up continues.

What the switchlet reports is still taken over: the `Switch` status, ports and
neighbors.

## Changes already in flight

A pause never strands a change on the switch. A generation that was written
before the pause is applied, verified and confirmed by the switchlet as usual, or
rolled back.

## Deletions

Deleting an object does not drop configuration from a paused switch: the
generation that drops it is a new generation and is held by the compiler like any
change. The `Switch`'s `Compiled` condition reports the hold.

## Resume

Set `spec.paused` to `false`. The compiler then writes the newest compiled
revision as one new generation: intermediate changes made while paused are
not written one by one.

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

- **A written generation.** The switchlet applies whatever its `SwitchConfig`
  already carries, also a generation written right before the pause.
- **SwitchCommand.** Operator commands (`kubectl sonic`, `SwitchCommand`,
  including `Reboot`) are executed by the switchlet and are not held by the
  pause. Do not issue commands to a paused switch that you do not mean to
  run.
- **Direct changes on the switch** (CLI, `config` commands, a local switchlet
  tool) are not affected.
- The pause is enforced by the manager. It is not a lock on the switch: a
  second manager that does not know the field, or one from an older release,
  writes as before.
