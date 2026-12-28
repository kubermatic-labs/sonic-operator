#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: a push-managed leaf moves to the switchlet by reprovisioning, as
# docs/usage/switchlet-migration.md describes.
#
# 1. Push delivery writes a VRF and leaves its finalizer on the SwitchVRF.
#    kubectl sonic reprovision check names a blocker, and has none once it
#    is solved.
# 2. The Switch is moved to the switchlet with a new provisioning generation.
#    The leaf loses what push delivery left on it, except for the network
#    journal, which is put where the switchlet looks for it. The switchlet
#    that the ZTP script installs enrolls and refuses: PushDeliveryState.
# 3. Without the journal, the switchlet applies the SwitchConfig.
# 4. The finalizer cleanup refuses until the SwitchConfig was created again
#    and applied. Then it needs --yes, and removes the finalizer.
# 5. The old SwitchVRF can be deleted, and a new one is applied.
#
# The leaf is not reinstalled: its journals, credentials, agent and the VRF
# are removed by hand, and a stub prints the lab serial number
# (decode-syseeprom). So the scenario does not show that an installation from
# ONIE clears /host, nor the boot into ONIE, the installer, SONiC's own ZTP
# service and the base configuration.
#
# The leaf is not handed back to push delivery. Run this scenario alone, on a
# lab that is torn down afterwards. Needs VLAB_ENROLLMENT=1 and
# VLAB_ZTP_INSTALL=1 for up.sh, and the manager without
# --deliver-switchconfig, which leaves no finalizer; skipped otherwise.
#
# vlab-scenario-timeout: 2700

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
vlab::push_only "it moves a push-delivered switch to a switchlet"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

[[ "${VLAB_ZTP_INSTALL}" == 1 ]] ||
  vlab::skip "needs VLAB_ZTP_INSTALL=1 for up.sh and this scenario; it leaves a lab leaf without push delivery"
[[ " ${VLAB_MANAGER_ARGS} " != *" --deliver-switchconfig "* ]] ||
  vlab::skip "needs VLAB_MANAGER_ARGS without --deliver-switchconfig: SwitchConfig delivery leaves no finalizer to clean up"
sl::require install
vlab::require go
sl::pick
P="vlab-097"
VRF="Vrf097"
FINALIZER="sonic.k8c.io/network-recovery"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}" "${P}-new" --ignore-not-found --wait=false >/dev/null 2>&1
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -u sonic-operator-agent.service -u sonic-operator-host-recovery.service" \
    >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/reprovision.log" 2>&1
}
trap cleanup EXIT

plugin="${VLAB_WORK_DIR}/kubectl-sonic"
vlab::log "building kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)

reprovision() {
  "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" reprovision "$@" 2>&1
}

has_finalizer() {
  [[ "$(kubectl get switchvrf "${P}" -o jsonpath='{.metadata.finalizers}')" == *"${FINALIZER}"* ]]
}

# refused WANT ARGS...: the finalizer cleanup with ARGS fails, names WANT, and
# leaves the finalizer.
refused() {
  local want="$1" out
  shift
  if out="$(reprovision finalizers "${SL_SW}" "$@")"; then
    vlab::die "${SL_SW}: the finalizer cleanup was not refused: ${out}"
  fi
  [[ "${out}" == *"${want}"* ]] || vlab::die "${SL_SW}: the refusal does not name '${want}': ${out}"
  has_finalizer || vlab::die "${SL_SW}: a refused cleanup removed the finalizer"
}

configured() { sl::sc_field "${SL_SW}" "{.status.conditions[?(@.type==\"Configured\")].$1}"; }

# shellcheck disable=SC2329 # called by vlab::wait_for
push_applied() {
  [[ "$(kubectl get switchvrf "${P}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" == "True" ]] &&
    has_finalizer && sl::vrf_exists "${SL_IP}" "${VRF}"
}

# shellcheck disable=SC2329 # called by vlab::wait_for
push_state_refused() { [[ "$(configured reason)" == "PushDeliveryState" ]]; }

applied() {
  local g
  g="$(sl::sc_generation "${SL_SW}")"
  [[ -n "${g}" && "$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')" == "${g}" &&
    "$(configured status)" == "True" && "$(configured observedGeneration)" == "${g}" ]]
}

# shellcheck disable=SC2329 # called by vlab::wait_for
recreated() {
  local uid
  uid="$(sl::sc_field "${SL_SW}" '{.metadata.uid}')"
  [[ -n "${uid}" && "${uid}" != "${old_uid}" ]] && applied
}

# 1.
! sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} exists before the scenario"
sl::vrf "${SL_SW}" "${P}" "${VRF}"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${VRF} on ${SL_SW} by push, with the finalizer ${FINALIZER}" push_applied ||
  vlab::die "${SL_SW}: push delivery did not write ${VRF}"
refused "spec.configDelivery" --yes

kubectl patch switch "${SL_SW}" --type=merge -p '{"spec": {"serialNumber": null}}' >/dev/null
if out="$(reprovision check "${SL_SW}")"; then
  vlab::die "${SL_SW}: the check does not find the missing serial number: ${out}"
fi
[[ "${out}" == *"spec.serialNumber"* ]] || vlab::die "${SL_SW}: the check does not name the missing serial number: ${out}"
kubectl patch switch "${SL_SW}" --type=merge -p "{\"spec\": {\"serialNumber\": \"$(sl::serial)\"}}" >/dev/null
out="$(reprovision check "${SL_SW}")" || vlab::die "${SL_SW}: the check finds a blocker: ${out}"
vlab::log "${SL_SW}: checked:"$'\n'"${out}"

# 2.
vlab::log "${SL_SW}: emulating the reinstall, with the network journal of push delivery left"
gen="$(sl::open_window)"
vlab::ssh "${SL_IP}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${SL_CREDENTIALS_DIR}" "${SL_BOOTSTRAP}" "$(sl::serial)" "${VRF}")" <<'EOF'
set -eu
container="$1" credentials="$2" bootstrap="$3" serial="$4" vrf="$5"
sudo test -s /var/lib/sonic-operator-network/network.json
docker rm -f "${container}" >/dev/null
sudo systemctl disable --now sonic-operator-host-recovery.timer 2>/dev/null || true
sudo rm -rf "${credentials}" "${bootstrap}" /host/sonic-operator-* \
  /usr/local/sbin/sonic-operator-host-recovery /etc/sonic/sonic-operator-host-recovery.json \
  /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer
sudo systemctl daemon-reload
sudo cp -a /var/lib/sonic-operator-network /host/sonic-operator-network-journal
sudo chown root:root /host/sonic-operator-network-journal
sudo chmod 0700 /host/sonic-operator-network-journal
sudo rm -rf /var/lib/sonic-operator-network /var/lib/sonic-operator-txn /var/lib/sonic-operator-host-journal
sonic-db-cli CONFIG_DB DEL "VRF|${vrf}" >/dev/null
printf '#!/bin/sh\necho %s\n' "${serial}" | sudo tee /usr/local/bin/decode-syseeprom >/dev/null
sudo chmod 0755 /usr/local/bin/decode-syseeprom
EOF
vlab::sync_saved_config "${SL_IP}"
sl::run_ztp "${gen}" || vlab::die "${SL_SW}: ZTP failed"
sl::wait_enrolled
vlab::wait_for 300 5 "${SL_SW} to refuse the push records" push_state_refused ||
  vlab::die "${SL_SW}: the switchlet did not report PushDeliveryState, but $(configured reason): $(configured message)"
sl::vrf_absent "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: ${VRF} was applied over the push records"
refused "PushDeliveryState" --yes
vlab::log "${SL_SW}: enrolled as $(sl::identity) and refuses the push records left in the journal"

# 3.
vlab::ssh "${SL_IP}" "bash -s" <<'EOF'
set -eu
sudo systemctl stop sonic-operator-agent.service
sudo find /host/sonic-operator-network-journal -mindepth 1 -delete
sudo systemctl start sonic-operator-agent.service
EOF
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW} to apply its SwitchConfig from the switchlet" applied ||
  vlab::die "${SL_SW}: not applied: $(configured reason): $(configured message)"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB"

# 4. The new SwitchConfig must be more than a minute younger than the
# enrollment.
refused "kubectl delete switchconfig" --yes
sleep 70
old_uid="$(sl::sc_field "${SL_SW}" '{.metadata.uid}')"
kubectl delete switchconfig -n "${SL_NAMESPACE}" "${SL_SW}" >/dev/null
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW} to apply the SwitchConfig created again" recreated ||
  vlab::die "${SL_SW}: the SwitchConfig created again is not applied: $(configured reason): $(configured message)"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} went away with the old SwitchConfig"
refused "repeat with --yes"
out="$(reprovision finalizers "${SL_SW}" --yes)" || vlab::die "${SL_SW}: the finalizer cleanup failed: ${out}"
! has_finalizer || vlab::die "${SL_SW}: the finalizer is still there: ${out}"
vlab::log "${SL_SW}: ${out}"

# 5.
kubectl delete switchvrf "${P}" --timeout=60s >/dev/null || vlab::die "${SL_SW}: the SwitchVRF cannot be deleted without the finalizer"
before="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}-new" "${VRF}n"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "VRF|${VRF}n on ${SL_SW}" sl::vrf_exists "${SL_IP}" "${VRF}n" ||
  vlab::die "${SL_SW}: VRF|${VRF}n is not in CONFIG_DB: $(configured reason): $(configured message)"
sl::wait_applied "${SL_SW}" "${before}" "${SL_SW}: generation with ${VRF}n from the switchlet"

vlab::log "PASS: ${SL_SW} moved from push delivery to its switchlet as $(sl::identity)"
