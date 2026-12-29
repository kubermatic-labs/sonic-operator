#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: revocation.
#
# Open a watch on the SwitchConfig, the Secret and the SwitchCommand of the
# switchlet leaf from 050 (enrolled first if it is not) with its certificate,
# from the switch, and bump its spec.provisioningGeneration. The old identity
# loses its access at once: kube-apiserver refuses its certificate the switch's
# old and new SwitchConfig and Lease, and RBAC no longer grants it anything. The
# watches, which kube-apiserver does not end, show the objects of the old
# generation being deleted, and nothing of the next one, which has other
# objects: also not the change written after the revocation. That change never
# reaches the switch: not in CONFIG_DB, not in config_db.json, not applied. The
# switchlet stops renewing its Lease and logs the refusal, and the manager no
# longer reports SwitchletConnected True. The other lab switches are unaffected:
# they stay Ready and still apply a new generation.
#
# Then ZTP runs again in the window the bump opened: the switchlet re-enrolls
# as the next identity with its existing key, starts again for the objects of the new
# generation, and applies the change it missed. The old identity stays revoked.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

sl::require
sl::pick
P="vlab-060"
VRF="Vrf060"
VRF_OTHER="Vrf060other"

WATCHES="$(mktemp -d)"
watch_pids=()

cleanup() {
  set +e
  local pid
  for pid in "${watch_pids[@]}"; do kill "${pid}" 2>/dev/null; done
  rm -rf "${WATCHES}"
  kubectl delete switchvrf "${P}" "${P}-other" --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT

sl::ensure_switchlet
old_gen="$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration}')"
old_identity="$(sl::identity "${old_gen}")"
old_name="$(vlab::object_name "${SL_SW}")"
new_name="${SL_SW}-g$((old_gen + 1))"
other="${SL_OTHERS[0]}"
other_ip="$(kubectl get switch "${other}" -o jsonpath='{.spec.management.host}')"
other_state="$(sl::switch_field "${other}" '{.status.state}')"
! sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} exists before the scenario"
! sl::vrf_exists "${other_ip}" "${VRF_OTHER}" || vlab::die "${other}: VRF|${VRF_OTHER} exists before the scenario"

[[ "$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")")" == 200 ]] ||
  vlab::die "${SL_SW}: ${old_identity} cannot read its own SwitchConfig before the revocation"
can_i() { # VERB RESOURCE
  kubectl auth can-i "$1" "$2" -n "${SL_NAMESPACE}" --as "${old_identity}" --as-group "${SL_GROUP}" --as-group system:authenticated 2>/dev/null || true
}
[[ "$(can_i get "switchconfigs.sonic.k8c.io/${old_name}")" == yes ]] ||
  vlab::die "${SL_SW}: RBAC does not grant ${old_identity} its SwitchConfig before the revocation"

vlab::sync_saved_config "${SL_IP}"
saved="$(vlab::keep_saved_config "${SL_IP}")"

events() { # RESOURCE JQ-FILTER
  jq -r "$2" <"${WATCHES}/$1" 2>/dev/null || true
}
for r in switchconfigs switchcommands secrets; do
  path="/apis/sonic.k8c.io/v1alpha1/namespaces/${SL_NAMESPACE}/${r}"
  [[ "${r}" != secrets ]] || path="/api/v1/namespaces/${SL_NAMESPACE}/secrets"
  sl::watch_from_switch "${path}" "${old_name}" >"${WATCHES}/${r}" 2>"${WATCHES}/${r}.err" &
  watch_pids+=("$!")
done
watching() { grep -q '^ADDED$' <<<"$(events switchconfigs '.type')"; }
vlab::wait_for 60 2 "the watch of ${old_identity} on SwitchConfig ${old_name}" watching ||
  vlab::die "${SL_SW}: ${old_identity} cannot watch its SwitchConfig: $(cat "${WATCHES}/switchconfigs.err")"
since="$(vlab::ssh "${SL_IP}" "date -u +%Y-%m-%dT%H:%M:%SZ" | tr -d '\r')"

vlab::log "${SL_SW}: revoking ${old_identity} with spec.provisioningGeneration $((old_gen + 1))"
kubectl patch switch "${SL_SW}" --type=merge -p "{\"spec\": {\"provisioningGeneration\": $((old_gen + 1))}}" >/dev/null
revoked_at=${SECONDS}

# The certificate is refused at once, by every path.
refused() {
  local n
  for n in "${old_name}" "${new_name}"; do
    [[ "$(sl::api_status_from_switch "/apis/sonic.k8c.io/v1alpha1/namespaces/${SL_NAMESPACE}/switchconfigs/${n}")" == 403 ]] || return 1
    [[ "$(sl::api_status_from_switch "/apis/coordination.k8s.io/v1/namespaces/${SL_NAMESPACE}/leases/${n}")" == 403 ]] || return 1
  done
}
vlab::wait_for 30 2 "kube-apiserver to refuse ${old_identity}" refused ||
  vlab::die "${SL_SW}: ${old_identity} keeps its access $((SECONDS - revoked_at))s after the revocation"
vlab::log "${SL_SW}: kube-apiserver refuses ${old_identity} $((SECONDS - revoked_at))s after the revocation"
for n in "${old_name}" "${new_name}"; do
  for r in "get switchconfigs.sonic.k8c.io/${n}" "watch switchconfigs.sonic.k8c.io/${n}" "update leases.coordination.k8s.io/${n}" \
    "patch switchconfigs.sonic.k8c.io/${n} --subresource=status" "get secrets/${n}" "get switchcommands.sonic.k8c.io/${n}"; do
    # shellcheck disable=SC2086 # r is a verb, a resource and maybe a flag
    [[ "$(can_i ${r})" == no ]] || vlab::die "${SL_SW}: RBAC still grants ${old_identity}: ${r}"
  done
done
renewal="$(kubectl auth can-i get "certificatesigningrequests.certificates.k8s.io/sonic-switch-renewal-${SL_SW}" --as "${old_identity}" --as-group "${SL_GROUP}" 2>/dev/null || true)"
[[ "${renewal}" == no ]] || vlab::die "${SL_SW}: ${old_identity} can still read its renewal request"

# The objects of the old generation are deleted, and the open watch sees it.
named() { [[ "$(vlab::object_name "${SL_SW}")" == "${new_name}" ]]; }
vlab::wait_for 30 2 "the manager to name the new objects" named ||
  vlab::die "${SL_SW}: status.switchObjects names $(vlab::object_name "${SL_SW}"), want ${new_name}"
moved() {
  local n
  [[ -n "$(sl::sc_generation "${SL_SW}")" ]] || return 1
  n="$(kubectl get switchconfigs,switchcommands,secrets,leases -n "${SL_NAMESPACE}" --field-selector "metadata.name=${old_name}" -o name)" && [[ -z "${n}" ]]
}
vlab::wait_for 60 2 "the objects of ${old_name} to be deleted" moved ||
  vlab::die "${SL_SW}: there is no SwitchConfig ${new_name}, or objects named ${old_name} are left"
saw_deletion() { [[ "$(events switchconfigs '.type' | tail -n1)" == DELETED ]]; }
vlab::wait_for 30 2 "the watch of ${old_identity} to see SwitchConfig ${old_name} deleted" saw_deletion ||
  vlab::die "${SL_SW}: the watch did not see the deletion of SwitchConfig ${old_name}: $(events switchconfigs '.type + " " + .object.metadata.name')"

# The switchlet logs the refused Lease renewal, and the manager has no Lease of
# the new generation yet.
disconnected() { [[ "$(sl::condition "${SL_SW}" SwitchletConnected status)" != "True" ]]; }
vlab::wait_for 180 5 "the manager to report ${SL_SW} disconnected" disconnected ||
  vlab::die "${SL_SW}: SwitchletConnected is still $(sl::condition "${SL_SW}" SwitchletConnected reason) after the revocation"
vlab::log "${SL_SW}: SwitchletConnected $(sl::condition "${SL_SW}" SwitchletConnected status) ($(sl::condition "${SL_SW}" SwitchletConnected reason)): $(sl::condition "${SL_SW}" SwitchletConnected message)"
log_refused() { sl::switchlet_log "${since}" | grep -E "renewing Lease ${SL_NAMESPACE}/${old_name}: .*(forbidden|Forbidden)" | tail -n1 | grep .; }
vlab::wait_for 60 5 "the switchlet to log the refusal" log_refused >/dev/null ||
  vlab::die "${SL_SW}: the switchlet does not log that kube-apiserver refuses it"
line="$(log_refused)"
vlab::log "${SL_SW}: the switchlet logs: ${line}"

# A generation written after the revocation does not reach the switch.
gen="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}" "${VRF}"
sl::wait_sc_generation_after "${SL_SW}" "${gen}" || vlab::die "${SL_SW}: the compiler wrote no generation with ${VRF}"
missed="$(sl::sc_generation "${SL_SW}")"
# Longer than the transaction deadline (60s), so that a generation applied
# and rolled back would have shown.
sleep 90
sl::vrf_absent "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: the revoked switch received generation ${missed}: VRF|${VRF} is in CONFIG_DB"
applied="$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')"
[[ "${applied:-0}" == 0 ]] || vlab::die "${SL_SW}: SwitchConfig ${new_name} has appliedGeneration ${applied} without an enrolled switch"
if grep -q "applying SwitchConfig ${SL_NAMESPACE}/" <<<"$(sl::switchlet_log "${since}")"; then
  vlab::die "${SL_SW}: the revoked switchlet started applying a generation"
fi
# The watches are still open, and saw nothing after the deletion.
for pid in "${watch_pids[@]}"; do
  kill -0 "${pid}" 2>/dev/null || vlab::die "${SL_SW}: a watch of ${old_identity} ended before the check: $(cat "${WATCHES}"/*.err)"
done
for r in switchconfigs switchcommands secrets; do
  foreign="$(events "${r}" "select(.type != \"BOOKMARK\" and .object.metadata.name != \"${old_name}\") | .type + \" \" + (.object.metadata.name // .object.message // \"\")")"
  [[ -z "${foreign}" ]] || vlab::die "${SL_SW}: the watch of ${old_identity} on ${r} saw: ${foreign}"
  last="$(events "${r}" '.type' | tail -n1)"
  [[ -z "${last}" || "${last}" == DELETED ]] || vlab::die "${SL_SW}: the last event of the watch of ${old_identity} on ${r} is ${last}, want DELETED"
done
! grep -q "\"${VRF}\"" "${WATCHES}/switchconfigs" || vlab::die "${SL_SW}: the watch of ${old_identity} saw ${VRF}, which was written after the revocation"
vlab::log "${SL_SW}: the open watches of ${old_identity} saw ${old_name} deleted and nothing of ${new_name}"
vlab::check_saved_config "${SL_IP}" "${saved}" || vlab::die "${SL_SW}: config_db.json changed after the revocation"
vlab::log "${SL_SW}: generation ${missed} of ${new_name} did not reach the revoked switch"

# The other switches are unaffected.
[[ "$(sl::switch_field "${other}" '{.status.state}')" == "${other_state}" ]] ||
  vlab::die "${other}: state changed from ${other_state} to $(sl::switch_field "${other}" '{.status.state}')"
ogen="$(sl::sc_generation "${other}")"
sl::vrf "${other}" "${P}-other" "${VRF_OTHER}"
sl::wait_applied "${other}" "${ogen}" "${other}: generation with ${VRF_OTHER}"
sl::vrf_exists "${other_ip}" "${VRF_OTHER}" || vlab::die "${other}: VRF|${VRF_OTHER} is not in CONFIG_DB"
ogen="$(sl::sc_generation "${other}")"
kubectl delete switchvrf "${P}-other" --wait=false >/dev/null
sl::wait_applied "${other}" "${ogen}" "${other}: generation without ${VRF_OTHER}"
vlab::wait_for 60 2 "VRF|${VRF_OTHER} to go from ${other}" sl::vrf_absent "${other_ip}" "${VRF_OTHER}" ||
  vlab::die "${other}: VRF|${VRF_OTHER} is still in CONFIG_DB"
vlab::log "${other}: unaffected, applies new generations"

# Reprovisioning: ZTP in the window the bump opened gives the switch its
# next identity, which the running switchlet enrolls as.
sl::run_ztp "$((old_gen + 1))" || vlab::die "${SL_SW}: ZTP did not write the bootstrap of generation $((old_gen + 1))"
sl::wait_enrolled
sl::wait_applied "${SL_SW}" "$((missed - 1))" "${SL_SW}: the missed generation ${missed} after re-enrollment"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB after re-enrollment"
[[ "$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")")" == 200 ]] ||
  vlab::die "${SL_SW}: the new identity cannot read its SwitchConfig"
[[ "$(can_i get "switchconfigs.sonic.k8c.io/${new_name}")" == no ]] ||
  vlab::die "${SL_SW}: ${old_identity} regained access with the next identity"
grep -q "re-enrolling as $(sl::identity)" <<<"$(sl::switchlet_log "${since}")" ||
  vlab::log "${SL_SW}: note: the switchlet log does not show the re-enrollment message"

gen="$(sl::sc_generation "${SL_SW}")"
kubectl delete switchvrf "${P}" --wait=false >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation without ${VRF}"
vlab::wait_for 60 2 "VRF|${VRF} to go from ${SL_SW}" sl::vrf_absent "${SL_IP}" "${VRF}" ||
  vlab::die "${SL_SW}: VRF|${VRF} is still in CONFIG_DB"

vlab::log "PASS: revoking ${old_identity} cut its access at once and kept configuration from the switch; $(sl::identity) works"
