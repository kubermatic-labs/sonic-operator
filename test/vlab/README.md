# Virtual lab (VLAB)

The virtual lab runs the operator from this checkout against SONiC-VS switches
and checks it with a set of scenarios. The switches are the CLOS lab in
[`test/emulation/clos`](../emulation/clos): SONiC virtual machines on
[Clabernetes](https://containerlab.dev/manual/clabernetes/) in the kind cluster
`clos-lab-kind`. VLAB does not deploy anything itself; it drives that lab's
scripts and adds the manager, the scenarios and artifact collection on top.

The GitHub Actions workflow [`vlab.yml`](../../.github/workflows/vlab.yml) runs
it on pull requests, every night and on demand.

Every switch runs the switchlet and the rollback watchdog that its generated ZTP
script installed; the manager never connects to a switch.

## Layout

| File | Purpose |
| --- | --- |
| `lib.sh` | Settings (overridable from the environment) and helpers |
| `up.sh` | Brings up the lab with `deploy.sh`, installs the CRDs and starts the CSR approver and the manager, and enrolls every switch |
| `run.sh` | Runs scenarios and prints a summary |
| `selftest.sh` | Tests `run.sh`, `vlab::sync_saved_config`, the helpers of `switchlet.sh` and the cleanup of `042` against stubs, without a lab; about a minute |
| `switchlet.sh` | Helpers of the scenarios that talk to the switchlet on a switch |
| `collect.sh` | Collects logs and object state into `$VLAB_WORK_DIR/artifacts` |
| `down.sh` | Stops the manager and tears the lab down with `destroy.sh` |
| `frames.py` | Sends and counts test frames on a switch, for `054`. It uses ports without a lab link: SONiC-VS reports them as down because the VM has no network card for them, but the kernel bridge forwards on them |
| `manifests/` | Manifests of `054`, which a Go test compiles too |
| `scenarios/NNN-name.sh` | One scenario per file, run in name order |

### What `up.sh` does

1. Runs `test/emulation/clos/deploy.sh`. On a fresh host that creates the kind
   cluster, builds the SONiC image (cached in `~/.cache/sonic-operator-lab`),
   installs Clabernetes and kube-vip, deploys the topology and creates one
   `Switch` per switch. Against a lab that is already up it only does what is
   missing.
2. Installs the CRDs of this checkout (`make install`) and labels the lab's
   `Switch` objects `vlab.sonic.k8c.io/lab=clos`.
3. Applies the RBAC, namespaces and admission policies of `config/default`,
   `config/switchconfig`, `config/enrollment` and `config/switch-access`,
   without their Deployments, and writes kubeconfigs with bound tokens of the
   ServiceAccounts `sonic-operator-controller-manager` and
   `sonic-operator-csr-approver` into `VLAB_WORK_DIR` (private files, never
   collected as artifacts).
4. Builds the switchlet and the rollback watchdog and serves them on the kind
   network's gateway address, for the generated ZTP script.
5. Builds the manager (`go build ./cmd`) and starts it twice on the host, each
   under its ServiceAccount: as the CSR approver (`--enable-csr-approver`, log in
   `approver.log`), and as the manager with `--enable-enrollment`,
   `--ztp-mode=generated`, the provisioning server on the gateway address, the
   URLs and digests of step 4, `--enrollment-apiserver-url` set to the kind
   control plane's address on that network and
   `--enrollment-certificate-lifetime=${VLAB_CERT_LIFETIME}`. They run on the
   host because the switches reach the gateway address of the kind Docker
   network directly.
6. Brings one switch after the other to the switchlet, as `095` checks it in
   detail: a provisioning window, the generated ZTP script and enrollment. That
   adds about a minute per switch. The switch the switchlet scenarios use is
   last, because all switches reach the provisioning server from one address and
   only the last one keeps `spec.ztp`.

Running `up.sh` again leaves enrolled switches as they are; to test a changed
switchlet, tear the lab down first. The same goes for a lab whose
switches run the switchlet in a container: `up.sh` refuses it.

A from-scratch `up.sh` takes about 10 to 15 minutes with the SONiC image
already downloaded. Running `up.sh` again against a running lab restarts the
manager with a fresh build.

## Running locally

Needs Linux with KVM (`/dev/kvm`), Docker, kind, kubectl, sshpass, openssl,
jq, curl, make, Python 3 and Go, and passwordless `sudo` for `docker` (the lab runs
clabverter through `sudo docker run`). Every switch takes 4 GB of RAM and 2
vCPUs; plan for about 25 GB of free disk for the first deployment.

```bash
make vlab-up
make vlab-test                            # all scenarios
make vlab-test VLAB_SCENARIOS=convergence
make vlab-test VLAB_SCENARIOS=065-999     # by number, both ends included
make vlab-collect
make vlab-down
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `VLAB_TOPOLOGY` | `clos.clab.yml` | Topology in `test/emulation/clos`. `clos-small.clab.yml` runs one spine and one leaf |
| `SONIC_BRANCH` | `202511` | SONiC release branch whose virtual switch image the switches run. CI tests `202511` and `202611`. Tear the lab down before you change it |
| `VLAB_WORK_DIR` | `$TMPDIR/sonic-vlab` or `/tmp/sonic-vlab` | Manager binary, kubeconfig and log, artifacts |
| `VLAB_MANAGER_ARGS` | `--observe-only=false --enable-switchconfig-compiler --switchconfig-staged-rollout --enable-intent-compiler` | Manager flags; those of enrollment and the provisioning server are added |
| `VLAB_CONVERGE_TIMEOUT` | `600` | Seconds a scenario waits for a switch to converge |
| `VLAB_SCENARIO_TIMEOUT` | `1800` | Seconds `run.sh` gives each scenario. A scenario that needs longer says so with a line `# vlab-scenario-timeout: SECONDS` (`047`, `054` and `090` ask for 3600, `059`, `061`, `096`, `098` and `099` for 2700). A scenario that times out gets `SIGTERM` and runs its cleanup, with its diagnostics, as for any other failure |
| `VLAB_SCENARIO_KILL_AFTER` | `600` | Seconds a timed-out scenario has for its cleanup before `run.sh` kills it. A scenario whose cleanup needs longer says so with a line `# vlab-scenario-kill-after: SECONDS` (`042` and `062` ask for 1200, `090` for 900, `047` and `049` for 1800, `061` for 2400, `054` for 3000) |
| `VLAB_RUN_DEADLINE` | empty | Seconds since the epoch. `run.sh` starts a scenario only if its timeout and kill grace (and its report after a kill) fit before then; otherwise the scenario is not started and counts as failed. A timeout is never shortened. The workflow sets it to its `timeout-minutes` minus 15 minutes |
| `VLAB_TXN_DIRS` | `/host/sonic-operator-transaction-journal` | Directories (separated by spaces) whose journal a scenario checks and locks on a switch before it saves the running configuration. Set it if the switchlets keep their transaction journal elsewhere |
| `VLAB_TXN_SETTLE_WAIT` | `180` | Seconds such a save waits for a SwitchConfig transaction in flight to be confirmed or rolled back. If it stays in flight, nothing is saved and the scenario fails with the reason |
| `VLAB_CERT_LIFETIME` | `10m` | Lifetime of enrolled switch certificates. `070` needs an hour or less and skips itself otherwise. With a longer one, such as `6h`, `056`, `057`, `065` and `066` do not wait for a renewal |
| `VLAB_PROVISIONING_PORT` | `18090` | Port of the provisioning server |
| `VLAB_SWITCHLET_UPGRADE` | empty | `1` also builds and installs the artifact supervisor, serves two more releases each of the switchlet and the rollback watchdog, and starts the manager with `--allow-switchlet-upgrades` and `--allow-watchdog-upgrades`, for `098` and `099` |
| `VLAB_ARTIFACT_PORT` | `18091` | Port on which `up.sh` serves the binaries |

The lab cluster is `clos-lab-kind`; `up.sh` and `down.sh` switch the current
kubectl context to it, because the lab scripts use the current context.
`down.sh` deletes the cluster and the local image registry; the SONiC image cache
stays.

### Scenarios that change the switchlet

`049`, `050`, `059`, `095`, `096`, `098` and `099` take the leaf's switchlet, watchdog,
credentials and journals away, as a reinstallation does, and the ZTP script
installs them again. SONiC-VS is not reinstalled: its configuration stays. A
scenario that needs other flags restarts the switchlet with a systemd drop-in
and removes it at the end. The lab's SONiC image has no host profile, so the ZTP
script reports that management and system settings are refused; `057`, `063` and `067` install a
profile and add `host` to the write ceiling for their own run. `056` adds only
`host`: its settings need no profile.

`098` and `099` need one more setting, for `up.sh` and `run.sh`: the switches then get the
artifact supervisor too, and the leaf stays on the upgraded build, so run them last
and tear the lab down afterwards. The workflow does that in its `upgrade` lab,
after the other scenarios from `070`.

```sh
export VLAB_TOPOLOGY=clos-small.clab.yml VLAB_SWITCHLET_UPGRADE=1
test/vlab/up.sh && test/vlab/run.sh 098-watchdog-upgrade 099-switchlet-upgrade; test/vlab/down.sh
```

## Scenarios

A scenario is an executable Bash script in `scenarios/` named
`NNN-short-name.sh`. It sources `../lib.sh` and exits with:

- `0` when it passes,
- `77` when it is skipped (call `vlab::skip "reason"`),
- `78` (`VLAB_UNCLEAN_CODE`) when it failed and its cleanup left the lab
  unclean, for example backups kept or a switchlet stopped,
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
`artifacts/scenarios/NAME-cleanup.log` as it goes (`042`, `090`) has that
report printed: its last line names the step that did not finish, and its
`LEFT ON` lines name the manual steps.

What a killed scenario started on a switch can still run there. A scenario
with such a step says `# vlab-scenario-after-kill: SECONDS` in its header.
After a kill, `run.sh` runs it once more, for at most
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
3. If it restarted the switchlet with other flags, remove the drop-in directory
   `/etc/systemd/system/sonic-operator-switchlet.service.d` on the switch, run
   `systemctl daemon-reload` and restart `sonic-operator-switchlet.service`.
4. If it kept backups on a switch (`/root/vlab-*`), restore from them as the
   scenario's header describes.
5. When in doubt, tear the lab down with `down.sh` and bring it up again.

### What the scenarios check

| Scenario | Status |
| --- | --- |
| `010-convergence` | Every lab `Switch` reports firmware, MAC, SKU and ports, matching what the switch reports over SSH, its interfaces are adopted as `SwitchInterface` objects, the operational state and LLDP neighbor of every port match too, and it stays that way through a requeue period |
| `020-mgmt-route-cut-rollback` | A SwitchConfig generation that routes the switch's packets to kube-apiserver out of a front-panel port cannot be confirmed and is rolled back by the switchlet's transaction engine within the deadline, reported in `status.failedGeneration` and not attempted again. |
| `030-rollback-switchlet-killed` | The same management-path cut as `020`, but the installed switchlet is killed (from a loop on the switch) as soon as it has applied and verified the generation. The independent rollback watchdog restores the switch within the deadline without the switchlet, the saved configuration stays unchanged, and once the switchlet is back the generation is reported in `status.failedGeneration` and not retried. |
| `040-brownfield-adoption` | Seeds foreign CONFIG_DB keys and a foreign field on a VRF, then adopts that VRF, creates a VRF and an address on a port that already has the lab's interface configuration, adds a second address (the network engine writes additively, so a change cannot remove an owned address) and deletes all three: created keys go, the adopted keys keep their foreign fields, and every other key stays exactly as before. Wiping the switchlet's ownership record gives `OwnershipUnknown` on `Configured` and no deletes; with the record back the dropped VRF is deleted, and the annotation `sonic.k8c.io/confirm-ownership` rebuilds a lost record. Restarting the switchlet with `-write-ceiling=observe-only` refuses a generation with owned keys and reports it on the `SwitchConfig` |
| `042-vlan-delivery` | A `SwitchVLAN` with `reconcilePolicy: Owned` adopts a VLAN with a foreign member, adds a port, replaces it by another, and the freed port moves to a second VLAN; the foreign member stays. With `vlanmgrd` halted a removal does not take effect, and the generation is rolled back, reported in `status.failedGeneration` and not saved. Deleting the `SwitchVLAN`s keeps the VLANs. The lab addresses of three ports without a link are removed for the scenario and restored. At the end, also on failure, the `SwitchVLAN`s are deleted; once a generation without their VLANs is applied, the VLANs are removed, the addresses put back and the configuration saved, and the VLANs and routed ports in CONFIG_DB and `config_db.json` and the switchlet's VLAN records are compared with those from before the scenario. Anything left is a `LEFT ON` line in `vlan-delivery-cleanup.log` and the scenario exits `78` |
| `045-kubectl-sonic` | `kubectl sonic status` lists every lab switch with the state, SwitchConfig generation and applied generation the objects hold, and `kubectl sonic status SWITCH` shows `Configured` True. `kubectl sonic diff` of a switchlet without `--switchlet-commands` writes only its `SwitchCommand` (owned by the `Switch`) and reports that the switch did not answer |
| `047-switchlet-breakout` | The switchlet of a lab leaf, restarted with `breakout` in its write ceiling, breaks out a port (`spec.baseConfiguration.breakouts`), with lab platform files. While the port has an IP it refuses, names the row and changes nothing. Then it splits the port, with the rows of `config interface breakout`, and merges it again; both are saved. Killed after it deleted the old port and before it added the new ones, it leaves the rollback to the watchdog, which restores the port; `config_db.json` does not change. After a reset between the verification and the confirmation the leaf boots with the old port, and the generation is applied again. The log has every change of the port's rows in CONFIG_DB, APPL_DB, STATE_DB, COUNTERS_DB and ASIC_DB |
| `048-image-kinds` | The switchlet runs without SONiC container access and says so in its log. A `SwitchPortChannel` with a lab port as member and a `SwitchL3Interface` on a loopback are applied through one SwitchConfig generation; both kinds must be verified in effect, from Redis (`STATE_DB` `LAG_TABLE` of `tlm_teamd`) and netlink, or the generation would roll back. Deleting both objects deletes what they created; the lab's interface configuration of the port is restored. A `SwitchStaticRoute`, whose checks need the `bgp` container, is then refused before anything is written: its generation fails and is not applied, `STATIC_ROUTE` never gets the route and `config_db.json` is unchanged (#159). With the installed switchlet, which has container access, the same route through the neighbor of an interface that is up is applied, active in FRR (traditional mode) and saved, and deleting its object deletes it. MLAG is not covered: no lab topology can host an MLAG pair, because the stock 202511 image has no `iccpd` container, so the switchlet's MLAG check never passes |
| `049-ztp-breakout` | The generated ZTP script breaks out a port of a lab leaf (`spec.baseConfiguration.breakouts`), with lab platform files, on a leaf whose switchlet was taken away: the script breaks out no port on a switch whose switchlet ran. SONiC-VS has no `platform.json` and no `BREAKOUT_CFG` of its own. While the port has an IP it refuses, names the row and changes nothing. Without the IP it splits the port; CONFIG_DB and `config_db.json` hold the ports SONiC computes for the mode. If SONiC-VS creates no host interface for a new port, nothing may be saved until swss was restarted and the script ran again. A second run changes nothing; it happens with the switchlet enrolled and its `SwitchConfig` applied. The port is merged and restored at the end; what cannot be cleaned up is a `LEFT ON` line in `ztp-breakout-cleanup.log` and exit `78`. |
| `050-enrollment` | A lab leaf whose switchlet, key, bootstrap and journals are taken away (as by a reinstall) gets a provisioning window, runs its generated ZTP script which installs and starts the switchlet. It redeems the join token, the CSR approver approves the request and writes the switch's RBAC, and the switchlet applies a SwitchConfig generation with a VRF: Applied and Persisted, in CONFIG_DB and `config_db.json`, and `kubectl sonic status` shows the switchlet connected and the generation applied. The switch's certificate reads its own SwitchConfig and not another switch's; the join token gets 401 from kube-apiserver and 409 with `EnrollmentConflict` on a second redemption; neither the token nor a private key shows in the logs or events. Leaves the leaf delivered by its switchlet |
| `052-switchlet-convergence` | The leaf's `SwitchInterface` objects that carry no declaration are deleted and must be created again from the facts the switchlet reports in its `SwitchConfig`, then `010` runs on all switches |
| `054-two-tenant-intent` | Two tenants from intent objects alone, on the switchlet leaf from `050` and the first spine, on SONiC 202511: two VPCs, each with a Subnet with the same prefix and a port on both switches. The platform's objects name no tenant. The VPCs and Subnets are `Compiled` and `Applied`, and both sides have both VNIs. Test frames (`frames.py`) that enter a tenant's port leave its port on the other switch, in both directions, and are on no other port or tunnel. Then one tenant is deleted: its ports leave the VLAN on both switches, its frames reach nothing, and the other tenant still works. The generation without its L2VNI is refused while the peers are `Up`; with the peers `Down` it is applied and nothing of the VNI is left, and with the peers `Up` again the other tenant works. On other releases the generation is refused, and the Subnets report `Applied=False`. The configuration from before is put back at the end |
| `055-switchlet-show` | The switchlet leaf from `050` is restarted with `--switchlet-commands`. `kubectl sonic show SWITCH bgp-summary` and `ip-route` return FRR's JSON from `vtysh` in the `bgp` container, run through the Docker Engine API. Before that, a VLAN is applied and saved by the switchlet |
| `056-switchlet-system-services` | Syslog servers, DNS servers and the time zone on the switchlet leaf from `050`, which runs with `host` in its write ceiling meanwhile. A syslog server set by hand is not replaced by the first `SwitchSystem` (`ForeignConflict`, nothing changes), and is taken over without a change by one that declares it. The DNS server that the lab's `init_setup.sh` puts into resolvconf's `head` file is not replaced either; it is removed there as the documentation says. Then all three settings are changed and checked in CONFIG_DB, in the running system (`rsyslog.conf` and a rsyslogd started after it, `resolv.conf`, `/etc/localtime`) and in the saved configuration. A generation that changes them and cuts the path to kube-apiserver is rolled back: the settings are in effect again and nothing was saved. The rows, the `head` file and the time zone from before are put back at the end |
| `057-switchlet-port-system` | Port and system settings on the switchlet leaf from `050`; the `Applied` conditions of the `SwitchInterface` and the `SwitchSystem` must agree with the `SwitchConfig`. A `SwitchInterface` adopts the MTU of a port without a link; another MTU is rolled back, reported in `status.failedGeneration` and not saved. A `SwitchSystem` sets an NTP server, checked in CONFIG_DB, `chrony.conf`, chronyd and the saved configuration. A generation that changes the server and cuts the switch's path to kube-apiserver cannot be confirmed by the switchlet's status write and is rolled back, and the switchlet reconnects. A management change is not applied in the lab, to keep the lab's own access to the switch. The switchlet runs with `host` in its write ceiling meanwhile |
| `058-switchlet-vlan-ownership` | What the switchlet removes from VLANs, on the switchlet leaf from `050`, with two `SwitchVLAN`s in `reconcilePolicy: Owned` and `deletionPolicy: Delete`. The untagged VLAN of a port moves to the other VLAN by one change to both, without a rollback. A port channel that is a VLAN member is taken out of the VLAN and deleted, without `DeleteBlocked`. `status.vlans` lists the members of the applied generation, and a member added by hand stays. Deleting the `SwitchVLAN`s deletes both VLANs. The lab addresses of three ports without a link are removed for the scenario and restored; what cannot be cleaned up is a `LEFT ON` line in `switchlet-vlan-ownership-cleanup.log` and exit `78`. |
| `059-switchlet-bgp-peer` | The FRR mode of the base configuration, a BGP peer that is `Up` in the first generation, and BFD for it, on the switchlet leaf from `050` and the first spine. The leaf loses the image's preset routing (a config reload) and stays in traditional FRR mode, and the spine gets an address on the shared link and the leaf as neighbor. A `SwitchL3Interface`, a `SwitchBGP` with a prefix and a `SwitchBGPPeer` with `adminState: Up` are compiled while the switchlet is stopped; then the leaf boots for the first time with `spec.baseConfiguration.frrMode: Unified`. Its generated ZTP script switches FRR to unified mode: both fields are in CONFIG_DB and `config_db.json`, and `frrcfgd` runs instead of `bgpcfgd`. The generation applies without a failed one, the peer is enabled in CONFIG_DB and `config_db.json` with its filter and prefix limit in FRR, and the session is established. BFD is turned on for the peer, first on the leaf and then on the spine, and the session is kept; FRR has the hold time that the switchlet writes for the peer with BFD; turning it off while BFD is up is refused. The spine then drops the packets of the session while the link stays up, and the session must end because of BFD within 10 s, measured on the switches. BFD is turned off with the peer `Down`. Then the leaf boots for the first time once more, without a saved configuration: `config_db.json` is moved away and ZTP's state emulated as in `096`, and the mode is running, saved, and kept by a reload of the saved configuration. At the end, also on failure, the leaf's configuration from before the scenario is reloaded and it enrolls again; what cannot be cleaned up is a `LEFT ON` line in `switchlet-bgp-peer-cleanup.log` and exit `78`. |
| `060-revocation` | Bumping `spec.provisioningGeneration` of the switchlet leaf cuts the old identity's access at once (403 for the switch's own SwitchConfig and Lease, no RBAC grant left). Watches it opened before on its SwitchConfig, Secret and SwitchCommand show the objects of the old generation being deleted and nothing of the next one, whose objects have another name. The switchlet logs the refused Lease renewal and the manager no longer reports `SwitchletConnected` True. A generation written after the revocation does not reach the switch, and the other switches still apply new generations. ZTP in the new window lets the running switchlet re-enroll as the next identity, which applies the generation it missed |
| `061-switchlet-l2vni` | An L2VNI between the switchlet leaf from `050` and the first spine, on SONiC 202511. Both are put into unified FRR mode without BGP configuration (a config reload) and run with `redundancy` in the write ceiling. One generation per switch brings the link address, the VTEP loopback, BGP, a VLAN, the VXLAN tunnel, the L2VNI, the EVPN advertisement, and the BGP and EVPN peer `Up`. While the leaf's network card behind the link is down, its generation is rolled back as not ready and nothing of the overlay is saved, although the kernel still reports a carrier; with the card up it is applied. The EVPN session is established, each side has the other's type-3 route and remote VTEP, the spine receives the lab client's MAC address as a type-2 route and its frame over VXLAN, the overlay comes back after a restart of the spine's `bgp` container, a routed port is added next to the overlay by a generation that also removes the `send_community` an older switchlet left on the EVPN peer (written to CONFIG_DB and the switchlet's journal by the scenario) without ending the session, the overlay comes back after a restart of the leaf's `bgp` container too, and the leaf's routes go when its peers are set `Down`. On another release, whose EVPN consumers the switchlet does not know, the generation must be refused and no VXLAN row may stay. At the end, also on failure, both switches get their configuration from before the scenario back and enroll again; what cannot be cleaned up is a `LEFT ON` line in `switchlet-l2vni-cleanup.log` and exit `78`. |
| `062-switchlet-dhcp-relay` | A DHCP relay on a VLAN with the lab client, on the switchlet leaf from `050`. With the `dhcp_relay` feature disabled, as it is on SONiC-VS, a generation with a `SwitchDHCPRelay` is rolled back and nothing of its VLAN stays or is saved. With the feature enabled the relay is applied and saved, and `dhcrelay` in the `dhcp_relay` container serves the VLAN with exactly the configured server. The client's DHCPDISCOVER leaves the uplink as unicast to the server with the leaf's address in the VLAN as gateway; no DHCP server answers, so no lease is tested. A second IPv4 server and an IPv6 server are added by one generation. Deleting the `SwitchDHCPRelay` keeps the relay and reports `DeleteBlocked`. At the end, also on failure, the VLAN and the relay are removed by hand, the feature and the port's addresses are put back and the leaf enrolls again; what cannot be cleaned up is a `LEFT ON` line in `switchlet-dhcp-relay-cleanup.log` and exit `78`. |
| `063-config-import` | The switchlet leaf gets a VRF, a VLAN with a port and a port channel, a VLAN interface, a loopback, a static route, an NTP server and a syslog server with SONiC's own tools. `kubectl sonic import` refuses without `--switchlet-commands`; with it, it prints manifests, lists the syslog server (whose VRF a `SwitchSystem` cannot declare) with its fields and SNMP (which the scenario's host profile does not cover), and changes neither the switch nor an object. The output is applied: the `SwitchConfig` names the objects as observed and declares nothing new, and the running and the saved configuration stay the same. Then every object but a `SwitchManagement` is set to `Manage`: all become Ready, no generation fails, and the running and the saved configuration are the same as before. A second import prints nothing, names every object and finds no difference. The scenario needs the write ceiling group `host` and a host profile, which it adds for its run |
| `064-switchlet-vlan-claim` | Full ownership of an adopted VLAN with `kubectl sonic claim`, on the switchlet leaf from `050`, which runs with `--switchlet-commands` for the scenario. Two VLANs configured by hand are adopted by `SwitchVLAN`s in `reconcilePolicy: Owned` and `deletionPolicy: Delete`, and one is claimed. The claim is refused while the VLAN has a member that nobody declared, changes nothing in CONFIG_DB, and is still there after a restart of the switchlet. A port that both `SwitchVLAN`s drop leaves only the claimed VLAN. Deleting both deletes only the claimed VLAN, also from `config_db.json`. The lab addresses of three ports without a link are removed for the scenario and restored; what cannot be cleaned up is a `LEFT ON` line in `switchlet-vlan-claim-cleanup.log` and exit `78`. |
| `065-switchlet-api-outage` | While the switchlet leaf applies a generation with a VRF, an iptables rule on the leaf cuts it from kube-apiserver, so the generation cannot be confirmed. It is rolled back at the deadline and not saved; the switchlet logs the attempt as inconclusive and does not latch the generation. Once the rule is removed, the same generation is applied and saved without a change to the `SwitchConfig`. The switch removes the rule by itself after 5 minutes if the scenario is killed; a rule that stays is a `LEFT ON` line in `switchlet-api-outage-cleanup.log` and exit `78`. |
| `066-switchlet-reboot` | The switchlet leaf reboots. First with a generation confirmed and saved: the running and the saved configuration are those from before, the switchlet connects with the identity it had, without enrolling again and without applying the generation again, and a following change is applied. Then it is reset without a shutdown (sysrq) between the verification and the confirmation of a generation with a VRF, with kube-apiserver unreachable from its next start on: the leaf runs the last confirmed configuration, `config_db.json` never got the VRF, the transaction is rolled back with the reboot as its reason, and the generation is not reported as applied. Once kube-apiserver is reachable, the same generation is applied and saved. The switch removes the route that cuts off kube-apiserver by itself after 15 minutes; what cannot be cleaned up is a `LEFT ON` line in `switchlet-reboot-cleanup.log` and exit `78`. |
| `067-switchlet-snmp-secret` | A changed SNMP credential in a Secret, on the switchlet leaf from `050`. First the switch gets a community that nobody declared: the first claim is refused with `ForeignConflict`, changes nothing and does not show the community. After the SNMP rows are removed by hand, a `SwitchSystem` sets a community and an SNMPv3 user from a Secret. Then only the values in the Secret change: `spec.secretRevision` goes up by one in one new generation that changes nothing else, and it is applied and saved without a rollback. `snmpget` in the switch's `snmp` container gets an answer from snmpd with the new community and as the user with the new passphrases, and none with the old ones, which are also gone from CONFIG_DB, `snmpd.conf`, `snmp.yml` and `config_db.json`. No credential is in an object of the operator, the events or the logs of the switchlet, the rollback watchdog, the manager and the CSR approver. The switchlet runs with `host` in its write ceiling meanwhile. At the end, also on failure, the SNMP settings from before the scenario are put back; what cannot be cleaned up is a `LEFT ON` line in `switchlet-snmp-secret-cleanup.log` and exit `78`. |
| `068-switch-pause` | The switchlet leaf from `050` runs with `--switchlet-commands` and `reboot` in its write ceiling. While its `Switch` is paused, the pause is an annotation of its `SwitchConfig` without a new generation, the switchlet refuses a `Reboot` with reason `SwitchPaused` and does not boot, and `ShowVersion` runs. A `SwitchVRF` created meanwhile is held by the compiler. A generation written before the pause, while the switchlet was stopped, is held by the switchlet: neither VRF reaches CONFIG_DB. After the resume one generation with both is applied and saved, the generation that was held is never applied, and the refused `Reboot` does not run. The switchlet is then restarted as its ZTP script installed it. |
| `069-agent-migration` | A switch moves from the agent of v0.2.0-beta.1 to the switchlet of this checkout with `sonic-operator-switchlet migrate`, without a reinstallation. The switchlet leaf loses its switchlet and gets the old agent, watchdog and artifact supervisor from the real release: its manager and CSR approver run on the host against a kind cluster of their own, `vlab-beta1`, and the release's generated ZTP script installs them. The old agent applies and saves a VRF. The migration is killed at every step and restored each time, and a restore is killed and repeated; the old agent is connected again and still applies a change. The generated ZTP script of this checkout refuses the switch. Then one migration is killed at every step and continued, and the switch is reset (sysrq) once a file has been removed: the phase is still `Removing` and no agent runs after the boot. `spec.baseConfiguration.breakouts` of the `Switch` was changed before that migration; the ZTP script refuses it because of `/host/sonic-operator-agent-migrated`, and the ports and both configurations are unchanged. Without the breakout the ZTP script installs the switchlet, which enrolls after the request with the switch's key is approved by hand, and a restore is refused. The VRFs are adopted, and the switch reboots and is connected with `Ready` VRFs. After each step the running and the saved configuration are those from before. The scenario downloads the binaries of the release from GitHub and checks their digests. At the end, also on failure, the leaf has a working switchlet again; what cannot be cleaned up is a `LEFT ON` line in `agent-migration-cleanup.log` and exit `78`. |
| `070-certificate-rotation` | With 10-minute certificates the switchlet renews its certificate through its renewal request before the old one expires; the manager reports it connected and the Lease renewed without a gap until a minute after the old certificate expired, and a new generation applies with the new certificate. |
| `090-staged-rollout` | A leaf (stage `canary`) and a spine join a `Fabric` with `spec.rollout.batchSize: 1`. A change that adds a VRF on both switches is applied batch by batch: the spine's `SwitchConfig` is not written before the leaf applied its generation with `Configured`, `Running` and `Persisted` True, and no batch lists two switches. A second change adds another VRF on both and a leaf port MTU the switchlet refuses: the leaf rolls it back (`status.failedGeneration`), the rollout pauses with reason `Failed` and lists the leaf in `status.rollout.failed`, and the spine keeps its previous `SwitchConfig` generation with the new revision in `status.pendingSwitchConfig`, its CONFIG_DB and saved configuration unchanged. `spec.rollout.abort` holds the leaf's fix as well; `spec.rollout.resume` releases the leaf, then the spine, and the rollout is `Complete`. At the end, also on failure, `spec.rollout` is removed, the scenario's objects, labels and the `Fabric` are deleted, and both `SwitchConfig`s are back on their spec from before the scenario and applied. |
| `095-ztp-install` | A leaf whose switchlet and watchdog were taken away runs its generated ZTP script. With a changed switchlet digest the script fails and nothing is installed. Unchanged, it installs the rollback watchdog and the switchlet as systemd services, and the switch enrolls and applies a VRF without another step. A second run restarts nothing. |
| `096-first-boot` | A leaf without `/etc/sonic/config_db.json` runs its generated ZTP script. A run that fails (wrong serial number) saves nothing and leaves no switchlet running; the next one completes, writes the file as its last step without ZTP's table, and the switchlet enrolls and applies a VRF only once ZTP has finished. If the image contains sonic-ztp, its real service runs the script from `/host/ztp/ztp_data_local.json` and repeats it by itself; SONiC images are built without it by default, and then ZTP's state in CONFIG_DB is emulated, and a missing file without that state is shown to be refused. The last line says which one ran. DHCP does not hand out the URL. What a failed run leaves behind is put back or named in a `LEFT ON` line in `first-boot-cleanup.log`. With an image that contains sonic-ztp the leaf loses its fabric configuration: run it alone then |
| `098-watchdog-upgrade` | A `SwitchArtifact` declares other builds of the rollback watchdog and of the switchlet for a leaf whose ZTP script also installs the artifact supervisor. The watchdog is rehearsed, installed and confirmed, then the switchlet, and a VRF applies. A watchdog that passes its rehearsal and fails every pass is rolled back; the switchlet declared with it is not installed, another VRF applies, and the release is not installed again. Another ZTP run keeps the upgraded watchdog. A power loss during the upgrade, another SONiC image that boots meanwhile, a transaction in flight when it starts, and a rollback of a real transaction by the upgraded watchdog are not covered. Needs `VLAB_SWITCHLET_UPGRADE=1`; skipped otherwise. It has not run in a lab yet |
| `099-switchlet-upgrade` | A leaf whose ZTP script also installs the artifact supervisor is upgraded through its `SwitchArtifact`. Another build of the switchlet is installed, confirms itself and applies a VRF. A release with a wrong digest is not installed. A release that always exits is rolled back at its deadline, the previous version applies another VRF, and the release is not installed again. Another ZTP run keeps the upgraded version, and the deleted `SwitchArtifact` goes away. A reboot or an outage of kube-apiserver during an upgrade, `SwitchArtifactRollout` and the spine and MLAG gate are not covered. Needs `VLAB_SWITCHLET_UPGRADE=1`; skipped otherwise |

Not covered by any scenario: the FRR mode on a switch at its real first boot
(`059` emulates it), static routes in unified
FRR mode, a reboot during a change of management or system settings, a staged
rollout of switchlet releases (`SwitchArtifactRollout`), and MLAG.

A `Switch` is `Ready` as soon as the controller accepts it, also when its
switchlet is not connected, so scenarios must not rely on `Ready` alone.

To add a scenario, replace the `vlab::skip` line in its placeholder, or add a
new file with a free number.

## CI

`.github/workflows/vlab.yml` runs on `workflow_dispatch`, every night
against `main`, and on pull requests to `main` that are ready for review.
Draft pull requests are skipped, and so are pull requests that change only
Markdown files or `docs/`. A new push cancels the run for the older head. It
is not a required check. The inputs select the ref to test (empty: the ref the workflow
runs on), the lab, the SONiC release branch, scenarios, the topology and a runner label, and whether a failure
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
longest of them. Each runs once per SONiC release branch (`202511` and
`202611`), so a pull request takes six runners:

| Job | Lab | Runs |
| --- | --- | --- |
| `switchlet-1` | `VLAB_CERT_LIFETIME=6h` | The scenarios `000` to `057` |
| `switchlet-2` | `VLAB_CERT_LIFETIME=6h` | The scenarios `058` to `069` |
| `upgrade` | `VLAB_SWITCHLET_UPGRADE=1`, 10-minute certificates | The scenarios `070` to `999` |

A new scenario runs in the job its number falls into. Every scenario must also
pass on a fresh lab, without the ones before it: `switchlet-2` starts with `058`
and `upgrade` with `070`. A dispatch that names scenarios runs them in one
`switchlet` job per release branch, with the defaults of `lib.sh`.

### The Go cache

`.github/workflows/vlab-go-cache.yml` compiles what the lab builds and saves the Go
cache on `main`, whenever `go.sum` changes there. The lab jobs only read it, which
takes seconds instead of two to four minutes of compiling. A pull request that
changes `go.sum` gets the newest cache of the same Go version and compiles the rest,
up to the full time for a large update. If you change how the lab builds a binary,
change the workflow too: Go does not reuse what was built with other flags.

### The SONiC image

`.github/workflows/vlab-image.yml` builds the SONiC image of each release branch
every night before the lab, and when `build_sonic_image.sh` changes on `main`, and
pushes it to `ghcr.io/<owner>/sonic-vs-vlab`. The lab jobs copy it from there. The
tag holds a hash of `build_sonic_image.sh`, so a pull request that changes the
script builds its own image and tests it. A job that finds no image, or may not
read it, warns and builds its own too, which takes about ten minutes longer.
Images older than a week are deleted, except the current ones.

The package is private: it contains SONiC, and nobody has decided to redistribute
that. A workflow in a public repository creates a package as public, so
`vlab-image.yml` pushes only to a package that exists and is private. An
organization member creates it once, from the command line, where a new package is
private:

```sh
gh auth refresh -h github.com -s write:packages
gh auth token | docker login ghcr.io -u <user> --password-stdin
printf 'FROM scratch\nWORKDIR /setup\n' | docker build --provenance=false -t ghcr.io/<owner>/sonic-vs-vlab:setup -
docker push ghcr.io/<owner>/sonic-vs-vlab:setup
docker logout ghcr.io
```

Then, in the package's settings, check that the visibility is *Private* and add
this repository with the role *Admin* under *Manage Actions access* (the workflow
also deletes old images), and start `vlab-image.yml` by hand. A public package
cannot be made private again.
