#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Collects logs and object state from the lab into VLAB_ARTIFACTS_DIR. Every
# step is best effort, so this can run after any failure.

set -uo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

out="${VLAB_ARTIFACTS_DIR}"
mkdir -p "${out}/nodes"
vlab::log "collecting artifacts into ${out}"

[[ -f "${VLAB_MANAGER_LOG}" ]] && cp "${VLAB_MANAGER_LOG}" "${out}/manager.log"

if [[ -f "${KUBECONFIG}" ]]; then
  kubectl get crd -o name 2>/dev/null | grep 'sonic\.' | while read -r crd; do
    kind="${crd#*/}"
    kubectl get "${kind}" -A -o yaml >"${out}/${kind}.yaml" 2>&1
  done
  kubectl get events -A --sort-by=.lastTimestamp >"${out}/events.txt" 2>&1
fi

if command -v containerlab >/dev/null 2>&1 && [[ -f "${VLAB_WORK_DIR}/topology.clab.yml" ]]; then
  # shellcheck disable=SC2086 # VLAB_CLAB may carry a sudo prefix.
  ${VLAB_CLAB} inspect --topo "${VLAB_WORK_DIR}/topology.clab.yml" --name "${VLAB_NAME}" >"${out}/containerlab.txt" 2>&1
fi

while read -r node; do
  [[ -n "${node}" ]] || continue
  dir="${out}/nodes/${node}"
  mkdir -p "${dir}"
  # The vrnetlab container log holds the VM's console and boot output.
  docker logs "$(vlab::container "${node}")" >"${dir}/container.log" 2>&1
  ip="$(vlab::mgmt_ip "${node}" 2>/dev/null)"
  [[ -n "${ip}" ]] || continue
  vlab::ssh "${ip}" "sudo docker logs ${VLAB_AGENT_CONTAINER}" >"${dir}/agent.log" 2>&1
  vlab::ssh "${ip}" "sudo docker ps -a" >"${dir}/docker-ps.txt" 2>&1
  vlab::ssh "${ip}" "show interfaces status" >"${dir}/interfaces.txt" 2>&1
  vlab::ssh "${ip}" "sudo sonic-cfggen -d --print-data" >"${dir}/config_db.json" 2>&1
done < <(vlab::sonic_nodes 2>/dev/null)

exit 0
