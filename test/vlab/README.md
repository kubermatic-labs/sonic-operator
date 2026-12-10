# Virtual lab (VLAB)

The virtual lab runs the operator against SONiC-VS switches on
[containerlab](https://containerlab.dev). It deploys the CLOS topology from
[`test/emulation/clos`](../emulation/clos) and runs a set of scenarios against
it. The GitHub Actions workflow [`vlab.yml`](../../.github/workflows/vlab.yml)
runs it nightly and on demand.

This is separate from the hand-run lab in `test/emulation/clos`, which runs the
same topology on Kubernetes through Clabernetes.

## Layout

| File | Purpose |
| --- | --- |
| `lib.sh` | Settings (all overridable from the environment) and helpers |
| `up.sh` | Brings up kind, the containerlab topology, mTLS material, the agent on every SONiC node, the manager and the `Switch` objects |
| `run.sh` | Runs scenarios and prints a summary |
| `collect.sh` | Collects logs and object state into `$VLAB_WORK_DIR/artifacts` |
| `down.sh` | Tears everything down |
| `scenarios/NNN-name.sh` | One scenario per file, run in name order |

### What `up.sh` builds

- A kind cluster that serves the API. Only the CRDs are installed.
- The topology, deployed with `containerlab deploy --name vlab`. Every
  `sonic-vm` node is a SONiC-VS VM inside a vrnetlab container.
- A throwaway CA, one agent server certificate (DNS name `sonic-agent.vlab`)
  and one manager client certificate.
- The agent image built from this checkout (`Dockerfile`, target
  `sonic-agent`), loaded on every SONiC node over SSH and started read-only
  with mTLS on port 57400. vrnetlab forwards that port from the node's
  management address into the VM.
- The manager built from this checkout, running as a process on the host. It
  runs on the host because the host can reach the containerlab management
  network and pods in kind cannot.
- One cluster-scoped `Switch` per SONiC node, labelled
  `vlab.sonic.k8c.io/lab=vlab`.

## Running locally

Needs Linux with KVM, Docker, containerlab, kind, kubectl, sshpass, openssl
and Go. containerlab runs through `sudo` unless `VLAB_CLAB=containerlab`.

```bash
make vlab-up
make vlab-test                       # all scenarios
make vlab-test VLAB_SCENARIOS=convergence
make vlab-collect
make vlab-down
```

The CLOS topology runs four SONiC VMs. To use a different SONiC-VS image, set
`VLAB_SONIC_IMAGE`; to use another topology, set `VLAB_TOPOLOGY`.

## Scenarios

A scenario is an executable Bash script in `scenarios/` named
`NNN-short-name.sh`. It sources `../lib.sh` and exits with:

- `0` when it passes,
- `77` when it is skipped (call `vlab::skip "reason"`),
- anything else when it fails.

`run.sh` runs each scenario with a timeout (`VLAB_SCENARIO_TIMEOUT`, default
1800 seconds), stores its output under `artifacts/scenarios/`, and fails if any
scenario failed. Scenarios run against the same lab in order, so each one must
leave the lab converged for the next.

| Scenario | Status |
| --- | --- |
| `010-convergence` | Every `Switch` reports device facts and ports, and its interfaces are adopted. Extended to `SwitchConfig` in migration step 1 |
| `020-mgmt-route-cut-rollback` | Placeholder, migration step 2 |
| `030-rollback-agent-killed` | Placeholder, migration step 2 |
| `040-brownfield-adoption` | Placeholder, migration step 2 |
| `050-enrollment` | Placeholder, migration step 3 |
| `060-revocation` | Placeholder, migration step 3 |
| `070-certificate-rotation` | Placeholder, migration step 3 |
| `080-upgrade` | Placeholder, switchlet and watchdog artifacts |

To add a scenario, replace the `vlab::skip` line in its placeholder, or add a
new file with a free number.

## CI

`.github/workflows/vlab.yml` runs on `workflow_dispatch` and nightly. It is not
triggered by pull requests and is not a required check. The dispatch inputs
select scenarios, a SONiC image and a runner label. Artifacts are uploaded on
every run, including failed ones.
