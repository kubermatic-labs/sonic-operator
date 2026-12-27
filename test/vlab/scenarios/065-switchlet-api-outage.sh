#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: an outage of kube-apiserver inside the confirm window.
#
# The switchlet leaf from 050 (enrolled first if it is not) applies a
# generation with a VRF. As soon as the VRF is in CONFIG_DB, kube-apiserver
# becomes unreachable from the switch, so that the switchlet cannot confirm
# the generation. It is rolled back at the deadline and never saved.
# kube-apiserver stays unreachable with the previous configuration restored:
# the attempt is inconclusive, and the generation is not latched and not
# applied again during the outage. Once kube-apiserver is reachable, the same
# generation is applied, confirmed and saved, without a change to the
# SwitchConfig.
#
# The outage is an iptables rule on the leaf that rejects connections to
# kube-apiserver. Everything else in the lab keeps its kube-apiserver. The
# switch removes the rule by itself after VLAB_OUTAGE_MAX seconds, also if the
# scenario is killed.
#
# If the rule cannot be removed, the scenario says so in a LEFT ON line of
# scenarios/switchlet-api-outage-cleanup.log in the artifacts and exits 78.
#
# Needs VLAB_ENROLLMENT=1 (see 050); skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

# Commit-confirm deadline of the agent (-transaction-deadline), and how long
# after it the attempt must be reported inconclusive: a confirmation in
# progress (30 s), the check after the rollback (30 s), and the restore.
: "${VLAB_TXN_DEADLINE:=60}"
: "${VLAB_OUTAGE_SLACK:=90}"
: "${VLAB_OUTAGE_MAX:=300}"

sl::require
sl::pick
P="vlab-065"
VRF="Vrf065"
REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-api-outage-cleanup.log"

api="${VLAB_APISERVER_URL#https://}"
api="${api%%/*}"
api_host="${api%:*}"
api_port="${api##*:}"
[[ "${api_host}" =~ ^[0-9.]+$ && "${api_port}" =~ ^[0-9]+$ ]] ||
  vlab::die "cannot tell kube-apiserver's IPv4 address and port from ${VLAB_APISERVER_URL}"
RULE="OUTPUT -d ${api_host}/32 -p tcp --dport ${api_port} -m comment --comment ${P} -j REJECT --reject-with tcp-reset"

# end_outage removes the rule; it succeeds only if the rule is gone.
end_outage() {
  # The bracket keeps pkill from matching the shell that runs it.
  vlab::ssh "${SL_IP}" "sudo pkill -f 'vlab-[0]65-outage' >/dev/null 2>&1 || true" || true
  vlab::ssh "${SL_IP}" "for _ in 1 2 3; do sudo iptables -w 10 -D ${RULE} 2>/dev/null || break; done; rules=\$(sudo iptables -w 10 -S OUTPUT) && ! grep -q -- '${P}' <<<\"\${rules}\""
}

cleanup() {
  local rc=$?
  set +e
  kubectl delete switchvrf "${P}" --ignore-not-found --wait=false >/dev/null 2>&1
  if ! end_outage; then
    mkdir -p "${REPORT%/*}"
    vlab::log "LEFT ON ${SL_SW}: the iptables rule with the comment ${P}, which cuts the switch from kube-apiserver. Manual step on the switch: sudo iptables -D ${RULE}" 2>&1 | tee -a "${REPORT}" >&2
    rc="${VLAB_UNCLEAN_CODE}"
  fi
  exit "${rc}"
}

sl::ensure_switchlet
! sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} exists before the scenario"
trap cleanup EXIT

# The certificate must outlive the outage and a renewal that failed in it.
cert_margin() {
  local end
  end="$(sl::cert_field -enddate | sed 's/^[^=]*=//')"
  [[ -n "${end}" ]] && (($(date -u -d "${end}" +%s) - $(date +%s) >= VLAB_TXN_DEADLINE + VLAB_OUTAGE_SLACK + 120))
}
vlab::wait_for 300 5 "a client certificate that outlives the outage" cert_margin ||
  vlab::die "${SL_SW}: the client certificate ends too soon ($(sl::cert_field -enddate))"

vlab::sync_saved_config "${SL_IP}"
saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
since="$(vlab::ssh "${SL_IP}" "date -u +%Y-%m-%dT%H:%M:%SZ" | tr -d '\r')"
gen_before="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}" "${VRF}"

# The switchlet checks kube-apiserver just before it applies, and confirms
# from 5 seconds after it verified: the outage starts in between.
if ! vlab::ssh "${SL_IP}" "sudo bash -s -- vlab-065-outage '${VRF}' '${VLAB_OUTAGE_MAX}' ${RULE}" <<'EOS'; then
set -eu
vrf="$2" max="$3"
shift 3
end=$((SECONDS + 240))
until [ "$(sonic-db-cli CONFIG_DB EXISTS "VRF|${vrf}")" = 1 ]; do
  [ "${SECONDS}" -lt "${end}" ] || { echo "VRF|${vrf} did not appear"; exit 1; }
  sleep 0.1
done
iptables -w 10 -I "$@"
setsid nohup bash -c 'sleep "$1"; shift; iptables -w 10 -D "$@"' vlab-065-outage "${max}" "$@" >/dev/null 2>&1 </dev/null &
EOS
  sl::agent_log "${since}" | tail -n 40 >&2
  vlab::die "${SL_SW}: the outage did not start"
fi
outage_at=${SECONDS}
gen="$(sl::sc_generation "${SL_SW}")"
[[ -n "${gen}" && "${gen}" != "${gen_before}" ]] || vlab::die "${SL_SW}: no new SwitchConfig generation with ${VRF}"
code="$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")" 2>/dev/null || true)"
[[ "${code}" == 000 ]] || vlab::die "${SL_SW}: kube-apiserver still answers the switch (${code})"
[[ "$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')" != "${gen}" ]] ||
  vlab::die "${SL_SW}: generation ${gen} was confirmed before the outage started; the scenario proves nothing"
vlab::log "${SL_SW}: generation ${gen} is applied and kube-apiserver is unreachable"

# Rolled back at the deadline, and not latched.
limit=$((VLAB_TXN_DEADLINE + VLAB_OUTAGE_SLACK))
inconclusive() { grep -F "/${gen}: inconclusive, not latched" <<<"$(sl::agent_log "${since}")" >/dev/null; }
if ! vlab::wait_for "${limit}" 3 "the attempt of generation ${gen} to end inconclusive" inconclusive; then
  sl::agent_log "${since}" | tail -n 40 >&2
  vlab::die "${SL_SW}: the agent did not report an inconclusive attempt"
fi
vlab::log "${SL_SW}: inconclusive $((SECONDS - outage_at))s after the outage started"
vlab::wait_for 15 1 "VRF|${VRF} to go from ${SL_SW}" sl::vrf_absent "${SL_IP}" "${VRF}" ||
  vlab::die "${SL_SW}: VRF|${VRF} is still in CONFIG_DB after the rollback"
vlab::check_saved_config "${SL_IP}" "${saved}" ||
  vlab::die "${SL_SW}: the saved configuration changed during the unconfirmed generation or its rollback"
sl::vrf_absent "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: generation ${gen} was applied again during the outage"

# The outage ends: the same generation is applied.
end_outage || vlab::die "${SL_SW}: cannot end the outage"
vlab::log "${SL_SW}: kube-apiserver is reachable again after $((SECONDS - outage_at))s"
sl::wait_applied "${SL_SW}" "${gen_before}" "${SL_SW}: generation with ${VRF} after the outage"
[[ "$(sl::sc_generation "${SL_SW}")" == "${gen}" ]] ||
  vlab::die "${SL_SW}: the SwitchConfig changed to generation $(sl::sc_generation "${SL_SW}") meanwhile; want generation ${gen} applied"
[[ "$(sl::sc_field "${SL_SW}" '{.status.failedGeneration}')" != "${gen}" ]] ||
  vlab::die "${SL_SW}: generation ${gen} is reported as failed"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB"
vlab::ssh "${SL_IP}" "sudo grep -qF '\"${VRF}\"' /etc/sonic/config_db.json" ||
  vlab::die "${SL_SW}: ${VRF} is not in the saved configuration"

kubectl delete switchvrf "${P}" --wait=false >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation without ${VRF}"
vlab::wait_for 60 2 "VRF|${VRF} to go from ${SL_SW}" sl::vrf_absent "${SL_IP}" "${VRF}" ||
  vlab::die "${SL_SW}: VRF|${VRF} is still in CONFIG_DB"
vlab::wait_for 60 2 "${SL_SW} to be connected" sl::connected "${SL_SW}" ||
  vlab::die "${SL_SW}: SwitchletConnected is $(sl::condition "${SL_SW}" SwitchletConnected reason) after the outage"

vlab::log "PASS: ${SL_SW} rolled generation ${gen} back during the outage and applied it afterwards"
