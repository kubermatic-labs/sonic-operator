# Virtual lab (VLAB)

The virtual lab runs the operator from this checkout against SONiC-VS switches
and checks it with a set of scenarios. The switches are the CLOS lab in
[`test/emulation/clos`](../emulation/clos): SONiC virtual machines on
[Clabernetes](https://containerlab.dev/manual/clabernetes/) in the kind cluster
`clos-lab-kind`. VLAB does not deploy anything itself; it drives that lab's
scripts and adds the manager, the scenarios and artifact collection on top.

The GitHub Actions workflow [`vlab.yml`](../../.github/workflows/vlab.yml) runs
it on pull requests, every night and on demand.

The lab runs with one of two deliveries, `VLAB_DELIVERY`:

- `switchlet`: every switch runs the switchlet that its generated ZTP script
  installed, and the manager has no flag of push delivery. This is the lab that
  stays.
- `push` (the default until push delivery is removed): the manager dials an
  agent container on every switch.

## Layout

| File | Purpose |
| --- | --- |
| `lib.sh` | Settings (overridable from the environment) and helpers |
| `up.sh` | Brings up the lab with `deploy.sh`, installs the CRDs and starts the manager. With push delivery it makes sure the agents use this checkout's lab CA; with switchlet delivery it enrolls every switch |
| `run.sh` | Runs scenarios and prints a summary |
| `selftest.sh` | Tests `run.sh`, `vlab::sync_saved_config`, the helpers of `switchlet.sh`, the cleanup of `042` and the switch-side scripts of `085` (restore, IPv6 replay) against stubs, without a lab; about two minutes |
| `switchlet.sh` | Helpers of the scenarios that talk to an agent or a switchlet on a switch |
| `collect.sh` | Collects logs and object state into `$VLAB_WORK_DIR/artifacts` |
| `down.sh` | Stops the manager and tears the lab down with `destroy.sh` |
| `scenarios/NNN-name.sh` | One scenario per file, run in name order |

### What `up.sh` does

1. Runs `test/emulation/clos/deploy.sh`. On a fresh host that creates the kind
   cluster, builds the SONiC image (cached in `~/.cache/sonic-operator-lab`),
   installs Clabernetes and kube-vip, deploys the topology, starts the agent
   built from this checkout on every switch with mutual TLS on port 57400
   (`redeploy_agent.sh`, write-enabled by default), and creates one `Switch`
   per switch. Against a lab that is already up it only does what is missing.
2. Checks over TLS that every agent presents a certificate from
   `test/emulation/clos/.lab-tls/ca.crt`. If one does not (for example the lab
   was deployed from another checkout), it runs `redeploy_agent.sh`.
3. Installs the CRDs of this checkout (`make install`) and labels the lab's
   `Switch` objects `vlab.sonic.k8c.io/lab=clos`.
4. Builds the manager (`go build ./cmd`) and starts it on the host
   with the lab's client certificate (`SONIC_AGENT_TLS_*`). It runs on the
   host because the switches' load-balancer addresses are on the kind Docker
   network, which the host reaches directly. The manager runs with its
   defaults (observe-only); pass extra flags in `VLAB_MANAGER_ARGS`.

With `VLAB_DELIVERY=switchlet`, no agent container and no lab TLS material is
created (step 2 and the agents of step 1 are left out), and `up.sh` sets up
enrollment as described below. Once the manager runs, it brings one switch
after the other to the switchlet, as `095` checks it in detail: a provisioning
window, the generated ZTP script, which installs the switchlet and the rollback
watchdog, and enrollment. That adds about a minute per switch. The switch the
switchlet scenarios use is last, because all switches reach the provisioning
server from one address and only the last one keeps `spec.ztp`. Running `up.sh`
again leaves enrolled switches as they are; to test a changed switchlet, tear
the lab down first. A lab cannot change its delivery either.

A from-scratch `up.sh` takes about 10 to 15 minutes with the SONiC image
already downloaded. Running `up.sh` again against a running lab restarts the
manager with a fresh build.

## Running locally

Needs Linux with KVM (`/dev/kvm`), Docker, kind, kubectl, sshpass, openssl,
jq, curl, make and Go, and passwordless `sudo` for `docker` (the lab runs
clabverter through `sudo docker run`). Every switch takes 4 GB of RAM and 2
vCPUs; plan for about 25 GB of free disk for the first deployment.

```bash
export VLAB_DELIVERY=switchlet            # the same for every command
make vlab-up
make vlab-test                            # all scenarios
make vlab-test VLAB_SCENARIOS=convergence
make vlab-collect
make vlab-down
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `VLAB_TOPOLOGY` | `clos.clab.yml` | Topology in `test/emulation/clos`. `clos-small.clab.yml` runs one spine and one leaf |
| `VLAB_DELIVERY` | `push` | `switchlet` or `push`, see above. `switchlet` implies `VLAB_ENROLLMENT=1` and `VLAB_ZTP_INSTALL=1`, and refuses the manager flags of push delivery |
| `VLAB_WORK_DIR` | `$TMPDIR/sonic-vlab` or `/tmp/sonic-vlab` | Manager binary, kubeconfig and log, artifacts |
| `VLAB_MANAGER_ARGS` | empty; with `VLAB_DELIVERY=switchlet` `--observe-only=false --enable-switchconfig-compiler --switchconfig-staged-rollout` | Extra manager flags |
| `VLAB_CONVERGE_TIMEOUT` | `600` | Seconds a scenario waits for a switch to converge |
| `VLAB_SCENARIO_TIMEOUT` | `1800` | Seconds `run.sh` gives each scenario. A scenario that needs longer says so with a line `# vlab-scenario-timeout: SECONDS` (`080` asks for 2700, `082` for 3000). A scenario that times out gets `SIGTERM` and runs its cleanup, with its diagnostics, as for any other failure |
| `VLAB_SCENARIO_KILL_AFTER` | `600` | Seconds a timed-out scenario has for its cleanup before `run.sh` kills it. A scenario whose cleanup needs longer says so with a line `# vlab-scenario-kill-after: SECONDS` (`042` asks for 1200, `082` for 900, `085` for 1800) |
| `VLAB_RUN_DEADLINE` | empty | Seconds since the epoch. `run.sh` starts a scenario only if its timeout and kill grace (and its report after a kill) fit before then; otherwise the scenario is not started and counts as failed. A timeout is never shortened. The workflow sets it to its `timeout-minutes` minus 15 minutes |
| `VLAB_TXN_DIRS` | the transaction journal directories of the lab agents, the installed switchlet and `082` | Directories (separated by spaces) whose journal a scenario checks and locks on a switch before it saves the running configuration. Set it if the agents keep their transaction journal elsewhere |
| `VLAB_TXN_SETTLE_WAIT` | `180` | Seconds such a save waits for a SwitchConfig transaction in flight to be confirmed or rolled back. If it stays in flight, nothing is saved and the scenario fails with the reason |
| `VLAB_ENROLLMENT` | empty | `1` sets up switch enrollment for `050` to `070` (see below) |
| `VLAB_CERT_LIFETIME` | `10m` | Lifetime of enrolled switch certificates with `VLAB_ENROLLMENT=1` |
| `VLAB_PROVISIONING_PORT` | `18090` | Port of the provisioning server with `VLAB_ENROLLMENT=1` |
| `VLAB_ZTP_INSTALL` | empty | `1`, with `VLAB_ENROLLMENT=1`, makes the generated ZTP script install the switchlet and the rollback watchdog, for `VLAB_DELIVERY=switchlet`, `095`, `096`, `097` and `099` (see below) |
| `VLAB_SWITCHLET_UPGRADE` | empty | `1`, with `VLAB_ZTP_INSTALL=1` or `VLAB_DELIVERY=switchlet`, also builds and installs the artifact supervisor, serves two more releases of the switchlet and starts the manager with `--allow-switchlet-upgrades`, for `099` |
| `VLAB_ARTIFACT_PORT` | `18091` | Port on which `up.sh` serves the binaries with `VLAB_ZTP_INSTALL=1` |

The lab cluster is `clos-lab-kind`; `up.sh` and `down.sh` switch the current
kubectl context to it, because the lab scripts use the current context.
`down.sh` deletes the cluster, the local image registry and the lab TLS
material; the SONiC image cache stays.

### Switch enrollment (`VLAB_ENROLLMENT=1`)

The switchlet scenarios need the cluster side of enrollment, which the
manager refuses to run with the cluster-admin kubeconfig. With
`VLAB_ENROLLMENT=1` (which `VLAB_DELIVERY=switchlet` implies), `up.sh` also:

1. applies the RBAC, namespaces and admission policies of `config/default`,
   `config/switchconfig`, `config/enrollment` and `config/switch-access`,
   without their Deployments;
2. writes kubeconfigs with bound tokens of the ServiceAccounts
   `sonic-operator-controller-manager` and `sonic-operator-csr-approver` into
   `VLAB_WORK_DIR` (private files, never collected as artifacts);
3. starts the CSR approver (`--enable-csr-approver`) on the host under its
   ServiceAccount, log in `approver.log`;
4. starts the manager under its ServiceAccount, with `--enable-enrollment`,
   `--ztp-mode=generated`, the provisioning server on the kind network's
   gateway address (which the switches reach),
   `--enrollment-apiserver-url` set to the kind control plane's address on
   that network, `--enrollment-certificate-lifetime=${VLAB_CERT_LIFETIME}` and
   `--enable-switchlet-delivery`. Every other scenario then runs against the
   manager with the RBAC it ships with.

With `VLAB_DELIVERY=switchlet` every switch is an installed switchlet before the
first scenario. `049`, `050`, `059`, `095`, `096` and `099` take the leaf's
switchlet, watchdog, credentials and journals away, as a reinstallation does,
and the ZTP script installs them again. A scenario that needs other flags
restarts the switchlet with a systemd drop-in and removes it at the end. The
lab's SONiC image has no host profile, so the ZTP script reports that management
and system settings are refused; `057` installs a profile and adds `host` to the
write ceiling for its own run.

With `VLAB_DELIVERY=push`, the scenarios (helpers in `switchlet.sh`) emulate
first boot: the leaf runs its generated ZTP script, fetched from the provisioning server,
and its agent container is restarted with `--switchlet` and a lab serial
number. The leaf is not reinstalled and SONiC's own ZTP service is not used:
its configuration stays, and only the agent's journals and ownership record are
emptied, because a switchlet refuses a switch with records of push delivery.
`050` leaves the leaf delivered by its switchlet, `060` and `065` keep it so, and
`070` hands it back to push delivery. `050` and `060` do not hand the leaf
back, not even when they fail: run `070` after them (`060` and `070` enroll
the leaf first if needed), or the lab stays with a switchlet leaf, whose
agent then serves no push delivery. To hand it back, run `070`, or
`up.sh` again on a new lab. `070` proves the hand-back: it adds and removes
a VRF by push and checks both in CONFIG_DB.

With `VLAB_ZTP_INSTALL=1` as well, `up.sh` builds the switchlet and the
rollback watchdog, serves them on the kind network's gateway address and
starts the manager with their URLs and digests, so that the generated ZTP
script installs both.

With `VLAB_DELIVERY=push` and `VLAB_ZTP_INSTALL=1` only `095`, `096`, `097` and
`099` run; the other switchlet scenarios are skipped. None hands the leaf back,
so run each of them alone and tear the lab down afterwards. `095` and `097`
passed this way in a local lab with the `clos-small` topology, on `main` at
`df4f356` (December 2026): `095` in 75 seconds and `097` in 152 seconds, after
about 11 minutes for `up.sh` with the SONiC image already downloaded.

```sh
export VLAB_TOPOLOGY=clos-small.clab.yml VLAB_ENROLLMENT=1 VLAB_ZTP_INSTALL=1
export VLAB_MANAGER_ARGS="--observe-only=false --allow-network-config --enable-switchconfig-compiler"
test/vlab/up.sh && test/vlab/run.sh 095-ztp-install; test/vlab/down.sh
test/vlab/up.sh && test/vlab/run.sh 096-first-boot; test/vlab/down.sh
test/vlab/up.sh && test/vlab/run.sh 097-reprovision; test/vlab/down.sh
export VLAB_SWITCHLET_UPGRADE=1
test/vlab/up.sh && test/vlab/run.sh 099-switchlet-upgrade; test/vlab/down.sh
```

In a lab with `VLAB_DELIVERY=switchlet`, `049`, `095` and `096` run with all the
others. `099` needs one more setting, for `up.sh` and `run.sh`: the switches then
get the artifact supervisor too, and the leaf stays on the upgraded build.

```sh
export VLAB_TOPOLOGY=clos-small.clab.yml VLAB_DELIVERY=switchlet VLAB_SWITCHLET_UPGRADE=1
test/vlab/up.sh && test/vlab/run.sh 099-switchlet-upgrade; test/vlab/down.sh
```

## Scenarios

A scenario is an executable Bash script in `scenarios/` named
`NNN-short-name.sh`. It sources `../lib.sh` and exits with:

- `0` when it passes,
- `77` when it is skipped (call `vlab::skip "reason"`),
- `78` (`VLAB_UNCLEAN_CODE`) when it failed and its cleanup left the lab
  unclean, for example backups kept or an agent stopped,
- anything else when it fails.

A scenario that cannot put the lab back writes a cleanup report to
`artifacts/scenarios/NAME-cleanup.log` (`NAME` without the number), with one
line per thing it left that contains `LEFT ON ` and names the manual step,
and exits `78`. `run.sh` treats either one, the exit code or a `LEFT ON `
line, as a lab left unclean: it prints the report and starts no further
scenario; those count as failed ("not started: NAME left the lab
unclean").

`run.sh` runs each scenario with a timeout, stores its output under
`artifacts/scenarios/`, and fails if any scenario failed. `vlab::ssh` sends
keepalives (`ServerAliveInterval=15`, `ServerAliveCountMax=4`), so an ssh
session to a hung switch ends after about a minute instead of holding up the
scenario's cleanup. Scenarios run
against the same lab in order, so each one must leave the lab converged for
the next. After a scenario ends, `run.sh` kills any local process it left
running.

A scenario saves a switch's running configuration only with
`vlab::sync_saved_config`, never with `config save` directly: it holds the
transaction journal's lock across the check and the save, so an unconfirmed
SwitchConfig change never reaches `config_db.json`.

A scenario that times out gets `SIGTERM` and runs its cleanup. If the cleanup
does not finish within the kill grace, `run.sh` kills the scenario. The lab's
state is then unknown, so the remaining scenarios are not started and count
as failed. On Ctrl-C the running scenario gets `SIGINT` and runs its cleanup;
`run.sh` then starts no further scenario and prints the summary. A scenario that writes a cleanup report to
`artifacts/scenarios/NAME-cleanup.log` as it goes (`042`, `082`, `085`, `090`) has that
report printed: its last line names the step that did not finish, and its
`LEFT ON` lines name the manual steps.

What a killed scenario started on a switch can still run there. A scenario
with such a step says `# vlab-scenario-after-kill: SECONDS` in its header
(`085` asks for 480). After a kill, `run.sh` runs it once more, for at most
that long, with `VLAB_SCENARIO_KILLED=1`. It then changes nothing: it reads the
switch and adds what is left to its cleanup report, in `LEFT ON` lines.

### Manual cleanup after a killed scenario

If a killed scenario wrote no cleanup report, or its report ends in the middle
of a step:

1. Read the scenario's header and its log in `artifacts/scenarios/` for what
   it changes, and how far it got.
2. Delete the Kubernetes objects it created; they carry its name or a
   `vlab.sonic.k8c.io/scenario` label. Wait until their finalizers are gone
   and every `SwitchConfig` has `status.appliedGeneration` equal to
   `metadata.generation`.
3. If it restarted an agent with other flags, redeploy the agent with
   `test/emulation/clos/redeploy_agent.sh`.
4. If it kept backups on a switch (`/root/vlab-*`), restore from them as the
   scenario's header describes. For `085`, follow the `LEFT ON` lines of
   `frr-migration-cleanup.log`: they are read from the switch after the kill.
   If one says that a restore still runs, first wait on that switch until
   `pgrep -af 'vlab-[0]85'` prints nothing: the restore ignores the end of
   its ssh session and finishes on its own. `/root/vlab-085-progress` holds
   the steps it reached and ends with its exit code.
5. When in doubt, tear the lab down with `down.sh` and bring it up again.

### Scenarios and deliveries

What each scenario does with `VLAB_DELIVERY=switchlet`. With `push` all of them
run, `095`, `096`, `097` and `099` as described above.

| Scenario | With `VLAB_DELIVERY=switchlet` |
| --- | --- |
| `010`, `052`, `058`, `060`, `065` | Run; nothing differs |
| `020`, `030` | Run. The cut is of the path to kube-apiserver, which the switchlet confirms a generation through; `030` kills the installed service |
| `040` | Runs. A refusal by the write ceiling is reported on the `SwitchConfig` only |
| `042` | Runs. `Ready` of the `SwitchVLAN` comes from the `SwitchConfig`, not from reading the switch |
| `045` | Runs. The diff is of a switchlet without `--switchlet-commands` |
| `048` | Runs without the checks of the agent image: the switchlet is a program on the switch |
| `049` | Runs on a leaf whose switchlet is taken away first: the ZTP script breaks out no port on a switch whose switchlet ran. The run that breaks out the port also installs the switchlet, which must enroll, apply its `SwitchConfig` and keep the new ports. The leaf is enrolled again without the breakout at the end |
| `050`, `095` | Run on a leaf whose switchlet is taken away first |
| `059` | Runs. The installed service is stopped instead of the agent container, and has the container access already |
| `096` | Runs on a leaf whose switchlet is taken away first, and leaves the leaf enrolled. With an image that contains sonic-ztp the leaf loses its fabric configuration: run it alone then |
| `099` | Skipped unless `up.sh` ran with `VLAB_SWITCHLET_UPGRADE=1` |
| `055`, `057` | Run; the flags come from a systemd drop-in |
| `070` | Runs, and does not hand the leaf back to push delivery |
| `090` | Runs |
| `044`, `046` | Skipped: `057` proves the same. `ManagementAddressChange` of `046` protects the address the manager dials and has no meaning for a switchlet |
| `047`, `085` | Skipped: breakout and the FRR migration are delivered by push only. They go away with it. `049` covers a breakout by the ZTP script; no other scenario covers one from the cluster, or an FRR mode change |
| `080` | Skipped: it upgrades an agent that the manager dials. `099` covers the upgrade of a switchlet with its rollback; no other scenario covers a staged artifact rollout |
| `082` | Skipped for the same reason. `095` covers the installation, and `020` and `030` the rollback by the installed agent and by the installed watchdog |
| `097` | Skipped: it moves a push-delivered switch to the switchlet |

### What the scenarios check

| Scenario | Status |
| --- | --- |
| `010-convergence` | Every lab `Switch` reports firmware, MAC, SKU and ports, matching what the switch reports over SSH, its interfaces are adopted as `SwitchInterface` objects, and it stays that way through a requeue period with the manager reaching every agent. For a switch delivered by its switchlet, the operational state and LLDP neighbor of every port must match the switch too. Extended to `SwitchConfig` in migration step 1 |
| `020-mgmt-route-cut-rollback` | A SwitchConfig generation that routes the replies to the lab host out of a front-panel port is rolled back by the agent's transaction engine within the deadline, reported in `status.failedGeneration` and not attempted again. Needs the agent with `-switchconfig-transactions -transaction-journal-dir /var/lib/sonic-operator-txn` (in `AGENT_ARGS`), the rollback watchdog (`test/emulation/clos/install_watchdog.sh`; the agent refuses to apply without it) and the manager with SwitchConfig delivery and network writes; skipped otherwise |
| `030-rollback-agent-killed` | The same management-path cut as `020`, but the agent container is killed (from a loop on the switch) as soon as it has applied and verified the generation. The independent rollback watchdog restores the switch within the deadline without the agent, the saved configuration stays unchanged, and once the agent is back the generation is reported in `status.failedGeneration` and not retried. Needs what `020` needs and the watchdog installed with `test/emulation/clos/install_watchdog.sh`; skipped otherwise. With the watchdog installed, the agent must also run with `-host-journal-dir /var/lib/sonic-operator-host-journal` (in `AGENT_ARGS`), or it does not start again after the kill |
| `040-brownfield-adoption` | Seeds foreign CONFIG_DB keys and a foreign field on a VRF, then adopts that VRF, creates a VRF and an address on a port that already has the lab's interface configuration, adds a second address (the network engine writes additively, so a change cannot remove an owned address) and deletes all three: created keys go, the adopted keys keep their foreign fields, and every other key stays exactly as before. Wiping the agent's ownership record gives `OwnershipUnknown` on `Configured` and no deletes; with the record back the dropped VRF is deleted, and the annotation `sonic.k8c.io/confirm-ownership` rebuilds a lost record. Restarting the agent with `-write-ceiling=observe-only` refuses and reports a generation with owned keys. Needs the agent with `-switchconfig-transactions` and `-switchconfig-ownership-file` and the manager with `--switchconfig-ownership` (see the scenario header); skipped otherwise |
| `042-vlan-delivery` | A `SwitchVLAN` with `reconcilePolicy: Owned` adopts a VLAN with a foreign member, adds a port, replaces it by another, and the freed port moves to a second VLAN; the foreign member stays. With `vlanmgrd` halted a removal does not take effect, and the generation is rolled back, reported in `status.failedGeneration` and not saved. Deleting the `SwitchVLAN`s keeps the VLANs. The lab addresses of three ports without a link are removed for the scenario and restored. At the end, also on failure, the `SwitchVLAN`s are deleted; once a generation without their VLANs is applied, the VLANs are removed, the addresses put back and the configuration saved, and the VLANs and routed ports in CONFIG_DB and `config_db.json` and the agent's VLAN records are compared with those from before the scenario. Anything left is a `LEFT ON` line in `vlan-delivery-cleanup.log` and the scenario exits `78`, because `050` to `070` cannot run on such a switch. Needs what `040` needs; skipped otherwise |
| `044-port-adoption` | A `SwitchInterface` with `managementPolicy: Manage` adopts the MTU of a port without a link through a SwitchConfig generation; the port row stays as it is. An MTU that differs from the configured one is refused: the generation is rolled back, reported in `status.failedGeneration` and not saved, and the next correct one is applied. Needs what `040` needs; skipped otherwise |
| `045-kubectl-sonic` | `kubectl sonic status` lists every lab switch with the state, delivery, SwitchConfig generation and applied generation the objects hold, and `kubectl sonic status SWITCH` shows `Configured` True. `kubectl sonic diff` of a push-delivered switch writes only its `SwitchCommand` (owned by the `Switch`) and reports that the switch did not answer; diff against a switchlet needs `050`. Needs the manager with `--enable-switchconfig-compiler --deliver-switchconfig`; skipped otherwise |
| `046-management-system` | A `SwitchManagement` whose addresses drop the switch's agent address is refused before anything is sent (`ManagementAddressChange`). A `SwitchSystem` with an NTP server is delivered as an entry of the switch's SwitchConfig generation and applied inside the agent's transaction engine; the lab's SONiC-VS switches have no qualified host profile and the agent runs in its distroless image, so the agent refuses it and the generation is rolled back, reported in `status.failedGeneration`, and neither CONFIG_DB nor the saved configuration changes (on a switch that can apply it, the NTP server is checked in CONFIG_DB and the saved configuration instead). Deleting the object gives a generation that applies. The scenario sets the Switch's `spec.macAddress` (a placeholder in the lab) to the MAC address in its status for the host kinds, and puts the placeholder back. Restarts the agent with `host` added to its write ceiling and with its own flags at the end, as `040` does. Needs what `040` needs and the manager with `--allow-host-config`; skipped otherwise |
| `047-port-breakout` | A `SwitchPortBreakout` in `Observe` policy on a lab port is reported as not observable from the published agent image, with a message that names `python3`, and neither the port layout in CONFIG_DB nor the saved configuration changes. The lab's SONiC-VS platform has no `platform.json` and no `BREAKOUT_CFG`, so no breakout can be changed or rolled back in the lab (see `docs/usage/breakout.md`). Skipped when the agent image contains `python3` |
| `048-image-kinds` | The agent runs the published image (no `sh`, `ip`, `docker`, `python3` or `systemctl`) without SONiC container access and says so in its log. A `SwitchPortChannel` with a lab port as member and a `SwitchL3Interface` on a loopback are applied through one SwitchConfig generation; both kinds must be verified in effect, from Redis (`STATE_DB` `LAG_TABLE` of `tlm_teamd`) and netlink, or the generation would roll back. Deleting both objects deletes what they created; the lab's interface configuration of the port is restored. A `SwitchStaticRoute`, whose checks need the `bgp` container, is then refused before anything is written: its generation fails and is not applied, `STATIC_ROUTE` never gets the route and `config_db.json` is unchanged (#159). MLAG and EVPN (FRR in unified mode and container access) are not covered: no lab topology can host an MLAG pair, because the stock 202511 image has no `iccpd` container, so the agent's MLAG check never passes. Needs what `040` needs; skipped otherwise |
| `049-ztp-breakout` | The generated ZTP script breaks out a port of a lab leaf (`spec.baseConfiguration.breakouts`), with lab platform files as in `047`. While the port has an IP it refuses, names the row and changes nothing. Without the IP it splits the port; CONFIG_DB and `config_db.json` hold the ports SONiC computes for the mode. If SONiC-VS creates no host interface for a new port, nothing may be saved until swss was restarted and the script ran again. A second run changes nothing. With `VLAB_DELIVERY=switchlet` that run happens with the switchlet enrolled and its `SwitchConfig` applied. The port is merged and restored at the end; what cannot be cleaned up is a `LEFT ON` line in `ztp-breakout-cleanup.log` and exit `78`. Needs `VLAB_ENROLLMENT=1`; skipped otherwise. Not run in the lab yet |
| `050-enrollment` | A lab leaf with no key, no bootstrap and emptied agent journals (as after a reinstall) gets a provisioning window, runs its generated ZTP script and starts its agent as switchlet. It redeems the join token, the CSR approver approves the request and writes the switch's RBAC, and the switchlet applies a SwitchConfig generation with a VRF: Applied and Persisted, in CONFIG_DB and `config_db.json`, and `kubectl sonic status` shows the switchlet connected and the generation applied. The switch's certificate reads its own SwitchConfig and not another switch's; the join token gets 401 from kube-apiserver and 409 with `EnrollmentConflict` on a second redemption; neither the token nor a private key shows in the logs or events. Leaves the leaf delivered by its switchlet |
| `052-switchlet-convergence` | What `010` checks, with switchlet delivery, on the switchlet leaf from `050`. The leaf's `SwitchInterface` objects that carry no declaration are deleted and must be created again from the facts the switchlet reports in its `SwitchConfig`, without the manager dialing the switch. Then `010` runs on all switches. Needs `VLAB_ENROLLMENT=1`; skipped otherwise |
| `055-switchlet-show` | The switchlet leaf from `050` is restarted with `--switchlet-commands` and SONiC container access (the Docker socket). `kubectl sonic show SWITCH bgp-summary` and `ip-route` return FRR's JSON from `vtysh` in the `bgp` container, run through the Docker Engine API: the published agent image has no docker CLI. The switchlet is then restarted as `050` left it. Needs `VLAB_ENROLLMENT=1`; skipped otherwise, and when the agent image has a docker CLI |
| `057-switchlet-port-system` | What `044` and `046` check for push delivery, on the switchlet leaf from `050`; the `Applied` conditions of the `SwitchInterface` and the `SwitchSystem` must agree with the `SwitchConfig`. A `SwitchInterface` adopts the MTU of a port without a link; another MTU is rolled back, reported in `status.failedGeneration` and not saved. A `SwitchSystem` sets an NTP server, checked in CONFIG_DB, `chrony.conf`, chronyd and the saved configuration. A generation that changes the server and cuts the switch's path to kube-apiserver cannot be confirmed by the switchlet's status write and is rolled back, and the switchlet reconnects. A management change cannot be applied in the lab (`/etc/sonic` is read-only for the agent). The switchlet runs with `host` in its write ceiling and an empty host journal meanwhile, and is restarted as `050` left it. Needs `VLAB_ENROLLMENT=1`, the manager with `--allow-host-config` and the agent with `-host-journal-dir` and `-host-unit-dir`; skipped otherwise |
| `058-switchlet-vlan-ownership` | What the switchlet removes from VLANs, on the switchlet leaf from `050`, with two `SwitchVLAN`s in `reconcilePolicy: Owned` and `deletionPolicy: Delete`. The untagged VLAN of a port moves to the other VLAN by one change to both, without a rollback. A port channel that is a VLAN member is taken out of the VLAN and deleted, without `DeleteBlocked`. `status.vlans` lists the members of the applied generation, and a member added by hand stays. Deleting the `SwitchVLAN`s deletes both VLANs. The lab addresses of three ports without a link are removed for the scenario and restored; what cannot be cleaned up is a `LEFT ON` line in `switchlet-vlan-ownership-cleanup.log` and exit `78`. Needs `VLAB_ENROLLMENT=1` and the agent with `-switchconfig-ownership-file`; skipped otherwise |
| `059-switchlet-bgp-peer` | A BGP peer that is `Up` in the first generation, on the switchlet leaf from `050` and the first spine. The leaf is put into unified FRR mode without the image's preset BGP (a config reload), as its base configuration would, and the spine gets an address on the shared link and the leaf as neighbor. A `SwitchL3Interface`, a `SwitchBGP` with a prefix and a `SwitchBGPPeer` with `adminState: Up` are compiled while the agent is stopped; then the leaf boots for the first time. The generation applies without a failed one, the peer is enabled in CONFIG_DB and `config_db.json` with its filter and prefix limit in FRR, and the session is established. EVPN peers are not covered. At the end, also on failure, the leaf's configuration from before the scenario is reloaded and it enrolls again; what cannot be cleaned up is a `LEFT ON` line in `switchlet-bgp-peer-cleanup.log` and exit `78`. Needs `VLAB_ENROLLMENT=1`; skipped otherwise. Not run in the lab yet |
| `060-revocation` | Bumping `spec.provisioningGeneration` of the switchlet leaf cuts the old identity's access at once (403 for the switch's own SwitchConfig and Lease, no RBAC grant left). The switchlet logs the refused Lease renewal and the manager reports `SwitchletConnected` False. A generation written after the revocation does not reach the switch, and the other switches still apply new generations by push. ZTP in the new window lets the running switchlet re-enroll as the next identity, which applies the generation it missed |
| `065-switchlet-api-outage` | While the switchlet leaf applies a generation with a VRF, an iptables rule on the leaf cuts it from kube-apiserver, so the generation cannot be confirmed. It is rolled back at the deadline and not saved; the agent logs the attempt as inconclusive and does not latch the generation. Once the rule is removed, the same generation is applied and saved without a change to the `SwitchConfig`. The switch removes the rule by itself after 5 minutes if the scenario is killed; a rule that stays is a `LEFT ON` line in `switchlet-api-outage-cleanup.log` and exit `78`. Needs `VLAB_ENROLLMENT=1`; skipped otherwise |
| `070-certificate-rotation` | With 10-minute certificates the switchlet renews its certificate through its renewal request before the old one expires; the manager reports it connected and the Lease renewed without a gap until a minute after the old certificate expired, and a new generation applies with the new certificate. With `VLAB_DELIVERY=push` it hands the leaf back to push delivery, revokes its switchlet identity and adds and removes a VRF by push, checked in CONFIG_DB |
| `080-upgrade` | On a spine, the docker agent is replaced by the agent built from this checkout running natively from the unit the artifact lifecycle generates. A `SwitchArtifact` (`managementPolicy: Manage`, `AgentRestart`) declares the bootstrap (the supervisor and a baseline policy for the lab's image that accepts the agent builds A and B) and bundle A, which is confirmed. Declaring binary B restarts the agent under the supervisor and is confirmed over a fresh mTLS connection. A bundle with a TLS pair from another CA is installed, never confirmed and rolled back by the supervisor within the five-minute deadline; the switch serves B with the lab certificate again and the controller does not stage the candidate again. A new generation with the confirmed content is confirmed. Then the `SwitchArtifact` is handed over to a `SwitchArtifactRollout` that selects the spine (stage `canary`) and a second switch (with an `Observe` `SwitchArtifact` handed over as well), batch size 1, with the TLS pair retained per switch and a client CA the manager is not signed by in the template: the spine rolls it back, the rollout pauses with reason `Failed` naming the spine and the artifact identity, and the second switch's `SwitchArtifact` is never written. With the second switch out of the selection, the lab CA in the template and a resume, the spine is confirmed and the rollout is `Complete`. Not covered: the switchlet as an artifact ([#167](https://github.com/kubermatic-labs/sonic-operator/issues/167)), which the supervisor can upgrade but nothing can request yet, and the watchdog upgraded separately ([#168](https://github.com/kubermatic-labs/sonic-operator/issues/168)), which does not exist; the scenario logs a `SKIP part` line for each. At the end the docker agent runs again. Needs the manager with `--observe-only=false --allow-artifacts`; skipped otherwise |
| `082-fleet-install` | The production install path on a spine, through a `SwitchArtifact` only. The docker agent and the lab watchdog step aside (the lab watchdog's files are kept in `/root/vlab-082-lab-watchdog`, because the fleet suite installs to the same paths). A host profile of the lab's SONiC image is measured read-only on the switch (the image, template and consumer digests of `docs/usage/host-resources.md`, "Host profile") and checked with `host.ValidateNativeProfile`; the scenario fails, naming the product check, if the image cannot be qualified (no `snmp` container with the qualified entrypoint, a ZTP DHCP policy, a missing consumer). The seed agent runs natively from the generated unit without transactions, and a `SwitchArtifact` (`Manage`, `AgentRestart`) declares the bootstrap with `hostRecovery` `journalLayout: FleetHostV2` (the watchdog built from this checkout and the measured profile). Once confirmed: the installation receipt is `Confirmed`, the watchdog binary, units and recovery configuration are the declared ones, the configuration names `/host/sonic-operator-transaction-journal`, which the bootstrap created `0700` root, the timer is enabled and active and writes its heartbeat, and the watchdog's `--check-installation` agrees. A second generation turns on `switchConfigTransactions`, `switchConfigOwnership` and `writeCeiling: [base, network, artifacts]`; the supervisor restarts the agent from the new generated unit, which runs with `--switchconfig-transactions=true --transaction-journal-dir=/host/sonic-operator-transaction-journal`. Server-side dry runs show the API server refusing transactions with `FleetHostV1`, without `hostGuard` and with a ceiling without `network`. A `SwitchVRF` is applied in a transaction of the fleet journal, confirmed and saved, and deleting it deletes the VRF. The management-path cut of `020` is rolled back by the native agent at the deadline; the cut of `030` with the native agent killed (`SIGKILL`, then `systemctl stop`, so systemd does not restart it) once the journal reaches `Verified` is rolled back by the fleet watchdog alone within the deadline. Neither reaches `config_db.json`; both are latched as failed (`status.failedGeneration` and the fleet journal) and not retried. At the end, also on failure, the scenario's objects are deleted while the native agent still runs, the `SwitchArtifact` is deleted, the native install is removed once no transaction is in flight, the lab watchdog and the docker agent run again, and the lab is checked against its state from before (files, timer, SwitchConfig applied, CONFIG_DB, saved configuration); each difference is a `LEFT ON` line in `fleet-install-cleanup.log` and the scenario exits `78`. MAC hooks (`macHooks`), host writes (`hostConfig`) and the watchdog upgraded separately ([#168](https://github.com/kubermatic-labs/sonic-operator/issues/168)) are not covered. Needs the manager with `--observe-only=false --allow-artifacts --deliver-switchconfig --switchconfig-ownership`; skipped otherwise |
| `085-frr-migration` | On a spine, the routing configuration is removed (only empty routing migrates) and the agent is restarted with `frr-migration` in its write ceiling and `-sonic-container-socket /var/run/docker.sock`, so it runs the `bgp` container's commands through the Docker Engine API and restarts `bgp.service` over D-Bus. A `SwitchFRRMigration` migrates Traditional to Unified after its preview was approved (`frr_mgmt_framework_config` true, `docker_routing_config_mode` unified in CONFIG_DB and `config_db.json`, `frrcfgd` running, only `bgp.service` restarted) and back to Traditional with a fresh approval. At the end, once the resource is gone, the agent and the watchdog (its timer and a run in progress) are stopped, the migration's `FRRMigration|*` record and storage are taken out of the network journal (refused if any other record changed during the scenario), the configuration from before the scenario is put back and reloaded, the watchdog's timer is started again, the IPv6 addresses and routes of the VM's interfaces are replayed from a snapshot (without SLAAC addresses and routes from router advertisements) and checked, and the agent is restarted with its own flags. If the resource stays (a pending recovery), the switch is left as it is, the backups are kept and the scenario fails. The restore refuses if any other network journal record, the host journal, or the ownership record's claims other than `FRRMigration/*` changed during the scenario, or if a SwitchConfig, host or network transaction is pending; the scenario does not start with one pending either. A SwitchConfig transaction still in flight at the end (the manager delivers a new generation once the resource is gone) is first given up to 300 s to be confirmed or rolled back, with the agent and the watchdog running; the last check and the agent's stop hold the txn journal's lock, so no transaction begins in between, and the journal is checked again after the stop. A SwitchConfig generation latched as failed during the scenario is reported as left on the switch. If the restore refuses or fails, the agent stays stopped, the switch and the backups are left as they are, the cleanup report names the manual steps in `LEFT ON` lines, and the scenario exits `78`, so `run.sh` starts no further scenario; the next run refuses to start while those backups exist. The diagnostics and the `config reload` of the restore are bounded (60 s and 300 s). The restore records its steps in `/root/vlab-085-progress` on the switch; if the scenario is killed, the report is completed from that record and the switch's state. Each cleanup step is written to `artifacts/scenarios/frr-migration-cleanup.log` as it goes. The agent's log from before the restart is kept in the artifacts. Needs the manager with `--allow-frr-migration`; skipped otherwise |
| `090-staged-rollout` | A leaf (stage `canary`) and a spine join a `Fabric` with `spec.rollout.batchSize: 1`. A change that adds a VRF on both switches is applied batch by batch: the spine's `SwitchConfig` is not written before the leaf applied its generation with `Configured`, `Running` and `Persisted` True, and no batch lists two switches. A second change adds another VRF on both and a leaf port MTU the agent refuses: the leaf rolls it back (`status.failedGeneration`), the rollout pauses with reason `Failed` and lists the leaf in `status.rollout.failed`, and the spine keeps its previous `SwitchConfig` generation with the new revision in `status.pendingSwitchConfig`, its CONFIG_DB and saved configuration unchanged. `spec.rollout.abort` holds the leaf's fix as well; `spec.rollout.resume` releases the leaf, then the spine, and the rollout is `Complete`. At the end, also on failure, `spec.rollout` is removed, the scenario's objects, labels and the `Fabric` are deleted, and both `SwitchConfig`s are back on their spec from before the scenario and applied. Needs what `040` needs and the manager with `--switchconfig-staged-rollout`; skipped otherwise |
| `095-ztp-install` | A leaf without the lab's agent container and watchdog runs its generated ZTP script. With a changed switchlet digest the script fails and nothing is installed. Unchanged, it installs the rollback watchdog and the switchlet as systemd services, and the switch enrolls and applies a VRF without another step. A second run restarts nothing. Needs `VLAB_DELIVERY=switchlet`, or `VLAB_ENROLLMENT=1` and `VLAB_ZTP_INSTALL=1`, where it does not hand the leaf back; skipped otherwise |
| `096-first-boot` | A leaf without `/etc/sonic/config_db.json` runs its generated ZTP script. A run that fails (wrong serial number) saves nothing and leaves no switchlet running; the next one completes, writes the file as its last step without ZTP's table, and the switchlet enrolls and applies a VRF only once ZTP has finished. If the image contains sonic-ztp, its real service runs the script from `/host/ztp/ztp_data_local.json` and repeats it by itself; SONiC images are built without it by default, and then ZTP's state in CONFIG_DB is emulated, and a missing file without that state is shown to be refused. The last line says which one ran. DHCP does not hand out the URL. Needs `VLAB_DELIVERY=switchlet`, where what a failed run leaves behind is put back or named in a `LEFT ON` line in `first-boot-cleanup.log`, or `VLAB_ENROLLMENT=1` and `VLAB_ZTP_INSTALL=1`, where it does not hand the leaf back; skipped otherwise. Not run in the lab yet |
| `097-reprovision` | Moves a push-managed leaf to the switchlet by the steps of [Moving a switch to the switchlet](../../docs/usage/switchlet-migration.md): `kubectl sonic reprovision check`, the new provisioning generation, ZTP, the enrollment. With the network journal of push delivery left on the switch the switchlet reports `PushDeliveryState`; without it, it applies the SwitchConfig. The finalizer cleanup refuses until the SwitchConfig was created again and applied, and the old object can be deleted afterwards. The reinstall is emulated by removing the agent, the journals and the VRF, so it does not show that ONIE clears `/host`, nor the boot into ONIE, SONiC's ZTP service or the base configuration. Does not hand the leaf back: needs `VLAB_ENROLLMENT=1`, `VLAB_ZTP_INSTALL=1` and a manager without `--deliver-switchconfig`, skipped otherwise |
| `099-switchlet-upgrade` | A leaf whose ZTP script also installs the artifact supervisor is upgraded through its `SwitchArtifact`. Another build of the switchlet is installed, confirms itself and applies a VRF. A release with a wrong digest is not installed. A release that always exits is rolled back at its deadline, the previous version applies another VRF, and the release is not installed again. Another ZTP run keeps the upgraded version, and the deleted `SwitchArtifact` goes away. A reboot or an outage of kube-apiserver during an upgrade, `SwitchArtifactRollout` and the spine and MLAG gate are not covered. Needs `VLAB_SWITCHLET_UPGRADE=1` with `VLAB_DELIVERY=switchlet`, or with `VLAB_ENROLLMENT=1` and `VLAB_ZTP_INSTALL=1`, where it does not hand the leaf back; skipped otherwise. Not run in the lab yet |

A `Switch` is `Ready` as soon as the controller accepts it, also when its
agent is unreachable, so scenarios must not rely on `Ready` alone.

To add a scenario, replace the `vlab::skip` line in its placeholder, or add a
new file with a free number.

## CI

`.github/workflows/vlab.yml` runs on `workflow_dispatch`, every night
against `main`, and on pull requests to `main` that are ready for review.
Draft pull requests are skipped, and so are pull requests that change only
Markdown files or `docs/`. A new push cancels the run for the older head. It
is not a required check. The inputs select the ref to test (empty: the ref the workflow
runs on), the lab, scenarios, the topology and a runner label, and whether a failure
opens or updates the nightly failure issue. The ref must match
`^[A-Za-z0-9._/-]+$`, and the runner is a choice (only `ubuntu-latest` for
now). The checkout does not keep the token (`persist-credentials: false`), so
the lab and scenario code of the tested ref cannot read it.

GitHub runs a `schedule` only from the default branch's workflow files, so
the nightly runs from `main`. A failed nightly run fails, and its `report` job
(the only job with `issues: write`) opens an issue titled `Nightly VLAB fails
on main`, or comments on the open one, with the run's link and result.
It also reports a lab job that hit its `timeout-minutes` or was cancelled,
which GitHub reports as `cancelled` rather than `failure`.

The default `small` topology (two switches) is sized for a standard 4 vCPU / 16 GB runner; the full `clos`
topology needs a larger runner. Artifacts are uploaded on every run, including
failed ones.

Each lab is a job of its own on its own runner, so the run takes as long as the
longest of them:

| Job | Lab | Runs |
| --- | --- | --- |
| `push` | Agent containers; `AGENT_ARGS` and `VLAB_MANAGER_ARGS` turn on the transaction engine, the ownership record, SwitchConfig delivery, network and host writes, breakout, the FRR migration, artifacts and staged rollouts; the rollback watchdog is installed after `up.sh` | Every scenario except `095`, `096`, `097` and `099`; about 95 minutes |
| `switchlet` | `VLAB_DELIVERY=switchlet` and nothing else. Every switch gets there by the installation that `095` checks | The scenarios listed under [Scenarios and deliveries](#scenarios-and-deliveries) |
| `reprovision` | `VLAB_ENROLLMENT=1 VLAB_ZTP_INSTALL=1`, the manager without `--deliver-switchconfig` | `097`, not on pull requests |

`push` and `reprovision` go away with push delivery. The flags they set are off
by default in the product.
