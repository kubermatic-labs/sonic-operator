#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Shared settings and helpers for the virtual lab (VLAB). Every script in
# test/vlab sources this file. All settings can be overridden from the
# environment.

VLAB_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${VLAB_DIR}/../.." && pwd)"

# Lab name; containerlab names containers clab-<lab>-<node>.
: "${VLAB_NAME:=vlab}"
# Topology to deploy. It is copied into VLAB_WORK_DIR before deployment so
# containerlab does not write its lab directory into the source tree.
: "${VLAB_TOPOLOGY:=${REPO_ROOT}/test/emulation/clos/clos.clab.yml}"
# Optional override for the image of every sonic-vm node in the topology.
: "${VLAB_SONIC_IMAGE:=}"
# Scratch directory for the kubeconfig, PKI, images, logs and artifacts.
: "${VLAB_WORK_DIR:=${TMPDIR:-/tmp}/sonic-vlab}"
: "${VLAB_KIND_CLUSTER:=sonic-vlab}"
# containerlab needs root. Set VLAB_CLAB="containerlab" when already root.
: "${VLAB_CLAB:=sudo containerlab}"

# The agent listens on a port that vrnetlab forwards from the node's
# management address into the SONiC VM.
: "${VLAB_AGENT_PORT:=57400}"
: "${VLAB_AGENT_IMAGE:=sonic-agent:vlab}"
: "${VLAB_AGENT_CONTAINER:=sonic-agent-vlab}"
# Directory on the SONiC VM that holds the agent's TLS material.
: "${VLAB_AGENT_TLS_DIR:=/etc/sonic-agent-vlab}"
# Every agent certificate carries this DNS name; the manager verifies it.
: "${VLAB_TLS_SERVER_NAME:=sonic-agent.vlab}"

: "${VLAB_SSH_USER:=admin}"
: "${VLAB_SSH_PASSWORD:=admin}"

# How long to wait for SONiC VMs to boot and for switches to converge.
: "${VLAB_BOOT_TIMEOUT:=1200}"
: "${VLAB_CONVERGE_TIMEOUT:=600}"

export KUBECONFIG="${VLAB_WORK_DIR}/kubeconfig"

# The scripts that source this file use these.
# shellcheck disable=SC2034
{
  VLAB_PKI_DIR="${VLAB_WORK_DIR}/pki"
  VLAB_ARTIFACTS_DIR="${VLAB_WORK_DIR}/artifacts"
  VLAB_MANAGER_PID="${VLAB_WORK_DIR}/manager.pid"
  VLAB_MANAGER_LOG="${VLAB_WORK_DIR}/manager.log"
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

vlab::container() {
  printf 'clab-%s-%s' "${VLAB_NAME}" "$1"
}

# vlab::sonic_nodes prints the names of all deployed sonic-vm nodes.
vlab::sonic_nodes() {
  docker ps --all \
    --filter "label=containerlab=${VLAB_NAME}" \
    --filter "label=clab-node-kind=sonic-vm" \
    --format '{{.Label "clab-node-name"}}' | sort
}

# vlab::mgmt_ip NODE prints the node's IPv4 management address.
vlab::mgmt_ip() {
  docker inspect \
    --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' \
    "$(vlab::container "$1")"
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

vlab::scp() {
  local src="$1" ip="$2" dst="$3"
  sshpass -p "${VLAB_SSH_PASSWORD}" scp \
    -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null \
    -o LogLevel=ERROR \
    -o ConnectTimeout=10 \
    "${src}" "${VLAB_SSH_USER}@${ip}:${dst}"
}
