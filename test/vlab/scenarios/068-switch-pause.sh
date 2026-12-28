#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the switchlet enforces the pause of its Switch.
#
# The switchlet leaf from 050 (enrolled first if it is not) is stopped while the
# compiler writes a generation with a VRF. The Switch is paused, and the
# switchlet starts again, with --switchlet-commands and the group reboot in its
# write ceiling. It holds that generation, refuses a Reboot with reason
# SwitchPaused and still answers ShowVersion. A second VRF is held by the
# compiler. After the resume, one generation with both VRFs is applied and
# saved; the one that was held is never applied, and the refused Reboot does not
# run.
#
# If the pause does not work, the Reboot is still refused by the switchlet: it
# takes none in its first minutes (RecordUnavailable). The scenario fails then,
# and the switch stays up.
#
# At the end, also on failure, the Switch is resumed, the VRFs are deleted, and
# the switchlet runs as its ZTP script installed it. What is left is a LEFT ON
# line in scenarios/switch-pause-cleanup.log in the artifacts, and exit 78.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

vlab::require go
sl::require
sl::pick

P="vlab-068"
WRITTEN="Vrf068a" # in a generation written before the pause
HELD="Vrf068b"    # created while the switch is paused
REASON="vlab 068"
REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switch-pause-cleanup.log"

plugin="${VLAB_WORK_DIR}/kubectl-sonic"
vlab::log "building kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)
sonic() {
  "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" "$@"
}

set_paused() { # true|false
  kubectl patch switch "${SL_SW}" --type=merge -p "$(jq -n --argjson p "$1" --arg r "${REASON}" \
    '{spec: {paused: $p, pauseReason: (if $p then $r else null end)}}')" >/dev/null
}
marked() { [[ "$(sl::sc_field "${SL_SW}" '{.metadata.annotations.sonic\.k8c\.io/switch-paused}')" == "true" ]]; }
unmarked() { [[ -z "$(sl::sc_field "${SL_SW}" '{.metadata.annotations.sonic\.k8c\.io/switch-paused}')" ]]; }
configured_reason() { sl::sc_field "${SL_SW}" '{.status.conditions[?(@.type=="Configured")].reason}'; }
configured_generation() { sl::sc_field "${SL_SW}" '{.status.conditions[?(@.type=="Configured")].observedGeneration}'; }
command_field() { kubectl get switchcommand -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o jsonpath="{.status.$1}" 2>/dev/null || true; }
boot_id() { vlab::ssh "${SL_IP}" "cat /proc/sys/kernel/random/boot_id" | tr -d '\r'; }

# without_vrfs succeeds once the applied generation declares neither VRF.
without_vrfs() {
  local g a vrfs
  g="$(sl::sc_generation "${SL_SW}")"
  a="$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')"
  vrfs="$(sl::sc_field "${SL_SW}" '{.spec.vrfs[*].name}')"
  [[ -n "${g}" && "${a}" == "${g}" && " ${vrfs} " != *" ${WRITTEN} "* && " ${vrfs} " != *" ${HELD} "* ]] &&
    sl::vrf_absent "${SL_IP}" "${WRITTEN}" && sl::vrf_absent "${SL_IP}" "${HELD}"
}

left=0
left_on() {
  mkdir -p "${REPORT%/*}"
  vlab::log "LEFT ON ${SL_SW}: $*" 2>&1 | tee -a "${REPORT}" >&2
  left=1
}

cleanup() {
  local rc=$?
  trap - EXIT
  set +e
  kubectl delete switchvrf "${P}-a" "${P}-b" --ignore-not-found --wait=false >/dev/null 2>&1
  set_paused false || left_on "the pause. Manual step: kubectl patch switch ${SL_SW} --type merge -p '{\"spec\":{\"paused\":false}}'"
  sl::restore_switchlet ||
    left_on "a switchlet with the flags of this scenario, or none that is connected. Manual step on the switch: sudo rm -rf ${SL_DROPIN_DIR}; sudo systemctl daemon-reload; sudo systemctl restart ${SL_UNIT}"
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW}: an applied generation without ${WRITTEN} and ${HELD}" without_vrfs ||
    left_on "${WRITTEN} or ${HELD}, or a SwitchConfig generation that is not applied. Manual step: delete the SwitchVRFs ${P}-a and ${P}-b and wait until status.appliedGeneration of the SwitchConfig is its metadata.generation"
  ((left == 0)) || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}

sl::ensure_switchlet
for v in "${WRITTEN}" "${HELD}"; do
  sl::vrf_absent "${SL_IP}" "${v}" || vlab::die "${SL_SW}: VRF|${v} exists before the scenario"
done
without_vrfs || vlab::die "${SL_SW}: its SwitchConfig is not applied before the scenario"
vlab::sync_saved_config "${SL_IP}"
mapfile -t args < <(sl::switchlet_args)
mapfile -t args < <(sl::ceiling_args +reboot "${args[@]}")
((${#args[@]} > 1)) || vlab::die "${SL_SW}: the switchlet has no write ceiling to add reboot to"
trap cleanup EXIT

# A generation that the switchlet has not started when the pause arrives.
applied="$(sl::sc_generation "${SL_SW}")"
vlab::ssh "${SL_IP}" "sudo systemctl stop ${SL_UNIT}"
sl::vrf "${SL_SW}" "${P}-a" "${WRITTEN}"
sl::wait_sc_generation_after "${SL_SW}" "${applied}" || vlab::die "${SL_SW}: the compiler wrote no generation with ${WRITTEN}"
written="$(sl::sc_generation "${SL_SW}")"
set_paused true
vlab::wait_for 60 1 "the pause in the SwitchConfig of ${SL_SW}" marked || vlab::die "${SL_SW}: its SwitchConfig does not carry the pause"
[[ "$(sl::sc_generation "${SL_SW}")" == "${written}" ]] || vlab::die "${SL_SW}: the pause is a new SwitchConfig generation"

saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
since="$(vlab::ssh "${SL_IP}" "date -u +%Y-%m-%dT%H:%M:%SZ" | tr -d '\r')"
boot="$(boot_id)"
[[ -n "${boot}" ]] || vlab::die "${SL_SW}: cannot read the boot ID"
vlab::log "${SL_SW}: starting the switchlet on the paused switch"
sl::run_own "${args[@]}" -switchlet-commands || vlab::die "${SL_SW}: the switchlet did not reconnect"

generation_held() { [[ "$(configured_reason)" == "SwitchPaused" && "$(configured_generation)" == "${written}" ]]; }
vlab::wait_for 60 2 "${SL_SW} to report generation ${written} as held" generation_held ||
  vlab::die "${SL_SW}: Configured is $(configured_reason) for generation $(configured_generation), want SwitchPaused for ${written}"
enforced() { grep -E '^Pause enforced by the switch: +yes' <<<"$(sonic status "${SL_SW}")" >/dev/null; }
vlab::wait_for 60 2 "kubectl sonic status to show the pause as enforced" enforced ||
  vlab::die "${SL_SW}: kubectl sonic status does not show the pause as enforced: $(sonic status "${SL_SW}")"

# Commands: a Reboot is refused, a read runs.
if out="$(sonic reboot "${SL_SW}" --yes --wait 60s 2>&1)"; then
  vlab::die "${SL_SW}: kubectl sonic reboot succeeded on a paused switch: ${out}"
fi
refused="$(command_field requestID)"
[[ "$(command_field command)" == "Reboot" && "$(command_field phase)" == "Refused" && "$(command_field reason)" == "SwitchPaused" ]] ||
  vlab::die "${SL_SW}: the Reboot is $(command_field phase), reason $(command_field reason): ${out}"
[[ "$(command_field message)" == *"${REASON}"* ]] || vlab::die "${SL_SW}: the refusal does not name the pauseReason: $(command_field message)"
vlab::log "${SL_SW}: Reboot ${refused} refused with reason SwitchPaused"
out="$(sonic show "${SL_SW}" version --wait 60s 2>&1)" || vlab::die "${SL_SW}: ShowVersion did not run on the paused switch: ${out}"

# A change made while the switch is paused stays in the cluster.
sl::vrf "${SL_SW}" "${P}-b" "${HELD}"
compile_held() { [[ "$(sl::condition "${SL_SW}" Compiled reason)" == "SwitchPaused" ]]; }
vlab::wait_for 60 2 "the compiler to hold ${HELD}" compile_held ||
  vlab::die "${SL_SW}: Compiled is $(sl::condition "${SL_SW}" Compiled reason), want SwitchPaused"
sleep 45 # longer than the switchlet waits to look at a held generation again
[[ "$(sl::sc_generation "${SL_SW}")" == "${written}" ]] || vlab::die "${SL_SW}: a new generation was written for a paused switch"
[[ "$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')" == "${applied}" ]] || vlab::die "${SL_SW}: a generation was applied on a paused switch"
for v in "${WRITTEN}" "${HELD}"; do
  sl::vrf_absent "${SL_IP}" "${v}" || vlab::die "${SL_SW}: VRF|${v} reached the paused switch"
done
vlab::check_saved_config "${SL_IP}" "${saved}" || vlab::die "${SL_SW}: the saved configuration of the paused switch changed"
[[ "$(boot_id)" == "${boot}" ]] || vlab::die "${SL_SW}: the paused switch booted"
vlab::log "${SL_SW}: generation ${written} and ${HELD} are held, and nothing changed on the switch"

# The resume: one generation with both.
set_paused false
sl::wait_applied "${SL_SW}" "${written}" "${SL_SW}: the generation after the resume"
unmarked || vlab::die "${SL_SW}: its SwitchConfig still carries the pause"
now="$(sl::sc_generation "${SL_SW}")"
((now == written + 1)) || vlab::die "${SL_SW}: the resume wrote generation ${now}, want one after ${written}"
for v in "${WRITTEN}" "${HELD}"; do
  sl::vrf_exists "${SL_IP}" "${v}" || vlab::die "${SL_SW}: VRF|${v} is not in CONFIG_DB after the resume"
  vlab::ssh "${SL_IP}" "sudo grep -qF '\"${v}\"' /etc/sonic/config_db.json" || vlab::die "${SL_SW}: ${v} is not in the saved configuration"
done
object="$(vlab::object_name "${SL_SW}")"
log="$(sl::switchlet_log "${since}")"
grep -F "applying SwitchConfig ${SL_NAMESPACE}/${object} generation ${now} (" <<<"${log}" >/dev/null || vlab::die "${SL_SW}: the switchlet did not log generation ${now}"
! grep -F "applying SwitchConfig ${SL_NAMESPACE}/${object} generation ${written} (" <<<"${log}" >/dev/null ||
  vlab::die "${SL_SW}: the held generation ${written} was applied before ${now}"

# The refused Reboot does not run later.
sleep 15
[[ "$(boot_id)" == "${boot}" ]] || vlab::die "${SL_SW}: the switch booted after the resume"
! grep -F "running SwitchCommand ${refused}" <<<"$(sl::switchlet_log "${since}")" >/dev/null || vlab::die "${SL_SW}: the refused Reboot ${refused} ran after the resume"

vlab::log "PASS: ${SL_SW} held generation ${written} and refused a Reboot while paused, and applied generation ${now} after the resume"
