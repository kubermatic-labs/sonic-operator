# Moving a switch to the switchlet without a reinstall

Dec 28, 2026 · Status: Proposal, nothing is implemented or tested · Related: #273, #275 · Part of #64

## Summary

A switch that was configured by push delivery is moved to the [switchlet](../usage/switchlet.md) by [installing SONiC again](../usage/switchlet-migration.md). That takes the switch out of service, and usually needs the SONiC installer and someone at the console.

This document proposes a second way, over SSH: SONiC, its image and its configuration stay. A tool on the switch stops the old agent and moves its programs and records into an archive. Then the generated ZTP script installs the switchlet as usual. The switchlet finds a switch that is configured but has no records, and takes over the values that already match its `SwitchConfig`.

It needs no new image and no reboot, and the data plane should keep forwarding. The price is that the switchlet does not own what it takes over; see [What is lost](#what-is-lost).

It can be developed on its own, as a separate tool. The CRDs, the manager and the switchlet do not change.

**This does not change the current instructions.** Until the method is built and tested on hardware, a switch is moved by reinstalling it.

## Relation to the earlier decision

The [target architecture](target-architecture-revised.md#decisions) decided against an in-place takeover of push-delivery journals. This proposal does not take the journals over either: it puts them away. The switchlet's refusal (`PushDeliveryState`) stays as it is.

It does set aside a rule of the migration guide: not to remove journals on a switch that was not reinstalled, because its configuration would then belong to nobody. That stays true for a switch whose records own something. The tool therefore reads the records first, and treats the two cases differently.

## Why it can work

| Fact in the code | Consequence |
| --- | --- |
| The switchlet applies through the same engine as push did (`internal/agent/sonic`) | A value that is already in CONFIG_DB and equals the desired one is recorded and not written |
| A value that differs and is not owned is refused (`EnsureNetworkResource`) | A mismatch stops the generation instead of overwriting the switch |
| A network record lists separately what it manages (`fields`) and what it created (`owned`) | A tool can tell whether removing the records loses anything |
| The ZTP script accepts a switch with a saved `config_db.json`, and leaves the FRR mode and the breakouts alone if they are already right | The script needs no change for this case |
| The script stops at files it did not install, and at `/host/sonic-operator-host-bootstrap` | The old installation has to be moved away completely first |

Records can own nothing in practice. On one bench fleet the push agents had themselves been put on switches that were already configured. There, no network record on any of the switches owned a field.

## What is lost

**Ownership of what is already on the switch.** For the switchlet, everything it finds was there before. With a few exceptions, such as the admin state of a port, it then:

- keeps the value and reports drift, but refuses to change it to another one;
- removes nothing of it when the object is deleted;
- does not take a port out of a VLAN, even with `reconcilePolicy: Owned`, if the port was a member before.

Such a change needs a manual step on the switch first. Whatever the switchlet adds later is its own and behaves normally. A reinstall does not have this limit, because the switchlet then creates everything itself. **That is the main reason to still choose a reinstall.**

**The history in the journals.** It stays in the archive, but nothing reads it any more.

## The method

### 1. `check`

Reads only. It refuses, and names what it found, if:

- a transaction, an artifact installation or a recovery is unfinished in any journal, or a journal cannot be read;
- the running configuration differs from the saved one;
- the switch runs BGP but not in the `Unified` FRR mode. The mode cannot be changed later on a switch with routing;
- the image has no host profile, and the switchlet is to apply host settings;
- a file of the operator also decides how the switch boots, such as the systemd drop-in that sets the management MAC address. Moving it can change the address at the next reboot. The first version refuses such a switch.

If records own something, it lists the fields. Going on then needs an explicit option, because those fields can no longer be removed through the cluster.

It also prints what `apply` would move.

### 2. Prepare the cluster

As in steps 1 and 3 of the [migration guide](../usage/switchlet-migration.md): solve what `kubectl sonic reprovision check` reports, then set `configDelivery: Switchlet`, the serial number and the new `provisioningGeneration`. From then on, the manager no longer writes to the switch.

### 3. `apply`

1. Repeat `check`.
2. Create the archive, private to root on `/host`, with a copy of `config_db.json` and a manifest: every path, its digest, and which units were enabled. Sync.
3. Stop and disable the units: the watchdog first, so that it does not roll anything back while files move, then the agent and the supervisor. Stop if one keeps running.
4. Move the programs, units, settings and journals into the archive. **Nothing is deleted, and no SONiC file is touched.**
5. Record completion.

The manifest is written first, so a run that was interrupted can be continued or undone.

### 4. Install the switchlet

Run the generated ZTP script by hand, as [Provisioning](../usage/provisioning.md) describes. The switchlet enrolls and applies its first generation as one transaction. If an entry is refused, the generation is rolled back and the message names it.

### 5. Verify

- The configuration on the switch equals the copy in the archive, except for what the `SwitchConfig` adds.
- BGP sessions did not restart: their uptime is older than the takeover.
- `kubectl sonic status` shows the current generation as applied.

### Going back: `restore`

Stops the switchlet and its watchdog, archives their files too, and puts the old ones back in place from the manifest. It refuses while a generation is in flight.

It needs a manager that still supports push delivery, with `configDelivery: Push` and a raised `provisioningGeneration`. What the switchlet changed in the meantime stays on the switch; `restore` prints the difference to the saved copy. With a manager without push delivery, the way back is a reinstall.

## Safety rules

How the three rules in [AGENTS.md](../../AGENTS.md) apply:

1. **No foreign configuration is lost.** The tool does not write to CONFIG_DB or to a SONiC file. Afterwards the existing configuration counts as foreign, which is the careful direction: the switchlet keeps too much rather than removing too much.
2. **No unconfirmed change is saved.** `check` refuses while a transaction is open. The first generation goes through the engine like any other.
3. **A rollback always finishes, or stops with a clear report.** Between `apply` and the start of the new watchdog, no watchdog runs. Nothing changes the configuration in that time, because the old agent is stopped and the manager no longer delivers.

## Alternatives

| Alternative | Why not first |
| --- | --- |
| Reinstall through ONIE | Stays the supported way, and the better one where the switchlet should own everything. Needs an outage, the installer and usually a person on site |
| Convert the records to owners of the switchlet | Keeps the ownership. But a wrong conversion makes the switchlet delete configuration, and it needs a rule for every kind. Worth it only if switches turn up whose records own much |
| Let the switchlet accept push records | Weakens a check that protects every switch, for a case that ends once all are moved |
| Delete the journals | Same effect as the archive, without a way back |

## Work packages

Each is a pull request of its own.

1. **Spike in the lab, by hand.** A switch with the agent and the records of the last release with push delivery, then the steps above. This shows whether the first generation takes over every kind without a write, and whether BGP stays up. It decides about the rest.
2. **`check`**, against fixtures of the journals.
3. **`apply` and `restore`**, with a test that interrupts them after every step.
4. **Lab scenario** in `test/vlab`, including a value that differs and a `restore`.
5. **One bench switch**, with a reboot at the end.
6. **Documentation**: a second way in the migration guide. The text of `kubectl sonic reprovision finalizers --yes`, which asks for a reinstall through ONIE, has to name both.

Proposed form: a small static Go binary that is copied to the switch and run as root. It shares the journal types and path constants with the agent, so that it reads the records with the same checks.

**Done when** a switch configured by push converges as a switchlet over SSH only, without a restarted BGP session, survives a reboot, and `restore` was shown to work.

## Open questions

1. Does every kind that push delivered take over equal values through the switchlet, in particular management, system and buffer settings?
2. Should there be a way to hand existing values to the switchlet on purpose, for example an annotation per object? It would remove the main limit, also for switches that were never managed.
3. How should switches be handled whose management MAC address is set by a file of the operator?
4. Is the method still worth it once no push-managed switches are left? It could also serve switches that were configured by hand.
