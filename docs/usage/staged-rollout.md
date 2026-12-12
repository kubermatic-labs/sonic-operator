# Staged rollout of SwitchConfig revisions

A compiler bug or a wrong fabric-wide change would otherwise reach every switch at once. Commit-confirm only protects the management path, so a change that breaks tenant traffic while management stays up is not rolled back by the switch. A staged rollout releases a new `SwitchConfig` revision to the switches of a fabric in batches and stops when a switch fails.

The rollout is off by default. It needs the manager flags `--enable-switchconfig-compiler` and `--switchconfig-staged-rollout`. A batch completes only when its switches report their `SwitchConfig` status, so in practice it also needs `--deliver-switchconfig` (or a switchlet that writes the status itself).

## What is staged

- Only changes are staged. The first `SwitchConfig` of a switch is written at once: there is no previous revision to keep.
- While a switch waits for its batch, the compiler keeps its current `SwitchConfig` and per-switch Secret and sends nothing to the switch, including retries of the current generation: the delivery stages the current source objects, which already carry the held change.
- Kinds that are still written by their per-kind reconcilers (Port, VLAN, PortBreakout, Management, System, MLAG, EVPN, EVPNPeer, FRRMigration) are **not** staged: their reconcilers write a change at once, as before. Only what reaches the switch through the `SwitchConfig` is staged.
- With no rollout configured, or for a switch outside a staged fabric, the compiler behaves exactly as without the flag.

## Configure a fabric

A switch joins a fabric with the label `sonic.k8c.io/fabric=<fabric name>`. A label has one value, so a switch is in at most one fabric.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Fabric
metadata:
  name: dc1
spec:
  rollout:
    batchSize: 2
    stages:
    - name: canary
      selector:
        matchLabels:
          rollout.example.com/canary: "true"
    - name: leaves
      selector:
        matchLabels:
          role: leaf
    spineSelector:
      matchLabels:
        role: spine
    pauseOnFailure: true
    progressDeadlineSeconds: 600
```

- `batchSize` (default 1) is the largest number of switches released together.
- `stages` orders the rollout. Every switch of a stage is updated before any switch of a later stage; switches no stage selects come last. Within a stage, switches are released in name order.
- `spineSelector` selects the spines. At most one spine is released per batch.
- The two members of an MLAG pair (from `SwitchMLAG` objects) are never released in the same batch.
- `pauseOnFailure` (default true) pauses the rollout when a switch rolls back its new revision. Without it the failure is recorded and the rollout continues.
- `progressDeadlineSeconds` (default 600) is how long a batch may take to converge.

## How a rollout proceeds

1. The compiler compiles a changed revision for a switch. Instead of writing it, it sets `Switch.status.pendingSwitchConfig` (revision, fabric, since) and the `Compiled` condition of the `Switch` to `True` with reason `RolloutPending`. The source objects' `Compiled` message names the held revision. `kubectl get switches` shows the held revision in the `Pending` column.
2. The rollout controller picks the next batch from the pending switches and lists it in `Fabric.status.rollout.batch` (switch and revision). Only then does the compiler write that revision.
3. A batch is complete when every switch in it reports `appliedGeneration == generation` and `Configured`, `Running` and `Persisted` are `True` for that generation. The next batch is released then.
4. When nothing is pending, the phase is `Complete`.

`kubectl get fabrics` shows the phase, the reason, the batch number and the number of pending switches; `-o wide` adds the message.

## Failures, unreachable switches and operator actions

- **A switch rolls back** (`failedGeneration == generation`): with `pauseOnFailure`, the rollout pauses with reason `Failed`, and no later batch is released; those switches keep their previous `SwitchConfig`. The switch is listed in `status.rollout.failed` until its revision changes.
- **A switch is unreachable** or otherwise does not converge: the batch does not wait forever. When `progressDeadlineSeconds` has passed, the rollout pauses with reason `ProgressDeadlineExceeded` and lists the switches in `status.rollout.stalled` and in the message. A stalled switch keeps the revision it was released with and applies it when it comes back.
- **Resume**: set `spec.rollout.resume` to a new value, for example a timestamp. The rollout then continues without waiting for failed or stalled switches, and releases revisions held by an abort.
- **Abort**: set `spec.rollout.abort` to a new value. No further batch is released, and every revision that is pending at that moment is held (`status.rollout.held`) until the switch's compiled revision changes again or the rollout is resumed. Switches that were already updated keep their new revision; to undo it, revert the change, which rolls out like any other change.
- **Pause**: `spec.rollout.paused: true` stops releasing further batches. A batch already released still converges.

## Changes during a rollout

- **A newer change supersedes the rollout**: a switch that has not been released never receives the intermediate revision; it gets the newest one when its batch comes. A released switch whose revision changes before the compiler wrote it leaves the batch. A switch that was already updated becomes pending again. Batches are always picked from the front of the order, so the newest change starts again with the first stage and the first switches.
- **Switches join or leave**: a switch that leaves the fabric (label removed, or `Switch` deleted) leaves its batch, and its changes are written at once from then on. A switch that joins gets its first `SwitchConfig` at once and its later changes through the rollout.
- **Manager restart**: the rollout keeps no state in memory. Releases, the batch, its start time, failures, holds and the last resume and abort values are in `Fabric.status.rollout`, and held and written revisions are in `Switch.status`. A restarted manager continues from there. The compiler writes the `SwitchConfig` before it records the revision on the `Switch`, and reads the `Fabric` without the cache before it writes a held revision, so a withdrawn release is never acted on.
