#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: convergence.
#
# Every Switch created by up.sh converges: the manager reaches the agent on
# the SONiC VM over mTLS, reports device facts and ports in Switch status, and
# adopts the switch's interfaces as SwitchInterface objects.
#
# Migration step 1 extends this scenario: convergence through SwitchConfig,
# with appliedGeneration matching the compiled generation and per-source
# Compiled and Applied conditions set.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

switch_converged() {
  local sw="$1" state fw ports ifaces
  state="$(kubectl get switch "${sw}" -o jsonpath='{.status.state}' 2>/dev/null)" || return 1
  fw="$(kubectl get switch "${sw}" -o jsonpath='{.status.firmwareVersion}' 2>/dev/null)" || return 1
  ports="$(kubectl get switch "${sw}" -o jsonpath='{.status.ports[*].name}' 2>/dev/null)" || return 1
  ifaces="$(kubectl get switchinterfaces -o jsonpath="{range .items[?(@.spec.switchRef.name==\"${sw}\")]}{.metadata.name}{\"\\n\"}{end}" 2>/dev/null)" || return 1
  [[ "${state}" == "Ready" && -n "${fw}" && -n "${ports}" && -n "${ifaces}" ]]
}

mapfile -t switches < <(kubectl get switches -l "vlab.sonic.k8c.io/lab=${VLAB_NAME}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found"

rc=0
for sw in "${switches[@]}"; do
  vlab::log "waiting for ${sw} to converge"
  if vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 10 "${sw} to converge" switch_converged "${sw}"; then
    vlab::log "${sw}: converged ($(kubectl get switch "${sw}" -o jsonpath='{.status.firmwareVersion}'))"
  else
    kubectl get switch "${sw}" -o yaml >&2 || true
    rc=1
  fi
done

# A converged Switch must stay converged through further reconciles.
if ((rc == 0)); then
  sleep 75 # one full requeue period of the Switch reconciler
  for sw in "${switches[@]}"; do
    if ! switch_converged "${sw}"; then
      vlab::log "${sw}: no longer converged"
      kubectl get switch "${sw}" -o yaml >&2 || true
      rc=1
    fi
  done
fi

kubectl get switches -o wide
exit "${rc}"
