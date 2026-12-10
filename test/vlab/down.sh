#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Tears down everything up.sh created. Safe to run more than once and after a
# partial bring-up.

set -uo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

if [[ -s "${VLAB_MANAGER_PID}" ]]; then
  vlab::log "stopping manager"
  kill "$(cat "${VLAB_MANAGER_PID}")" 2>/dev/null || true
  rm -f "${VLAB_MANAGER_PID}"
fi

if [[ -f "${VLAB_WORK_DIR}/topology.clab.yml" ]] && command -v containerlab >/dev/null 2>&1; then
  vlab::log "destroying lab ${VLAB_NAME}"
  # shellcheck disable=SC2086 # VLAB_CLAB may carry a sudo prefix.
  ${VLAB_CLAB} destroy --topo "${VLAB_WORK_DIR}/topology.clab.yml" --name "${VLAB_NAME}" --cleanup || true
fi

if command -v kind >/dev/null 2>&1; then
  vlab::log "deleting kind cluster ${VLAB_KIND_CLUSTER}"
  kind delete cluster --name "${VLAB_KIND_CLUSTER}" || true
fi

vlab::log "lab is down"
