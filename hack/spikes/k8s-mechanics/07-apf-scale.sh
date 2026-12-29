#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q7: how many nominalConcurrencyShares does the priority level
# sonic-operator-switches need for SWITCHES switches that renew their Leases,
# hold their watches, and reconnect after an outage?
#
# The switches are real switchlets (apiload/), each with its own client
# certificate, in one container next to the kind node. The flow schema, the
# priority level, the admission policies and the CRDs are the shipped ones.
# DELAYS adds latency between kube-apiserver and etcd, so that the time a
# request holds its seat is a setting and not only a property of the machine.
#
# STEADY: list of DELAY_MS:SHARES. OUTAGES: list of KIND:DELAY_MS:SHARES, KIND
# is stop (kube-apiserver stops), drop (the switches' packets are dropped) or
# restart (all switchlets restart in the same instant). Every steady
# measurement takes SETTLE+WINDOW seconds, every outage about
# OUTAGE_SECONDS+RECOVERY_SECONDS.

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"
require_own_cluster

SWITCHES="${SWITCHES:-500}"
STEADY="${STEADY-0:10 0:1 100:10 100:4 100:2 100:1 200:10 200:5 200:2 200:1}"
OUTAGES="${OUTAGES-stop:0:10 drop:0:10 restart:0:10 stop:100:10 restart:100:10}"
SETTLE="${SETTLE:-45}"
WINDOW="${WINDOW:-75}"
OUTAGE_SECONDS="${OUTAGE_SECONDS:-60}"
RECOVERY_SECONDS="${RECOVERY_SECONDS:-120}"
NODE_CPUS="${NODE_CPUS:-0-5}"
LOAD_CPUS="${LOAD_CPUS:-6-8}"

REPO="$(cd -- "${SPIKE_DIR}/../../.." && pwd)"
NODE="${CLUSTER_NAME}-control-plane"
LOAD="${CLUSTER_NAME}-switches"
MANIFEST=/etc/kubernetes/manifests/kube-apiserver.yaml
CREDS="${WORK}/switches"
RESULTS="${WORK}/07-results.jsonl"

cleanup() {
  docker rm -f "${LOAD}" >/dev/null 2>&1 || true
  # A cluster kept with KEEP_CLUSTER=1 must work again.
  docker exec "${NODE}" sh -c "test ! -f /root/kube-apiserver.yaml || mv /root/kube-apiserver.yaml ${MANIFEST}; tc qdisc del dev lo root 2>/dev/null; true" || true
}
trap cleanup EXIT

section "Q7 environment"
note "machine: $(nproc) CPUs, $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(free -g | awk '/^Mem/{print $2}') GiB RAM, Linux $(uname -r)"
note "node on CPUs ${NODE_CPUS}, switchlets on CPUs ${LOAD_CPUS}"
note "$(kind version); server $(k version -o yaml | grep gitVersion | tail -1 | xargs)"
note "etcd $(docker exec "${NODE}" crictl images | awk '/etcd/{print $2}'); node filesystem $(docker exec "${NODE}" df --output=fstype /var/lib/etcd | tail -1)"
note "switchlet: $(git -C "${REPO}" rev-parse --short HEAD); ${SWITCHES} switches"

section "Q7 setup"
(cd "${REPO}" && CGO_ENABLED=0 go build -o "${WORK}/apiload" ./hack/spikes/k8s-mechanics/apiload)
docker update --cpuset-cpus "${NODE_CPUS}" "${NODE}" >/dev/null
k create namespace "${NS}" --dry-run=client -o yaml | k apply -f - >/dev/null
for crd in switchconfigs switchcommands switchartifacts; do
  k apply --server-side -f "${REPO}/config/crd/bases/sonic.k8c.io_${crd}.yaml" >/dev/null
  k wait --for=condition=Established "crd/${crd}.${CRD_GROUP}" --timeout=60s >/dev/null
done
k apply -f "${REPO}/config/switch-access/switch_policy.yaml" -f "${REPO}/config/switch-access/prioritylevel.yaml" -f "${REPO}/config/switch-access/flowschema.yaml" >/dev/null
for f in ca.crt ca.key; do
  docker exec "${NODE}" cat "/etc/kubernetes/pki/${f}" >"${WORK}/client-${f}"
done
rm -rf "${CREDS}"
mkdir -p "${CREDS}"
"${WORK}/apiload" setup --kubeconfig "${KUBECONFIG}" --count "${SWITCHES}" --credentials "${CREDS}" \
  --ca-cert "${WORK}/client-ca.crt" --ca-key "${WORK}/client-ca.key" --sample "${REPO}/config/samples/sonic_v1alpha1_switchconfig.yaml"
IMAGE="$(docker inspect -f '{{.Image}}' "${NODE}")"
NODE_IP="$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${NODE}")"

# start_switches SPREAD: (re)start all switchlets within SPREAD.
start_switches() {
  docker rm -f "${LOAD}" >/dev/null 2>&1 || true
  docker run -d --name "${LOAD}" --network kind --cpuset-cpus "${LOAD_CPUS}" --user "$(id -u):$(id -g)" \
    -v "${WORK}/apiload:/apiload:ro" -v "${WORK}/ca.crt:/ca.crt:ro" -v "${CREDS}:/credentials" --entrypoint /apiload "${IMAGE}" \
    switches --server "https://${NODE_IP}:6443" --ca /ca.crt --credentials /credentials --count "${SWITCHES}" --spread "$1" >/dev/null
}

set_shares() {
  k patch prioritylevelconfiguration sonic-operator-switches --type=merge \
    -p "{\"spec\":{\"limited\":{\"nominalConcurrencyShares\":$1}}}" >/dev/null
}

# set_delay MS: delay packets to etcd's client port on the node's loopback.
set_delay() {
  docker exec "${NODE}" tc qdisc del dev lo root 2>/dev/null || true
  [[ "$1" == 0 ]] && return
  docker exec "${NODE}" tc qdisc add dev lo root handle 1: prio bands 4 priomap 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0
  docker exec "${NODE}" tc qdisc add dev lo parent 1:4 handle 40: netem delay "$1ms" limit 100000
  docker exec "${NODE}" tc filter add dev lo protocol ip parent 1:0 prio 1 u32 match ip dport 2379 0xffff flowid 1:4
}

measure() {
  local label="$1" window="$2"
  shift 2
  "${WORK}/apiload" observe --kubeconfig "${KUBECONFIG}" --label "${label}" --window "${window}s" \
    --trace "${WORK}/07-trace-${label//:/-}.jsonl" "$@" | tee -a "${RESULTS}"
}

# clients SINCE: what the switchlets themselves saw since then.
clients() { docker logs --since "$1" "${LOAD}" 2>&1 | sed 's/^/clients: /' >>"${WORK}/07-clients.log"; }

: >"${RESULTS}"
: >"${WORK}/07-clients.log"

section "Q7 first start: every switch also applies and reports its first generation"
set_shares 10
measure first-start:0:10 100 &
sleep 5
start_switches 10s
wait $!

section "Q7 steady state"
for m in ${STEADY}; do
  set_delay "${m%%:*}"
  set_shares "${m##*:}"
  sleep "${SETTLE}"
  since="$(date +%s)"
  measure "steady:${m}" "${WINDOW}"
  echo "== steady:${m}" >>"${WORK}/07-clients.log"
  clients "${since}"
done

section "Q7 outages"
for o in ${OUTAGES}; do
  IFS=: read -r kind delay shares <<<"${o}"
  set_delay "${delay}"
  set_shares "${shares}"
  sleep "${SETTLE}"
  since="$(date +%s)"
  mark="${WORK}/07-mark"
  rm -f "${mark}"
  if [[ "${kind}" == restart ]]; then
    measure "${o}" "${RECOVERY_SECONDS}" --mark "${mark}" &
    sleep 15
    start_switches 0s
    touch "${mark}"
    wait $!
  else
    args=()
    [[ "${kind}" == drop ]] && args=(--mark "${mark}")
    measure "${o}" "$((15 + OUTAGE_SECONDS + RECOVERY_SECONDS))" "${args[@]}" &
    sleep 15
    if [[ "${kind}" == stop ]]; then
      docker exec "${NODE}" mv "${MANIFEST}" /root/kube-apiserver.yaml
      # At once, not after the graceful shutdown.
      docker exec "${NODE}" pkill -KILL -x kube-apiserver || true
      sleep "${OUTAGE_SECONDS}"
      docker exec "${NODE}" mv /root/kube-apiserver.yaml "${MANIFEST}"
    else
      load_ip="$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${LOAD}")"
      rule=(-s "${load_ip}" -p tcp --dport 6443 -j DROP)
      docker exec "${NODE}" iptables -I INPUT "${rule[@]}"
      sleep "${OUTAGE_SECONDS}"
      docker exec "${NODE}" iptables -D INPUT "${rule[@]}"
      touch "${mark}"
    fi
    wait $!
  fi
  echo "== ${o}" >>"${WORK}/07-clients.log"
  clients "${since}"
done
note "summaries in ${RESULTS}, samples per second in ${WORK}/07-trace-*.jsonl, what the switchlets saw in ${WORK}/07-clients.log"
