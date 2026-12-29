#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q8: how long does it take until every kube-apiserver of a cluster follows a
# new or a deleted RoleBinding? Needs a cluster with several control-plane
# nodes (CONTROL_PLANES=3 cluster.sh up).
#
# Every kube-apiserver is asked at its own address, never through the load
# balancer. The last part freezes the etcd member of one node, so that its
# kube-apiserver gets no changes.

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"
require_own_cluster

ROUNDS="${ROUNDS:-100}"
CHURN="${CHURN:-20}"
STALL_ROUNDS="${STALL_ROUNDS:-3}"
STALL_SECONDS="${STALL_SECONDS:-20}"
REPO="$(cd -- "${SPIKE_DIR}/../../.." && pwd)"
RESULTS="${WORK}/08-results.jsonl"

mapfile -t NODES < <(kind get nodes --name "${CLUSTER_NAME}" | grep -v load-balancer | sort)
if ((${#NODES[@]} < 2)); then
  echo "this experiment needs several control-plane nodes: CONTROL_PLANES=3 cluster.sh up" >&2
  exit 1
fi
LAST="${NODES[-1]}"
cleanup() { docker exec "${LAST}" pkill -CONT -x etcd 2>/dev/null || true; }
trap cleanup EXIT

section "Q8 environment"
note "machine: $(nproc) CPUs, $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(free -g | awk '/^Mem/{print $2}') GiB RAM, Linux $(uname -r)"
note "$(kind version); server $(k version -o yaml | grep gitVersion | tail -1 | xargs); ${#NODES[@]} control-plane nodes, each with its own etcd member"

section "Q8 setup"
(cd "${REPO}" && CGO_ENABLED=0 go build -o "${WORK}/apiload" ./hack/spikes/k8s-mechanics/apiload)
k create namespace "${NS}" --dry-run=client -o yaml | k apply -f - >/dev/null
for f in ca.crt ca.key; do
  docker exec "${NODES[0]}" cat "/etc/kubernetes/pki/${f}" >"${WORK}/client-${f}"
done
SERVERS=""
for n in "${NODES[@]}"; do
  SERVERS+="${SERVERS:+,}${n}=https://$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${n}"):6443"
done
note "servers: ${SERVERS}"
rbac() {
  "${WORK}/apiload" rbac --kubeconfig "${KUBECONFIG}" --servers "${SERVERS}" \
    --ca-cert "${WORK}/client-ca.crt" --ca-key "${WORK}/client-ca.key" "$@" | tee -a "${RESULTS}"
}
: >"${RESULTS}"

section "Q8 idle cluster, ${ROUNDS} rounds"
rbac --label idle --rounds "${ROUNDS}"

section "Q8 while ${CHURN} workers create and delete other RoleBindings, ${ROUNDS} rounds"
rbac --label churn --rounds "${ROUNDS}" --churn "${CHURN}"

section "Q8 the etcd member of ${LAST} is frozen for ${STALL_SECONDS}s, ${STALL_ROUNDS} rounds"
rbac --label stalled --rounds "${STALL_ROUNDS}" --stall-for "${STALL_SECONDS}s" \
  --stall "docker exec ${LAST} pkill -STOP -x etcd" --resume "docker exec ${LAST} pkill -CONT -x etcd"
