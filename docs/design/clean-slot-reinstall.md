# Reinstalling a switch without ONIE: the clean slot

Dec 28, 2026 · Status: Proposal, nothing is implemented or tested · Related: #273, #275, #158 · Part of #64

## Summary

Some changes need a switch with a freshly installed SONiC: [moving it from push delivery to the switchlet](../usage/switchlet-migration.md), and changing `spec.baseConfiguration` later, for example a port breakout (#158). Today that means an installation through ONIE. It needs the SONiC installer, a way for ONIE to find it, and in practice someone at the console.

This document proposes a second way, for a switch that already runs the right SONiC image. A tool on the switch builds a second, clean copy of that image beside the running one, a **clean slot**. The switch boots it once, as a trial. If nobody confirms the trial in time, the switch reboots into the old system, which was not changed. Only after the confirmation are the old journals put away and the provisioning script run.

It can be developed on its own: a separate binary, no change to the CRDs, the manager or the switchlet. [Work packages](#work-packages) lists the pieces.

**This does not change the current instructions.** Until the method is built and tested on hardware, a switch is reinstalled through ONIE.

## Goals and non-goals

**Goals**

- Reach the state after a fresh installation over SSH, without an installer file, DHCP or a console in the normal case.
- Return to the old system without help if the new one does not become reachable.
- Leave the old system and its journals untouched until an operator confirms the new one.
- Refuse whatever is not known to work, before anything is changed.

**Non-goals**

- Installing or upgrading to another SONiC version. That needs an installer.
- Taking over a push-managed switch in place. The [decision](target-architecture-revised.md#decisions) to move switches by reprovisioning stays: the configuration of the switch is gone afterwards, as with ONIE.
- Avoiding the outage. The data plane is down during each boot.
- Replacing ONIE. It stays the way for a damaged installation, and the last resort if this method fails.
- Boot loaders other than GRUB, Secure Boot, and images that run Docker in RAM (`docker_inram`). The first version refuses them.

## What SONiC gives us

Taken from the sources of SONiC 202511 (`installer/install.sh`, `installer/default_platform.conf`, `files/initramfs-tools/union-mount.j2`, `files/image_config/platform/rc.local` and `sonic_installer/bootloader/grub.py`). The layout was also looked at, read-only, on one switch with a 202511 image.

| Fact | Consequence |
| --- | --- |
| An image lives in `/host/image-<version>`: `fs.squashfs`, `boot`, `platform`, `docker`, and the overlay `rw` and `work` | The original system file is still on the switch. All changes to `/etc` and `/var/lib` are in `rw` |
| The initramfs takes the directory from `loop=` on the kernel command line, creates `rw` and `work` if they are missing, and bind-mounts that directory's `docker` and `boot` | A second directory with an empty overlay and its own GRUB entry boots as a separate system |
| `grub.cfg` boots `next_entry` once and clears it before it starts the kernel. Otherwise it boots `saved_entry` | A trial boot needs no change of the default. A power cycle during the trial returns to the old system |
| `docker` is unpacked from the installer and then used for writing. The archive is not kept | The container images are there, but there is no pristine copy of the directory |
| `rc.local` finds its first-boot marker in `/host/image-<build_version>/platform/firsttime`. The version comes from `sonic_version.yml`, not from `loop=` | In a slot with another name, it looks into the directory of the **old** system. See [First boot](#first-boot-in-the-slot) |
| `/host` is shared by all images | The journals of the operator, `/host/warmboot` and `/host/old_config` are visible in the slot too |
| `sonic-installer install` removes all images except the running one and the new one | An unconfirmed slot does not survive an installation, and neither does the old system after the confirmation |

`sonic-installer install` with the same version is no alternative: it does nothing if that version is running.

## The method

```text
 check ──> prepare ──> try ──> (boot into the slot) ──> confirm ──> provisioning script
             │          │              │
             └─ abort ──┘              └─ no confirmation, or a crash ──> old system
```

Up to and including `try`, the old system stays the default, and its files and journals are not changed.

### 1. `check`

Reads only. It refuses, and names what it found and what to do, unless:

- the boot loader is GRUB with the `next_entry` logic above, Secure Boot is off, and `docker_inram` is off;
- the running image is one the operator has a host profile for (`config/agent/profiles`, by the digest of `sonic_version.yml`);
- `fs.squashfs`, `boot` and `platform` are complete;
- `/host` has room for the slot plus a reserve;
- `/host/old_config`, `/host/minigraph.xml` and `/host/migration` do not exist, because the first boot would import configuration from them, and no warm or fast boot is pending;
- no transaction of the operator is in flight and no journal reports an unfinished recovery;
- no other slot is prepared.

It also lists what the reinstall would lose: files in the overlay that differ from the image and that the tool does not carry over.

### 2. `prepare`

Builds the slot. The running system goes on working.

1. **Create the directory** `/host/image-<version>-<suffix>`. The name starts with `image-` so that `sonic-installer` recognizes the slot when it runs.
2. **Add the read-only parts.** `fs.squashfs` can be a hard link. `boot` and `platform` are copied, because SONiC writes to them.
3. **Build a clean `docker` directory.** Copying the live one would take over containers and a state that changes during the copy. Proposed: export the images that the SONiC services use, and load them through a second, temporary Docker daemon with the slot's directory as `--data-root`. Record their image IDs and compare them with the running system. Open: whether this works on the Docker version of the image, and how long it takes on a slow switch.
4. **Stage the settings** in the slot's `rw`. See [What the slot carries over](#what-the-slot-carries-over).
5. **Install the trial guard** in the slot: a unit that starts early and reboots the switch at a deadline. See [Trial guard](#trial-guard).
6. **Add the GRUB entry** after the last SONiC entry and before ONIE. `sonic-installer` counts entries by position, so the existing ones must keep their numbers. The entry is a copy of the running one with the paths of the slot and `panic=<seconds>`. Write the file next to the old one, check it with `grub-script-check`, and replace it in one step. Keep the old file.

`abort` removes the entry and the directory. Both commands can be repeated after an interruption.

### 3. `try`

Checks everything again, sets `next_entry` to the slot, and reboots. It needs an explicit confirmation that names the switch, because this is where the outage starts.

### 4. The trial

The slot starts with the staged configuration. **No agent, watchdog or supervisor runs in it**: their files were in the old overlay. So nothing reads or writes the old journals on `/host`.

The operator logs in and checks the version, the management address, the ports and the containers. `status` prints this together with the time that is left.

### 5. `confirm`

Runs in the slot, over a new SSH session. The order matters, so that a crash between two steps leaves a state that can be completed by running it again:

1. Record the intent on `/host`, and sync.
2. Make the slot the default (`saved_entry`), and sync.
3. Stop the trial guard.
4. Disable the operator's units in the overlay of the old system. If someone starts it by hand later, its agent must not run without its journals.
5. Move the journals and the other state of the operator (`/host/sonic-operator-*`) into one archive directory. Nothing is deleted.
6. Record that it is done.

Until step 2 the switch still returns to the old system by itself. After it, going back is a manual step.

### 6. Provision

The operator opens the provisioning window and runs the generated ZTP script by hand, as [Provisioning](../usage/provisioning.md) describes. Because the slot has a saved `config_db.json`, the script treats it as a configured switch: it saves the hostname, the breakouts and the FRR mode in one write, then installs and starts the switchlet. It refuses an FRR mode if the configuration contains routing, so the staged one must not.

The window is opened after the confirmation on purpose. Enrolling for a new `provisioningGeneration` revokes the old switchlet's access, and a trial that fails must not have done that.

Removing the old system is a separate command, for later. `sonic-installer remove` matches GRUB entries by the start of their name, so with two entries that share a prefix it can take the wrong one. The tool must remove the entry by its exact name.

## Details

### What the slot carries over

Everything not on this list is lost, as with an installation through ONIE.

| Item | Why |
| --- | --- |
| A minimal `config_db.json`: device metadata, the default ports of the HwSKU, the management address and route | Without it, an image without ZTP makes itself a factory configuration. That can contain sample routing, and has no management address where the network has no DHCP |
| SSH host keys | The operator can tell that it is the same switch |
| `authorized_keys` and the password hash of the admin user | A clean image has SONiC's well-known default password. The slot must never be reachable with it |
| Platform files that the operator lists explicitly | Some sites change files of a HwSKU, for example to use more ports. The tool copies only what is named, with its digest |

It never carries over the old `config_db.json`, FRR configuration, credentials or journals of the operator, or units.

`prepare` generates the configuration from the hardware description of the image, not from SONiC's presets: some contain sample routing. The staged files contain secrets, so the slot and the archive are readable by root only, and the tool never prints the contents.

### First boot in the slot

SONiC's first boot installs the platform package, then removes its marker. In a slot it would look for the marker in the old system's directory. Creating the marker there is not acceptable: after a failed trial, the old system would run its first boot again.

Proposed: a unit in the slot that runs before `rc.local` and bind-mounts the slot's directory over `/host/image-<build_version>`. `rc.local` then finds the marker, the packages and `sonic-config` of the slot, and the directory of the old system stays as it is on disk. `confirm` must reach the old overlay despite this mount, for example through a second mount of the partition. To be shown: the order against `rc.local`, and what else uses this path.

The mount is needed on every boot of the slot, not only on the first one.

### Trial guard

| Failure | What returns the switch |
| --- | --- |
| Slot boots but is not reachable or not right | The guard reboots at the deadline |
| Kernel panic, or the initramfs cannot mount the slot | `panic=<seconds>` on the kernel command line |
| Hang before the guard runs | A hardware watchdog if the platform has one that can stay armed across the reboot. Otherwise **a power cycle by hand** |
| Loss of power | `next_entry` is already cleared, GRUB starts the old system |

The deadline has to include the first boot on slow hardware; the default comes from measurements. It counts from the boot with a monotonic clock, because the wall clock can jump. The guard needs neither the network nor a container.

The third row is the remaining risk. The tool says so before `try`. Someone who can switch the power must be reachable, and a switch that carries the management access of others is not a candidate without a console.

### Safety rules

How the three rules in [AGENTS.md](../../AGENTS.md) apply:

1. **No foreign configuration is lost.** A reinstall loses all configuration, by definition. `check` lists it, `try` asks for confirmation, and the old system stays on disk until it is removed separately.
2. **No unconfirmed change is saved.** The default boot entry changes only in `confirm`.
3. **A rollback always finishes, or stops with a clear report.** Before the confirmation, going back is a reboot and repairs nothing. The exception is a hang that no watchdog ends.

The migration guide forbids deleting journals by hand on a switch that was not reinstalled, because its configuration would then belong to nobody. Here the journals are put away only while the slot runs, and its CONFIG_DB comes from the staged file. The switchlet's own check for push records (`PushDeliveryState`) is not changed and stays the last barrier.

### Push-managed switches

The release that removes push delivery cannot configure such a switch, and refuses to go back to push. The move therefore has to happen while the [release before it](../installation/remove-push.md) runs. That release needs no change for this method, because the tool does not depend on the manager.

`kubectl sonic reprovision finalizers --yes` asks for the confirmation that SONiC was installed through ONIE. If the method is accepted, that text and the migration guide name both ways.

## Alternatives

| Alternative | Why not |
| --- | --- |
| Start ONIE from SONiC with `onie_mode=install` | Works over SSH, but needs the installer and a way for ONIE to find it, and erases the old system before the new one has shown that it works |
| `sonic-installer install` with another version | Needs an installer, carries the old configuration over, and keeps the journals |
| `config reload` with a minimal configuration, and delete the journals | Leaves everything else in the overlay, and there is no old system to return to |
| Empty the overlay of the running image | No way back |
| Move the journals before the trial | After a power cycle the old agent would start without its journals. This is why they stay until `confirm` |

## Work packages

Each is a pull request of its own. 1 decides whether the rest is worth building.

1. **Spike in the lab.** By hand on a SONiC-VS VM: build a slot, boot it once, return by deadline, power cycle and panic, then confirm. First check that the VM boots through the same GRUB and `loop=` layout. Answers the open points on Docker, `rc.local` and the bind mount.
2. **`check`.** Read-only, and useful alone: it tells which switches qualify. Tested against directory fixtures.
3. **`prepare` and `abort`**, with a test that interrupts them after every step.
4. **Trial guard, `try` and `status`.**
5. **`confirm` and the removal of the old system**, with the same kind of interruption test.
6. **Lab scenario** in `test/vlab`: from a switch with old journals to a converged switchlet, plus a trial that is not confirmed.
7. **One bench switch, with console access**, including a forced failure. Only then the user documentation and the changed wording in the migration guide.

Proposed form: a static Go binary, for example `cmd/slot-reinstall`, that the operator copies to the switch and runs as root. It shares only the host profiles and path constants with the agent.

**Done when** a bench switch with old journals converges as a switchlet over SSH only, an unconfirmed trial returns it to an unchanged old system, and every manual step is documented.

## Open questions

1. Does loading the images through a second Docker daemon work, or does the slot need a short stop of Docker and a cleaned copy?
2. Which hardware watchdogs stay armed across a reboot, and does SONiC disarm them at start?
3. Is a bind mount over `/host/image-<build_version>` enough for all of SONiC, including `sonic-installer`, `sonic-package-manager` and the kernel dump?
4. Should the cluster be able to start this later, for example as a `SwitchCommand`? The first version leaves it out.
5. Should the method also serve breakout changes on a running switchlet switch until #158 is solved? It costs one outage, or two if the trial fails, and no trip to the switch.
