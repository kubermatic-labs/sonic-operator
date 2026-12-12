#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Shared settings and helpers for the virtual lab (VLAB). Every script in
# test/vlab sources this file. All settings can be overridden from the
# environment.
#
# The lab itself is the CLOS lab in test/emulation/clos: SONiC-VS switches on
# Clabernetes in the kind cluster clos-lab-kind. VLAB brings it up with that
# lab's scripts and adds the operator, the Switch objects and the scenarios.

VLAB_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${VLAB_DIR}/../.." && pwd)"

# The lab scripts and the TLS material redeploy_agent.sh creates there.
: "${VLAB_LAB_DIR:=${REPO_ROOT}/test/emulation/clos}"
VLAB_TLS_DIR="${VLAB_LAB_DIR}/.lab-tls"
# Topology file in VLAB_LAB_DIR, passed to deploy.sh as CLOS_TOPOLOGY.
# clos-small.clab.yml runs two switches instead of four.
: "${VLAB_TOPOLOGY:=clos.clab.yml}"
# Scratch directory for the manager binary, its kubeconfig and log, and the
# collected artifacts.
: "${VLAB_WORK_DIR:=${TMPDIR:-/tmp}/sonic-vlab}"
# Extra flags for the manager. The default is the manager's own default,
# observe-only.
: "${VLAB_MANAGER_ARGS:=}"

: "${VLAB_SSH_USER:=admin}"
: "${VLAB_SSH_PASSWORD:=admin}"
: "${VLAB_CONVERGE_TIMEOUT:=600}"

# Fixed by the lab scripts.
VLAB_KIND_CLUSTER="clos-lab-kind"
VLAB_KUBE_CONTEXT="kind-${VLAB_KIND_CLUSTER}"
VLAB_NAMESPACE="c9s-clos"
VLAB_AGENT_PORT="57400"
VLAB_AGENT_CONTAINER="switch-operator-agent"
VLAB_TLS_SERVER_NAME="sonic-agent"
# up.sh puts this label on the Switch objects of the lab's switches.
VLAB_SWITCH_LABEL="vlab.sonic.k8c.io/lab=clos"

# The scripts that source this file use these.
# shellcheck disable=SC2034
{
  VLAB_ARTIFACTS_DIR="${VLAB_WORK_DIR}/artifacts"
  VLAB_KUBECONFIG="${VLAB_WORK_DIR}/kubeconfig"
  VLAB_MANAGER_BIN="${VLAB_WORK_DIR}/manager"
  VLAB_MANAGER_PID="${VLAB_WORK_DIR}/manager.pid"
  VLAB_MANAGER_LOG="${VLAB_WORK_DIR}/manager.log"
  VLAB_MANAGER_HEALTH_ADDR="127.0.0.1:18081"
}

# Exit code a scenario uses to report that it was skipped.
VLAB_SKIP_CODE=77

vlab::log() {
  printf '[vlab %s] %s\n' "$(date -u +%H:%M:%S)" "$*" >&2
}

vlab::die() {
  vlab::log "ERROR: $*"
  exit 1
}

# vlab::skip REASON marks the calling scenario as skipped.
vlab::skip() {
  vlab::log "SKIP: $*"
  exit "${VLAB_SKIP_CODE}"
}

vlab::require() {
  local missing=()
  local tool
  for tool in "$@"; do
    command -v "${tool}" >/dev/null 2>&1 || missing+=("${tool}")
  done
  if ((${#missing[@]} > 0)); then
    vlab::die "missing required tools: ${missing[*]}"
  fi
}

# kubectl always talks to the lab cluster, whatever the current context is.
kubectl() {
  command kubectl --context "${VLAB_KUBE_CONTEXT}" "$@"
}

vlab::cluster_exists() {
  grep -qx "${VLAB_KIND_CLUSTER}" <<<"$(kind get clusters 2>/dev/null)"
}

# vlab::wait_for TIMEOUT_SECONDS INTERVAL_SECONDS DESCRIPTION COMMAND...
# Runs COMMAND until it succeeds or TIMEOUT_SECONDS have passed.
vlab::wait_for() {
  local timeout="$1" interval="$2" what="$3"
  shift 3
  local deadline=$((SECONDS + timeout))
  until "$@"; do
    if ((SECONDS >= deadline)); then
      vlab::log "timed out after ${timeout}s waiting for ${what}"
      return 1
    fi
    sleep "${interval}"
  done
}

# vlab::switch_services prints the names of the lab's SONiC services, which
# are also the names of their Switch objects (sonic-leaf1, ...).
vlab::switch_services() {
  kubectl get -n "${VLAB_NAMESPACE}" svc -o jsonpath='{.items[*].metadata.name}' 2>/dev/null |
    tr ' ' '\n' | grep '^sonic-' | grep -v -- '-vx$' | sort
}

# vlab::switch_ip NAME prints the load-balancer address of a SONiC service.
vlab::switch_ip() {
  kubectl get -n "${VLAB_NAMESPACE}" svc "$1" -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null
}

vlab::ssh() {
  local ip="$1"
  shift
  sshpass -p "${VLAB_SSH_PASSWORD}" ssh \
    -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null \
    -o LogLevel=ERROR \
    -o ConnectTimeout=10 \
    "${VLAB_SSH_USER}@${ip}" "$@"
}

# vlab::sync_saved_config IP saves the running configuration of the switch at
# IP when it differs from /etc/sonic/config_db.json. A confirmed transaction
# saves the whole running configuration, and the manager can deliver one
# SwitchConfig generation in more than one transaction. A difference left
# behind by the lab deployment or an earlier scenario would then reach
# config_db.json through an earlier transaction of the generation under test,
# and a check that the saved configuration did not change could not tell the
# two apart.
vlab::sync_saved_config() {
  local ip="$1"
  if vlab::ssh "${ip}" 'sonic-cfggen -d --print-data | python3 -c "import json, sys; sys.exit(0 if json.load(sys.stdin) == json.load(open(\"/etc/sonic/config_db.json\")) else 1)"'; then
    return 0
  fi
  vlab::log "${ip}: the running configuration differs from config_db.json; saving it before the scenario"
  vlab::ssh "${ip}" "sudo config save -y" >/dev/null
}

# vlab::agent_tls_ok IP checks that the agent at IP presents a certificate from
# the CA in VLAB_TLS_DIR for VLAB_TLS_SERVER_NAME.
vlab::agent_tls_ok() {
  local ip="$1"
  [[ -s "${VLAB_TLS_DIR}/ca.crt" && -s "${VLAB_TLS_DIR}/client.crt" ]] || return 1
  timeout 20 openssl s_client -connect "${ip}:${VLAB_AGENT_PORT}" \
    -CAfile "${VLAB_TLS_DIR}/ca.crt" \
    -cert "${VLAB_TLS_DIR}/client.crt" -key "${VLAB_TLS_DIR}/client.key" \
    -verify_hostname "${VLAB_TLS_SERVER_NAME}" -verify_return_error \
    -alpn h2 </dev/null >/dev/null 2>&1
}

vlab::manager_running() {
  [[ -s "${VLAB_MANAGER_PID}" ]] && kill -0 "$(cat "${VLAB_MANAGER_PID}")" 2>/dev/null
}

vlab::stop_manager() {
  if vlab::manager_running; then
    vlab::log "stopping manager (pid $(cat "${VLAB_MANAGER_PID}"))"
    kill "$(cat "${VLAB_MANAGER_PID}")" 2>/dev/null || true
    local _
    for _ in $(seq 1 20); do
      vlab::manager_running || break
      sleep 1
    done
  fi
  rm -f "${VLAB_MANAGER_PID}"
}
