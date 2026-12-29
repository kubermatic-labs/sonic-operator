# Kubernetes mechanics spike (issues #52 and #274)

Rerunnable experiments behind [docs/design/spikes/k8s-mechanics.md](../../../docs/design/spikes/k8s-mechanics.md).
They check the Kubernetes behaviours the switchlet design relies on, on a throwaway kind cluster.

Requirements: `kind`, `docker`, `kubectl`, `curl` (with HTTP/2), `openssl`; for `07` and `08` also Go.

```sh
hack/spikes/k8s-mechanics/run-all.sh          # about 20 minutes; creates and deletes the cluster
KEEP_CLUSTER=1 hack/spikes/k8s-mechanics/run-all.sh
```

Or step by step:

```sh
hack/spikes/k8s-mechanics/cluster.sh up
hack/spikes/k8s-mechanics/01-rbac-resourcenames.sh
hack/spikes/k8s-mechanics/02-csr-signing.sh
hack/spikes/k8s-mechanics/03-csr-renewal.sh
hack/spikes/k8s-mechanics/05-authenticated-baseline.sh
hack/spikes/k8s-mechanics/06-apf-flowschema.sh
hack/spikes/k8s-mechanics/04-watch-revocation.sh   # restarts kube-apiserver; PART_A=0 / PART_B=0 to split
hack/spikes/k8s-mechanics/cluster.sh down
```

The two measurements of issue #274 need a cluster of their own each:

```sh
export CLUSTER_NAME=switchlet-spike-load
hack/spikes/k8s-mechanics/cluster.sh up
hack/spikes/k8s-mechanics/07-apf-scale.sh          # about 40 minutes; STEADY and OUTAGES select parts
hack/spikes/k8s-mechanics/cluster.sh down

export CLUSTER_NAME=switchlet-spike-ha
CONTROL_PLANES=3 hack/spikes/k8s-mechanics/cluster.sh up
hack/spikes/k8s-mechanics/08-rbac-propagation.sh   # about 4 minutes
hack/spikes/k8s-mechanics/cluster.sh down
```

| Script | Question |
| --- | --- |
| `01-rbac-resourcenames.sh` | `resourceNames` with `list`/`watch` and a `metadata.name` field selector, for a CR, a Secret and a Lease |
| `02-csr-signing.sh` | ServiceAccount-created `kube-apiserver-client` CSRs, `expirationSeconds`, approver permissions |
| `03-csr-renewal.sh` | Renewal with the current certificate; what the approver can check |
| `04-watch-revocation.sh` | What happens to an open watch when the RoleBinding is deleted |
| `05-authenticated-baseline.sh` | What a client in no group but `system:authenticated` can do |
| `06-apf-flowschema.sh` | A flow schema for group `sonic-operator:switches` |
| `07-apf-scale.sh` | Seats and shares for 500 switchlets: steady state, and reconnecting after an outage |
| `08-rbac-propagation.sh` | How long a RoleBinding takes to reach every kube-apiserver |

`apiload/` is the Go program behind `07` and `08`. It runs the real switchlet code
(`internal/switchlet`) with a stub behind it, one client certificate per switch.

The scripts delete flow schemas, restart kube-apiserver, freeze etcd and copy the cluster's CA key. They
therefore refuse to run unless `cluster.sh` created the cluster and the kubeconfig still reaches that same one.
The cluster is named `switchlet-spike` unless `CLUSTER_NAME` is set. Its admin kubeconfig, all keys, certificates
and logs are written to `.work/<cluster>/` (git-ignored); nothing touches `~/.kube/config`.

`07` adds latency with `tc netem` inside the node's network namespace. The host kernel loads the module
`sch_netem` for that, and it stays loaded.
