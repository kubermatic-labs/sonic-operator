#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the switch reboots.
#
# On the switchlet leaf from 050 (enrolled first if it is not):
#
# 1. A generation with a VRF is applied, confirmed and saved, and the leaf
#    reboots (SONiC's reboot command). Afterwards its running and its saved
#    configuration are those from before, the switchlet is connected with the
#    identity it had, without enrolling again, and it does not apply the
#    generation again. A following change is applied.
# 2. The leaf is reset without a shutdown or a sync (sysrq b) when a generation
#    with another VRF is applied and verified and not confirmed yet. kube-apiserver
#    is unreachable from the switchlet's first start after that, so that the
#    generation cannot be applied again before the checks: the leaf runs the
#    last confirmed configuration, the saved one did not change, the transaction
#    is rolled back with the reboot as its reason, and the generation is not
#    reported as applied. Once kube-apiserver is reachable, the same generation
#    is applied, confirmed and saved.
#
# kube-apiserver is cut off with a prohibit route on the leaf, which a drop-in
# of the switchlet's unit adds before the switchlet starts. The switch removes
# the route by itself after VLAB_REBOOT_HOLD seconds.
#
# What the scenario cannot put back is named in LEFT ON lines of
# scenarios/switchlet-reboot-cleanup.log in the artifacts, and it exits
# VLAB_UNCLEAN_CODE.
#
# vlab-scenario-timeout: 2700

# A && B || fail is meant: fail exits. check_running_config takes tables to
# leave out, and none are.
# shellcheck disable=SC2015,SC2119

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"
# shellcheck source=test/vlab/hostconfig.sh
source "${VLAB_DIR}/hostconfig.sh"

# How long the leaf may take to boot, and how long it is kept from
# kube-apiserver at most.
: "${VLAB_REBOOT_WAIT:=600}"
: "${VLAB_REBOOT_HOLD:=900}"

sl::require_leaf
# shellcheck disable=SC2034 # hostconfig.sh uses it
ip="${SL_IP}"
P="vlab-066"
VRF_SAVED="Vrf066a"
VRF_NEXT="Vrf066b"
VRF_RESET="Vrf066c"
EVIDENCE="/root/vlab-066-reset"
TXN_DIR="$(sl::flag_value transaction-journal-dir)" || vlab::die "${SL_SW}: the switchlet runs without -transaction-journal-dir"
api="$(sl::cut_target)" || vlab::die "cannot tell kube-apiserver's IPv4 address from ${VLAB_APISERVER_URL}"

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-reboot-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
held=""
unclean=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $1"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$1" >>"${REPORT}"
}

# on_leaf COMMAND runs a command that only reads, or that may run twice: it is
# repeated if the ssh session broke off (255).
on_leaf() {
  local out rc try
  for try in 1 2 3 4; do
    rc=0
    out="$(vlab::ssh "${SL_IP}" "$@" </dev/null 2>/dev/null)" || rc=$?
    ((rc == 255 && try < 4)) || break
    sleep 5
  done
  [[ -z "${out}" ]] || printf '%s\n' "${out//$'\r'/}"
  return "${rc}"
}
boot_id() { on_leaf "cat /proc/sys/kernel/random/boot_id"; }
sc() { sl::sc_field "${SL_SW}" "$1"; }
# boot_log prints what the switchlet and the watchdog logged since the leaf
# booted.
boot_log() { on_leaf "sudo journalctl --no-pager -o cat -b -u ${SL_UNIT} -u sonic-operator-host-recovery.service"; }
in_boot_log() { grep -qE -- "$1" <<<"$(boot_log)"; }
# journal FIELD... prints a field of the transaction journal, or nothing.
journal() {
  on_leaf "sudo python3 -c 'import json, sys
v = json.load(open(sys.argv[1]))
for k in sys.argv[2:]: v = (v or {}).get(k)
print(\"\" if v is None else v)' ${TXN_DIR}/journal.json $*"
}
fail() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o yaml >&2 || true
  boot_log | tail -n 60 >&2 || true
  vlab::die "$*"
}
saved_has() { on_leaf "sudo grep -qF '\"$1\"' /etc/sonic/config_db.json"; }

# wait_booted OLD waits until the leaf runs another boot than OLD, SONiC has
# loaded its configuration, and it has configured the management interface, which
# cuts ssh sessions.
wait_booted() {
  # shellcheck disable=SC2329 # called by vlab::wait_for
  booted() {
    local state
    state="$(vlab::ssh "${SL_IP}" "bash -s" <<'EOF' 2>/dev/null
cat /proc/sys/kernel/random/boot_id
sonic-db-cli CONFIG_DB GET CONFIG_DB_INITIALIZED
u=interfaces-config.service
[ "$(systemctl show -p ExecMainExitTimestampMonotonic --value "$u")" != 0 ] && [ "$(systemctl show -p ActiveState --value "$u")" != activating ] && echo network
EOF
    )" || return 1
    [[ "$(tr -d '\r' <<<"${state}" | tr '\n' ' ')" =~ ^([0-9a-f-]{36})\ 1\ network\ $ && "${BASH_REMATCH[1]}" != "$1" ]]
  }
  vlab::wait_for "${VLAB_REBOOT_WAIT}" 5 "${SL_SW} to boot" booted "$1" || vlab::die "${SL_SW} did not come back"
}
# lease_after SECONDS succeeds once the switchlet renewed its Lease after that
# time: the manager may still report the connection from before the reboot.
lease_after() {
  local at
  at="$(kubectl get lease -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o jsonpath='{.spec.renewTime}' 2>/dev/null)"
  [[ -n "${at}" ]] && (($(date -u -d "${at}" +%s) > $1)) && sl::switchlet_ok
}

# release_hold gives the leaf kube-apiserver back; it succeeds only if the
# route and the drop-in are gone.
release_hold() {
  vlab::ssh "${SL_IP}" "sudo bash -s -- '${api}' '${SL_DROPIN_DIR}'" <<'EOF'
set -eu
rm -rf -- "$2"
systemctl daemon-reload
ip route del prohibit "$1/32" 2>/dev/null || true
[ -z "$(ip route show type prohibit "$1/32")" ]
EOF
}

cleanup() {
  local rc=$?
  trap '' TERM INT HUP PIPE
  set +e
  if [[ -n "${held}" ]] && ! vlab::wait_for 300 10 "${SL_SW} to get kube-apiserver back" release_hold; then
    left "a prohibit route to kube-apiserver, or the drop-in that adds it. Manual step on the switch: sudo rm -rf ${SL_DROPIN_DIR}; sudo systemctl daemon-reload; sudo ip route del prohibit ${api}/32"
  fi
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  on_leaf "sudo journalctl --no-pager -u ${SL_UNIT} -u sonic-operator-host-recovery.service" >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/reboot.log"
  kubectl delete switchvrf "${P}-saved" "${P}-next" "${P}-reset" --ignore-not-found --wait=false >/dev/null 2>&1
  on_leaf "sudo rm -f ${EVIDENCE}"
  if ! vlab::wait_for 300 5 "the switchlet on ${SL_SW}" sl::switchlet_ok; then
    left "its switchlet is not connected. Manual step: read the switchlet's log, and enroll the leaf again with 050, or recreate the lab if the switch does not answer"
  fi
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}

for vrf in "${VRF_SAVED}" "${VRF_NEXT}" "${VRF_RESET}"; do
  sl::vrf_absent "${SL_IP}" "${vrf}" || vlab::die "${SL_SW}: VRF|${vrf} exists before the scenario"
done
[[ "$(on_leaf "sudo test -e ${SL_DROPIN_DIR} && echo yes || echo no")" == no ]] || vlab::die "${SL_SW}: ${SL_DROPIN_DIR} exists before the scenario"
trap cleanup EXIT

# 1. A reboot with everything confirmed and saved.
vlab::sync_saved_config "${SL_IP}"
before="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}-saved" "${VRF_SAVED}"
sl::wait_applied "${SL_SW}" "${before}" "1. ${SL_SW}: generation with ${VRF_SAVED}"
saved_has "${VRF_SAVED}" || fail "${SL_SW}: ${VRF_SAVED} is not in the saved configuration"
# A certificate that expires while the switch is down needs a new provisioning
# window, by design; the lab's live for minutes.
cert_margin() {
  local end
  end="$(sl::cert_field -enddate | sed 's/^[^=]*=//')"
  [[ -n "${end}" ]] && (($(date -u -d "${end}" +%s) - $(date +%s) >= 480))
}
vlab::wait_for 400 5 "a client certificate that outlives the reboot" cert_margin ||
  vlab::die "${SL_SW}: the client certificate ends too soon ($(sl::cert_field -enddate))"
# identity: the enrollment that must survive the reboot.
identity() {
  printf '%s %s\n' "$(sl::cert_cn)" "$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration} {.status.enrolledProvisioningGeneration}')"
}
keep_running_config
saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
generation="$(sl::sc_generation "${SL_SW}")"
[[ "$(sc '{.status.appliedGeneration}')" == "${generation}" ]] || vlab::die "${SL_SW}: generation ${generation} is not applied"
enrolled="$(identity)"
serial="$(sl::cert_field -serial)"
boot="$(boot_id)"
[[ -n "${boot}" && -n "${serial}" ]] || vlab::die "${SL_SW}: cannot read the boot ID or the certificate"
vlab::log "1. ${SL_SW}: rebooting with generation ${generation} confirmed and saved"
start=${SECONDS}
vlab::ssh "${SL_IP}" "sudo sh -c 'nohup setsid reboot >/var/log/vlab-066-reboot.log 2>&1 </dev/null &'" || true
wait_booted "${boot}"
booted_at="$(date +%s)"
vlab::log "1. ${SL_SW}: booted after $((SECONDS - start))s"
vlab::wait_for 300 5 "the switchlet on ${SL_SW} to connect after the reboot" lease_after "${booted_at}" ||
  fail "${SL_SW}: the switchlet did not connect after the reboot"
vlab::log "1. ${SL_SW}: the switchlet is connected $((SECONDS - start))s after the reboot command"
# It has read its SwitchConfig by then; give a needless apply time to show.
sleep 30
[[ "$(identity)" == "${enrolled}" ]] || fail "${SL_SW}: the identity changed from '${enrolled}' to '$(identity)'"
! in_boot_log 'enrollment request|enrolled as|re-enroll' || fail "${SL_SW}: the switchlet enrolled again after the reboot"
if [[ "$(sl::cert_field -serial)" != "${serial}" ]]; then
  in_boot_log 'client certificate renewed' || fail "${SL_SW}: another client certificate without a renewal"
fi
[[ "$(sl::sc_generation "${SL_SW}")" == "${generation}" ]] || fail "${SL_SW}: the reboot changed the SwitchConfig to generation $(sl::sc_generation "${SL_SW}")"
! in_boot_log 'applying SwitchConfig|rolling back' || fail "${SL_SW}: the switchlet applied or rolled back a generation after the reboot"
[[ "$(sc '{.status.appliedGeneration}')" == "${generation}" && "$(sc '{.status.conditions[?(@.type=="Configured")].status}')" == True ]] ||
  fail "${SL_SW}: generation ${generation} is not reported as applied after the reboot"
vlab::check_saved_config "${SL_IP}" "${saved}" || fail "${SL_SW}: the reboot changed the saved configuration"
check_running_config || fail "${SL_SW}: the running configuration differs from the one before the reboot"
vlab::log "1. ${SL_SW}: configuration, identity and applied generation are those from before the reboot"
sl::vrf "${SL_SW}" "${P}-next" "${VRF_NEXT}"
sl::wait_applied "${SL_SW}" "${generation}" "1. ${SL_SW}: generation with ${VRF_NEXT} after the reboot"
sl::vrf_exists "${SL_IP}" "${VRF_NEXT}" && saved_has "${VRF_NEXT}" || fail "${SL_SW}: ${VRF_NEXT} is not in CONFIG_DB and config_db.json"

# 2. A reset between the verification and the confirmation. The switchlet
# confirms from 5 seconds after it verified.
vlab::wait_for 400 5 "a client certificate that outlives the reset" cert_margin ||
  vlab::die "${SL_SW}: the client certificate ends too soon ($(sl::cert_field -enddate))"
confirmed="$(sl::sc_generation "${SL_SW}")"
keep_running_config
saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
boot="$(boot_id)"
held=yes
vlab::ssh "${SL_IP}" "sudo bash -s -- '${api}' '${SL_DROPIN_DIR}' '${VLAB_REBOOT_HOLD}' '${EVIDENCE}'" <<'EOF' || vlab::die "${SL_SW}: the drop-in was not written"
set -eu
rm -f -- "$4"
install -d -m 0755 "$2"
cat >"$2/vlab-066.conf" <<UNIT
[Service]
ExecStartPre=/bin/sh -c 'ip route replace prohibit $1/32 && systemd-run --on-active=$3 ip route del prohibit $1/32'
UNIT
systemctl daemon-reload
# The reset does not write anything back.
sync
EOF
sl::vrf "${SL_SW}" "${P}-reset" "${VRF_RESET}"
vlab::log "2. ${SL_SW}: resetting it once ${VRF_RESET} is applied and not confirmed"
start=${SECONDS}
# The session ends with the reset; the evidence says what the switch did.
vlab::ssh "${SL_IP}" "sudo bash -s -- '${TXN_DIR}/journal.json' '${VRF_RESET}' '${EVIDENCE}'" <<'EOF' || true
set -eu
end=$((SECONDS + 300))
until grep -q '"phase":"Verified"' "$1" 2>/dev/null && [ "$(sonic-db-cli CONFIG_DB EXISTS "VRF|$2")" = 1 ]; do
  [ "${SECONDS}" -lt "${end}" ] || { echo "no verified transaction with $2" >&2; exit 1; }
  sleep 0.1
done
saved=unsaved
if grep -qF "\"$2\"" /etc/sonic/config_db.json; then saved=saved; fi
# Read last: the generation was still not confirmed then.
grep -o '"phase":"[A-Za-z]*"' "$1" | tr '\n' ' ' >"$3"
echo "${saved}" >>"$3"
sync -- "$3"
echo b >/proc/sysrq-trigger
EOF
wait_booted "${boot}"
vlab::log "2. ${SL_SW}: reset and booted after $((SECONDS - start))s"
evidence="$(on_leaf "sudo cat ${EVIDENCE}")" || true
[[ "${evidence}" == '"phase":"Verified" unsaved' ]] || fail "${SL_SW}: it was not reset with an unconfirmed generation: ${evidence:-no evidence}"
generation="$(sl::sc_generation "${SL_SW}")"
[[ "${generation}" != "${confirmed}" ]] || fail "${SL_SW}: no new generation with ${VRF_RESET}"

# The switchlet runs, and cannot apply anything yet.
switchlet_started() { [[ "$(on_leaf "systemctl is-active ${SL_UNIT}")" == active ]]; }
vlab::wait_for 300 3 "the switchlet's service after the reset" switchlet_started || fail "${SL_SW}: the switchlet does not run after the reset"
code="$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")" 2>/dev/null || true)"
[[ "${code}" == 000 ]] || fail "${SL_SW}: kube-apiserver answers the switch (${code}); the scenario proves nothing"
rolled_back() { in_boot_log "for generation .*/${generation}: rolled back" && [[ -z "$(journal entry)" ]]; }
vlab::wait_for 180 3 "the rollback of generation ${generation}" rolled_back || fail "${SL_SW}: generation ${generation} was not rolled back after the reset"
in_boot_log "for generation .*/${generation}: rolling back: switch rebooted during phase Verified \(attempt 1 of [0-9]+\)" ||
  fail "${SL_SW}: the rollback does not name the reboot"
sl::vrf_absent "${SL_IP}" "${VRF_RESET}" || fail "${SL_SW}: the unconfirmed ${VRF_RESET} is in CONFIG_DB after the reset"
vlab::check_saved_config "${SL_IP}" "${saved}" || fail "${SL_SW}: the saved configuration changed with the unconfirmed generation"
check_running_config || fail "${SL_SW}: the running configuration is not the last confirmed one"
[[ "$(journal applied number)" == "${confirmed}" ]] || fail "${SL_SW}: the journal has generation $(journal applied number) as applied, want ${confirmed}"
[[ "$(sc '{.status.appliedGeneration}')" == "${confirmed}" ]] || fail "${SL_SW}: generation $(sc '{.status.appliedGeneration}') is reported as applied, want ${confirmed}"
! in_boot_log 'applying SwitchConfig' || fail "${SL_SW}: a generation was applied before the checks were done"
vlab::log "2. ${SL_SW}: runs generation ${confirmed}; $(boot_log | grep -oE 'rolling back: switch rebooted.*' | head -n 1)"

release_hold || fail "${SL_SW}: cannot give it kube-apiserver back"
held=""
sl::wait_applied "${SL_SW}" "${confirmed}" "2. ${SL_SW}: generation with ${VRF_RESET} after the reset"
[[ "$(sl::sc_generation "${SL_SW}")" == "${generation}" ]] || fail "${SL_SW}: the SwitchConfig changed to generation $(sl::sc_generation "${SL_SW}") meanwhile; want ${generation} applied"
[[ "$(sc '{.status.failedGeneration}')" != "${generation}" ]] || fail "${SL_SW}: generation ${generation} is reported as failed"
in_boot_log "applying SwitchConfig .* generation ${generation} " || fail "${SL_SW}: the log does not show that generation ${generation} was applied again"
sl::vrf_exists "${SL_IP}" "${VRF_RESET}" && saved_has "${VRF_RESET}" || fail "${SL_SW}: ${VRF_RESET} is not in CONFIG_DB and config_db.json"
[[ "$(identity)" == "${enrolled}" ]] || fail "${SL_SW}: the identity changed from '${enrolled}' to '$(identity)'"

kubectl delete switchvrf "${P}-saved" "${P}-next" "${P}-reset" --wait=false >/dev/null
gone() { sl::vrf_absent "${SL_IP}" "${VRF_SAVED}" && sl::vrf_absent "${SL_IP}" "${VRF_NEXT}" && sl::vrf_absent "${SL_IP}" "${VRF_RESET}"; }
sl::wait_applied "${SL_SW}" "${generation}" "${SL_SW}: generation without the scenario's VRFs"
vlab::wait_for 120 3 "the scenario's VRFs to go from ${SL_SW}" gone || fail "${SL_SW}: a VRF of the scenario is still in CONFIG_DB"

vlab::log "PASS: ${SL_SW} kept its configuration and identity through a reboot, and rolled generation ${generation} back after a reset before its confirmation and applied it again"
