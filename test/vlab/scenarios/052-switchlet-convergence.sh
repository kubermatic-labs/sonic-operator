#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: convergence of a switchlet switch.
#
# What 010 checks for push delivery, on the switchlet leaf from 050 (enrolled
# first if it is not). The leaf's SwitchInterface objects were created while
# it was delivered by push, so the scenario first deletes those that carry no
# declaration: the manager must create them again from what the switchlet
# reports in its SwitchConfig, as for a new switch, without dialing the
# switch. Then 010 itself runs: for a switchlet switch it also compares the
# operational state and the LLDP neighbor of every port with the switch.
#
# The manager creates the objects again also when the scenario fails, so
# there is nothing to clean up.
#
# Needs VLAB_ENROLLMENT=1 (see 050); skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

vlab::require jq
sl::require
sl::pick
sl::ensure_switchlet

reported() { [[ "$(sl::condition "${SL_SW}" DeviceReported reason)" == "Reported" ]]; }
vlab::wait_for 180 5 "${SL_SW}: the switchlet to report the device" reported || {
  kubectl get switch "${SL_SW}" -o yaml >&2 || true
  kubectl get switchconfig -n "${SL_NAMESPACE}" "${SL_SW}" -o yaml >&2 || true
  vlab::die "${SL_SW}: no device facts from the switchlet"
}

# Only objects the manager created and nobody bound to configuration: no
# typed fields, no managed admin state, no binding, no recovery finalizer.
mapfile -t inventory < <(kubectl get switchinterfaces -o json | jq -r --arg sw "${SL_SW}" '.items[]
  | select(.spec.switchRef.name == $sw)
  | select((.metadata.ownerReferences // []) | any(.kind == "Switch" and .name == $sw))
  | select(.spec.speed == null and .spec.mtu == null and (.spec.fec // "") == "")
  | select((.metadata.annotations // {}) | keys | any(startswith("sonic.k8c.io/")) | not)
  | select((.metadata.finalizers // []) | any(. == "sonic.k8c.io/network-recovery") | not)
  | .metadata.name')
((${#inventory[@]} > 0)) || vlab::die "${SL_SW}: no SwitchInterface without a declaration to delete"
uid="$(kubectl get switchinterface "${inventory[0]}" -o jsonpath='{.metadata.uid}')"
vlab::log "${SL_SW}: deleting ${#inventory[@]} SwitchInterfaces; the switchlet's report must bring them back"
kubectl delete switchinterface "${inventory[@]}" --timeout=120s >/dev/null

recreated() {
  local name now
  for name in "${inventory[@]}"; do
    now="$(kubectl get switchinterface "${name}" -o jsonpath='{.metadata.uid}' 2>/dev/null)" || return 1
    [[ -n "${now}" && "${now}" != "${uid}" ]] || return 1
  done
}
vlab::wait_for 180 5 "${SL_SW}: the SwitchInterfaces to be created again" recreated || {
  kubectl get switch "${SL_SW}" -o yaml >&2 || true
  vlab::die "${SL_SW}: SwitchInterfaces were not created from the switchlet's report"
}

exec "${VLAB_DIR}/scenarios/010-convergence.sh"
