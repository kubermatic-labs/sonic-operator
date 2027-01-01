# Upgrading the rollback watchdog

Status: accepted, December 30, 2026 · Issue #168

## Problem

The rollback watchdog (`cmd/host-recovery`) rolls a SwitchConfig transaction
back when the switchlet cannot. It is the last line of defence, so it is
installed apart from the switchlet, and until now only the ZTP script installs
it. A fix in it needs another ZTP run on every switch.

## Decisions

- `SwitchArtifact` gets a field `spec.watchdog`. There is no new kind.
- One generation may declare both programs. The watchdog goes first. The
  switchlet follows only once the watchdog is confirmed, and never at the same
  time.
- The manager has a flag for it, `--allow-watchdog-upgrades`, off by default.
- A version that failed its rehearsal or its proof is not tried again until
  somebody declares a new generation.
- Only the binary changes. The units and the configuration stay.

The artifact supervisor does the work on the switch, as it does for the
switchlet, with a journal of its own.

## Rules

1. **A working watchdog is installed at every moment.** The binary is only ever
   replaced by a rename of a complete, synced file on the same filesystem, so a
   crash leaves the old or the new one, never a part of one. The new one is not
   renamed into place before its rehearsal passed on this switch.
2. **No upgrade begins while a transaction is in flight.** In flight means that
   the transaction journal has an entry: applying, waiting for confirmation, or
   rolling back.
3. **No transaction begins while the new version is not proven.** Until the
   upgrade is confirmed or rolled back there is nothing on the switch that the
   watchdog could have to roll back.
4. **What is not certain is refused**, or goes back to the previous version.
5. **An installed version is dealt with in its own SONiC image.** `/host`, with
   the journal and the reservation, is common to the images of a switch. The
   installed files are not. The journal names its image. Another image ends the
   upgrade only if the journal excludes that anything was installed, and leaves
   it alone otherwise.

Rules 2 and 3 need one step that is atomic for both sides. The supervisor takes
the lock of the transaction journal (`txn.WhileSettled`), checks that there is
no entry, and makes its reservation
(`/host/sonic-operator-artifacts/reservation.json`) before it gives the lock
back. The switchlet holds the same lock from before its snapshot until the
entry is saved, and the snapshot is refused while there is a reservation. The
lock order is that of the switchlet: transaction journal, network journal, host
record.

Reading the journal without the lock, as an upgrade of the switchlet does, is
not enough here. A transaction could be journaled between the check and the
reservation. The switchlet rolls that one back by itself, but if it crashes,
the unproven watchdog would have to.

## Before anything is staged

The supervisor refuses the request unless all of this holds:

- the caller is the main process of the switchlet service;
- the switch was installed by ZTP with a supervisor, and runs the SONiC image of
  that installation;
- no upgrade of the switchlet is in flight;
- the installed watchdog was installed by ZTP
  (`/var/lib/sonic-operator/ztp-installed`) or confirmed by an earlier upgrade;
- its units are the generated ones, without drop-ins, its timer is enabled and
  active, its last pass succeeded and its heartbeat is recent. There must be
  something good to go back to;
- the new file has the declared digest, is an x86-64 executable, and contains
  the rehearsal protocol. An older watchdog does not.

## States

The journal is `/host/sonic-operator-artifacts/watchdog/journal.json`. Every
write is a synced temporary file, a rename, and a sync of the directory. The
directory also holds a copy of the new and of the previous binary.

| Phase | What happens | Next |
| --- | --- | --- |
| `Staged` | Both copies are stored. The supervisor waits until no transaction is in flight and the installed watchdog works | `Rehearsing`; after 5 minutes `RolledBack`, `NotStarted` |
| `Rehearsing` | The new version rolls back a prepared generation in a scratch directory; see below | `Rehearsed`, or `RolledBack`, `RehearsalFailed` |
| `Rehearsed` | The supervisor waits for the locks, and until the installed watchdog works. Under the locks it checks that no transaction is in flight and that the installed file is still the one it saw, and makes the reservation | `Installing`; `Conflict`; after 5 minutes `RolledBack`, `NotStarted` |
| `Installing` | The new binary is written, synced and renamed into place | `Proving` |
| `Proving` | Three good passes in a row, started by the timer after the rename, within 3 minutes | `Confirmed`, or `RollingBack` after the first bad pass or at the deadline |
| `RollingBack` | The previous binary is renamed into place. The supervisor waits up to 5 minutes for one good pass of it | `RolledBack` |
| `Confirmed`, `RolledBack`, `Conflict` | The reservation is released, the copies are deleted | |

Only `NotStarted` may be requested again for the same generation: the new
version did not fail anything. Every other end is final for the generation.

### The rehearsal

The supervisor writes the new version next to the installed one under another
name and prepares a scratch journal with an overdue generation that changed
every table group of the installed watchdog's heartbeat
(`internal/switchlet/txn/rehearsal`). It then runs the new version with
`--rehearse=DIRECTORY`. That run

- reads the recovery configuration, connects to CONFIG_DB, and opens the
  management journal and the transaction journal of the switch with the real
  drivers. It writes to none of them, and writes no heartbeat;
- makes one real pass over the scratch journal. Its table groups have the real
  names, but each is a file in the scratch directory.

The supervisor reads the result from the files: the entry is gone, every group
has its saved value, the heartbeat covers all groups. A new version that cannot
restore a group that the installed one can restore fails here.

Before the rehearsal, and again before the installation, the installed version
must have completed its last pass. If it did not, for example because Redis is
down, the supervisor waits, and after 5 minutes the upgrade ends `NotStarted`.
A failure that begins later, during the rehearsal or the proof, cannot be told
apart safely from a failure that the new version caused. It counts against the
new version, and the generation is not tried again: a Redis restart in the wrong
second needs a new generation.

The rehearsal does not show that the new version restores CONFIG_DB correctly.
The tests of the release do that.

### A good pass

systemd reports the start and the exit of the last run of
`sonic-operator-host-recovery.service`. A pass counts when it started after the
rename (so it runs the new file), ended with success, and left a newer
heartbeat of this boot that covers every group of the previous watchdog. Both
times are systemd's, on the monotonic clock.

## Crash and power loss

*Supervisor stops* means a crash or restart of the supervisor on the same boot.
After a power loss or reboot the boot ID differs.

| Journal | Installed | Supervisor stops | Power loss |
| --- | --- | --- | --- |
| Request accepted, journal not written | previous | Nothing happened; asked again | the same |
| `Staged` | previous | Goes on | Ends `NotStarted` |
| `Rehearsing` | previous | Ends `RehearsalInterrupted`. Not repeated: the rehearsal may be the reason | the same |
| `Rehearsed` | previous | Goes on; every check is made again | Ends `NotStarted` |
| `Rehearsed`, reservation made | previous | Goes on; the reservation is its own | Ends `NotStarted` and releases it |
| `Installing` | previous or new | Goes back | Goes back |
| `Proving` | new, rehearsed | Goes on; the passes counted so far are in the journal | Goes back |
| `Proving` done, `Confirmed` not written | new, three good passes | Goes on, and confirms | Goes back |
| `Confirmed`, reservation held | new, proven | Releases it | the same |
| `RollingBack` | new or previous | Renames again if needed | the same |
| `RolledBack`, reservation held | previous | Releases it | the same |

After a power loss while the new version is installed but not proven, the timer
may start it before the supervisor goes back. That version passed its rehearsal
on this switch, and rule 3 still holds: the reservation is on `/host` and
survives, so there is no transaction for it to roll back, and none begins.

If the supervisor never comes back, the reservation stays. The switchlet then
refuses every new generation and says so. The configuration on the switch stays
as it is.

### Another SONiC image boots

After a power loss, or because somebody chose it, the switch may boot another
image than the one of the upgrade. That image has a watchdog of its own, which
its ZTP run installed, and which this upgrade never touched.

`Installing` is saved and synced before the first write to the installed file, so
the phase says whether that file can have changed:

| Journal | Installed in the image of the upgrade | In the other image |
| --- | --- | --- |
| `Staged`, `Rehearsing`, `Rehearsed` | previous | The upgrade ends `RolledBack`, `NotStarted` |
| `Conflict`, or `RolledBack` with `NotStarted`, `RehearsalFailed` or `RehearsalInterrupted`, not released | not changed by the upgrade | The end is completed; phase and reason stay |
| `Installing`, `Proving`, `RollingBack` | previous or new | Nothing is changed. The reservation keeps transactions out |
| `Confirmed`, or `RolledBack` with another reason, not released | the version that stays | Nothing is changed. The reservation, if still held, keeps transactions out |
| released | the version that stays | The upgrade has ended; a new one may begin |

A crash between the reservation and the record `Installing` leaves `Rehearsed`:
nothing was installed. A crash right after the record counts as installed,
although the old file may still be there. So does a reason that the supervisor does
not know. If it cannot confirm which image runs, from
`/etc/sonic/sonic_version.yml` and its policy, it changes nothing. An unreadable
journal stops it in every image.

**Nothing was installed.** The running image saves the end in the journal,
releases the reservation, and deletes the copies and the scratch directory:

| Leftover | Where | What happens to it |
| --- | --- | --- |
| Copies of both versions, scratch directory of the rehearsal | `/host/sonic-operator-artifacts/watchdog`, shared | Deleted |
| Reservation, if made already | `/host/sonic-operator-artifacts/reservation.json`, shared | Released, under the same locks as always |
| Program of the rehearsal, `/usr/local/sbin/.sonic-operator-host-recovery.rehearsal` | the image of the upgrade | Stays; the running image cannot reach it. No unit starts it, nothing checks for it, and the next upgrade in that image replaces and then deletes it |

A crash in the middle is completed by whichever image boots next. The first image
then finds an ended upgrade and its previous watchdog, and does nothing.

The version did not fail, so the same generation may be requested again, and the
switchlet does that. The new upgrade belongs to the image that runs then, and
installs the version there. `NotStarted` is written once for an upgrade, when the
image changed, so an image that keeps running does not go back and forth between
the two. The switchlet of the generation still waits: only a confirmed watchdog lets
it go on. If the first image boots again, the rules of this section apply to the
new upgrade, now with the images the other way round.

**Something may have been installed.** The supervisor changes neither the
watchdog of this image, nor the journal, nor the reservation, and starts no
upgrade of either program. It does not restore a confirmed switchlet either. It
logs, and answers every request with, the name of the image to boot. Once that one
runs, the upgrade ends there as after any power loss, and the other image can be
booted again. If the image of the upgrade is gone, nobody can end it, and SONiC has
to be reinstalled through ONIE.

A confirmed version is recorded per image (`kept`). In another image it is
neither installed nor known: a file with its digest there counts as changed by
hand unless ZTP or an upgrade installed it there. The release may be installed
there with the same generation, if the switchlet of that generation is not
installed yet, and with a new one otherwise.

## An open transaction

- **Before the rename** the upgrade waits, at most 5 minutes, and then ends
  with nothing installed.
- **After the rename** there can be none. If the supervisor still finds an entry
  in the journal, it goes back at once. Going back needs no lock and does not
  wait for the transaction: the previous version is the one known to work.
- **A rollback is never blocked by an upgrade.** The reservation refuses new
  work only. A pass of either version finishes a rollback in spite of it.

## What stops with a report

- The saved copy of the previous version is damaged when it is needed. The new
  version stays, the phase stays `RollingBack` with the reason
  `PreviousDamaged`, and the reservation stays, so nothing is applied. SONiC has
  to be reinstalled.
- The previous version makes no good pass within 5 minutes after it was put
  back. The upgrade ends with the reason `RestoredUnproven`. The switchlet
  applies nothing without a recent heartbeat, so this is safe, but somebody has
  to look at the watchdog's log.
- The upgrade belongs to another SONiC image, and may have installed something
  there; see above.
- The journal cannot be read. The supervisor then starts no upgrade of either
  program.

## Installation

`Confirmed` records the digest for this SONiC image. A later ZTP run keeps such a
watchdog if it keeps the switchlet too. If it installs another switchlet, it
installs its own watchdog with it: a confirmed one may be older than that
switchlet, and unable to restore one of its table groups. The digest still counts
as known content, so the script may replace the file. The script waits for an
upgrade in flight, except for one that belongs to another image: it stops and
names that image, or goes on if nothing was installed there, because the
supervisor that it installs ends such an upgrade.

## Not part of this

- The units and the recovery configuration. A release that needs other units
  needs a ZTP run.
- The supervisor itself. A switch gets the first supervisor that can do this
  with a ZTP run.
- Signatures (#340): the switch checks the declared SHA-256 digest only.
- The proof on hardware.
