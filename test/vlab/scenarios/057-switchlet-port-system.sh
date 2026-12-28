#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: port and system settings through the switchlet (#276).
#
# What 044-port-adoption and 046-management-system check for push delivery,
# on the switchlet leaf from 050 (enrolled first if it is not):
#
# 1. A SwitchInterface adopts the MTU of a port without a link. A different
#    MTU is refused: the generation is rolled back, reported in
#    status.failedGeneration and not saved, and the next correct one is
#    applied. The port row never changes.
# 2. A SwitchSystem sets an NTP server: it is in CONFIG_DB, in chrony.conf,
#    in chronyd and in the saved configuration.
# 3. A generation changes the server and cuts the switch's path to
#    kube-apiserver, so the switchlet cannot confirm it by its status write.
#    It is rolled back at the deadline: the first server is back everywhere,
#    the second is nowhere, the saved configuration is unchanged, and the
#    switchlet reconnects and reports the rollback.
#
# The objects say the same as the SwitchConfig: SwitchInterface and
# SwitchSystem are Applied with an applied generation, and RolledBack with a
# rolled back one. The save goes through the config save lock in the
# switchlet's private host unit directory.
#
# A management change itself is not applied in the lab: the agent container's
# /etc/sonic is read-only (see sl::run_agent), and the scenario must not take
# the lab's own access to the switch away.
#
# The switchlet is restarted with host added to its write ceiling and with an
# empty host journal, as on a reprovisioned switch: 046 left the record of
# its push-delivered SwitchSystem there, which the switchlet does not take
# over. At the end the journal of before is put back and the switchlet is
# restarted as 050 left it. With VLAB_DELIVERY=switchlet nothing was delivered
# by push, and the host journal stays where it is. No host profile is known
# for the lab's SONiC image, so the ZTP script installs none and the
# switchlet's write ceiling does not have host; the scenario adds both.
#
# Needs VLAB_ENROLLMENT=1 (see 050), the manager with --allow-host-config
# (VLAB_DELIVERY=push) and the agent with -host-journal-dir and
# -host-unit-dir; skipped otherwise.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"
# shellcheck source=test/vlab/hostconfig.sh
source "${VLAB_DIR}/hostconfig.sh"

NTP_SERVER="192.0.2.125"
NTP_SERVER_2="192.0.2.126"
P="vlab-057"

sl::require
vlab::switchlet_lab || [[ " ${VLAB_MANAGER_ARGS} " == *" --allow-host-config "* ]] || vlab::skip "needs VLAB_MANAGER_ARGS with --allow-host-config"
sl::pick
# The helpers of hostconfig.sh use it.
ip="${SL_IP}"
sl::ensure_switchlet

mapfile -t args < <(sl::agent_args)
HOST_JOURNAL="$(sl::args_value host-journal-dir "${args[@]}")" || true
HOST_UNITS="$(sl::args_value host-unit-dir "${args[@]}")" || true
[[ -n "${HOST_JOURNAL}" && -n "${HOST_UNITS}" ]] ||
  vlab::skip "the agent on ${SL_SW} runs without -host-journal-dir or -host-unit-dir (set AGENT_ARGS for redeploy_agent.sh)"
mapfile -t host_args < <(sl::ceiling_args +host "${args[@]}")
((${#host_args[@]} > 0)) || vlab::skip "the agent on ${SL_SW} runs without -write-ceiling"

cdb() { sl::cdb "${SL_IP}" "$1"; }
row() { cdb "HGETALL 'PORT|${port}'"; }
sc() { sl::sc_field "${SL_SW}" "$1"; }
configured() { sc "{.status.conditions[?(@.type==\"Configured\")].$1}"; }
failed_after() { # GENERATION
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$1" && "$(sc '{.status.failedGeneration}')" == "${g}" ]]
}
dump() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "${SL_SW}" -o yaml >&2 || true
  sl::agent_log "" | tail -n 60 >&2 || true
}
manage() { # MTU
  kubectl patch switchinterface "${name}" --type merge -p "{\"spec\":{\"managementPolicy\":\"Manage\",\"mtu\":$1}}" >/dev/null
}
system_object() { # SERVER
  cat <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchSystem
metadata:
  name: ${P}-system
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  ntp:
    servers:
    - $1
YAML
}
# no_objects: the applied generation holds nothing of this scenario.
no_objects() {
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" && -z "$(sc '{.spec.system.ntp}')" ]] || return 1
  [[ -z "${name}" || -z "$(sc "{.spec.ports[?(@.name==\"${port}\")].mtu}")" ]] || return 1
  [[ -z "${cut_addr}" || "$(sc '{.spec.l3Interfaces[*].addresses[*]}')" != *"${cut_addr}"* ]]
}
connected() { sl::enrolled; }
# object KIND NAME STATUS/REASON: the object's Applied condition.
object() {
  [[ "$(kubectl get "$1" "$2" -o jsonpath='{.status.conditions[?(@.type=="Applied")].status}/{.status.conditions[?(@.type=="Applied")].reason}' 2>/dev/null)" == "$3" ]]
}
check_object() {
  vlab::wait_for 60 2 "$1 $2: Applied $3" object "$@" || {
    kubectl get "$1" "$2" -o yaml >&2 || true
    vlab::die "$1 $2 does not report Applied $3"
  }
}

name=""
port=""
cut_addr=""
restarted=0
journal_moved=0
profile_installed=0
ntp_sent=0
cleanup() {
  local rc=$? failed=0
  trap '' TERM INT HUP PIPE
  set +e
  # All objects go before the wait. The cut and the second server are only
  # ever in rolled-back generations.
  kubectl delete switchsystem "${P}-system" --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl delete switchl3interface "${P}-cut" --ignore-not-found --wait=false >/dev/null 2>&1
  if [[ -n "${name}" ]]; then
    kubectl patch switchinterface "${name}" --type merge -p '{"spec":{"managementPolicy":"Observe","mtu":null}}' >/dev/null 2>&1
  fi
  if ((restarted)); then
    if ! vlab::wait_for 420 5 "${SL_SW}: an applied generation without the scenario's objects" no_objects; then
      vlab::log "ERROR: ${SL_SW}: no generation without the scenario's objects was applied"
      dump
      failed=1
    fi
    if ((journal_moved)); then
      # The running agent keeps its own journal until it is replaced below.
      vlab::ssh "${SL_IP}" "if sudo test -d ${HOST_JOURNAL}.vlab-057; then sudo rm -rf ${HOST_JOURNAL} && sudo mv ${HOST_JOURNAL}.vlab-057 ${HOST_JOURNAL}; fi" || failed=1
    fi
    sl::start_switchlet
    vlab::wait_for 120 3 "${SL_SW}: the switchlet back without host writes" connected || failed=1
  fi
  if ((ntp_sent)); then
    # Deleting the object leaves the server on the switch; the lab has none.
    vlab::ssh "${SL_IP}" "sudo sonic-db-cli CONFIG_DB DEL 'NTP_SERVER|${NTP_SERVER}' 'NTP_SERVER|${NTP_SERVER_2}' >/dev/null; sudo systemctl restart chrony.service" || failed=1
    vlab::sync_saved_config "${SL_IP}" || failed=1
  fi
  if ((profile_installed)); then
    vlab::ssh "${SL_IP}" "sudo rm -f /etc/sonic/sonic-operator-host-profile.json" || failed=1
  fi
  if ((failed)) && { ((rc == 0)) || ((rc == VLAB_SKIP_CODE)); }; then
    exit 1
  fi
}
trap cleanup EXIT

others="$(kubectl get switchsystems -o json | jq -r --arg sw "${SL_SW}" '.items[] | select(.spec.switchRef.name == $sw) | .metadata.name')"
[[ -z "${others}" ]] || vlab::skip "${SL_SW} already has a SwitchSystem: ${others}"

# The port without a link that 044 uses.
port="$(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -1)"
[[ -n "${port}" ]] || vlab::die "${SL_SW}: no front-panel port"
mtu="$(cdb "HGET 'PORT|${port}' mtu")"
[[ "${mtu}" =~ ^[0-9]+$ ]] || vlab::die "${SL_SW}: ${port} has no configured MTU"
other=$((mtu == 9000 ? 8900 : 9000))
name="$(kubectl get switchinterfaces -o json | jq -r --arg sw "${SL_SW}" --arg port "${port}" \
  '.items[] | select(.spec.switchRef.name == $sw and .spec.nativeName == $port) | .metadata.name')"
[[ -n "${name}" ]] || vlab::die "${SL_SW}: no SwitchInterface for ${port}"

case "$(install_profile)" in
installed) profile_installed=1 ;;
present) vlab::log "${SL_SW}: keeps its own host profile" ;;
*) vlab::die "${SL_SW}: cannot install the host profile" ;;
esac

# The flags sl::start_switchlet restarts with at the end.
[[ -s "${SL_ARGS_FILE}" ]] || printf '%s\n' "${args[@]}" >"${SL_ARGS_FILE}"
vlab::log "${SL_SW}: restarting the switchlet with ${host_args[*]}"
restarted=1
if ! vlab::switchlet_lab; then
  journal_moved=1
  vlab::ssh "${SL_IP}" "sudo mv ${HOST_JOURNAL} ${HOST_JOURNAL}.vlab-057 && sudo install -d -m 0700 -o root -g root ${HOST_JOURNAL}"
fi
sl::run_agent "${host_args[@]}" -switchlet "-switchlet-serial-number=$(sl::serial)"
vlab::wait_for 120 3 "${SL_SW}: the switchlet to reconnect" connected || { dump; vlab::die "${SL_SW}: the switchlet did not reconnect with host writes"; }

vlab::sync_saved_config "${SL_IP}"
before="$(row)"

# 1. Port fields.
gen="$(sl::sc_generation "${SL_SW}")"
manage "${mtu}"
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: ${port} adopted with MTU ${mtu} by its switchlet"
[[ "$(row)" == "${before}" ]] || vlab::die "adopting ${port} changed it: $(row)"
check_object switchinterface "${name}" True/Applied

saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
gen="$(sl::sc_generation "${SL_SW}")"
manage "${other}"
vlab::wait_for 180 5 "MTU ${other} to be refused" failed_after "${gen}" || { dump; vlab::die "MTU ${other} on ${port} was not refused"; }
[[ "$(configured reason)" == "RolledBack" ]] || { dump; vlab::die "MTU ${other}: Configured reason $(configured reason), want RolledBack"; }
[[ "$(row)" == "${before}" ]] || vlab::die "the refused generation changed ${port}: $(row)"
vlab::check_saved_config "${SL_IP}" "${saved}" || vlab::die "the refused generation changed the saved configuration"
check_object switchinterface "${name}" False/RolledBack
vlab::log "MTU ${other} refused: $(configured message)"

gen="$(sl::sc_generation "${SL_SW}")"
manage "${mtu}"
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: the generation after the refusal"
[[ "$(row)" == "${before}" ]] || vlab::die "${port} changed: $(row)"

# 2. An NTP server.
keep_running_config
gen="$(sl::sc_generation "${SL_SW}")"
ntp_sent=1
system_object "${NTP_SERVER}" | kubectl apply -f - >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: NTP server ${NTP_SERVER} from its switchlet"
found="$(ntp_server_in "${NTP_SERVER}")"
[[ "${found}" == "db conf daemon saved" ]] || { dump; vlab::die "${SL_SW}: NTP server ${NTP_SERVER} applied, but found only in: ${found}"; }
check_running_config NTP_SERVER || vlab::die "the system generation changed CONFIG_DB beyond NTP_SERVER"
check_object switchsystem "${P}-system" True/Applied
units="$(vlab::ssh "${SL_IP}" "sudo stat -c '%a %U %F' ${HOST_UNITS} ${HOST_UNITS}/.config-save.lock" | tr -d '\r' | tr '\n' ';')"
[[ "${units}" == "700 root directory;600 root regular empty file;" ]] ||
  { dump; vlab::die "${SL_SW}: host unit directory and config save lock: ${units}"; }

# 3. A change of the server that cannot be confirmed: a front-panel address
# whose subnet covers kube-apiserver is more specific than eth0's route.
api="${VLAB_APISERVER_URL#*://}"
api="${api%%[:/]*}"
[[ "${api}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || vlab::die "kube-apiserver's address in ${VLAB_APISERVER_URL} is not an IPv4 address"
up=""
for p in $(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -rV); do
  if [[ "$(vlab::ssh "${SL_IP}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${p}' oper_status" </dev/null | tr -d '\r')" == "up" ]]; then
    up="${p}"
    break
  fi
done
[[ -n "${up}" ]] || vlab::die "${SL_SW}: no front-panel port that is up"
last="${api##*.}"
base=$((last & ~3))
host=$((base + 1))
((host != last)) || host=$((base + 2))
cut_addr="${api%.*}.${host}/30"

keep_running_config
saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
gen="$(sl::sc_generation "${SL_SW}")"
# The cut goes first in the stream, as in 046: the new server is then only
# ever sent together with the cut.
{
  cat <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${P}-cut
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  name: ${up}
  addresses: ["${cut_addr}"]
---
YAML
  system_object "${NTP_SERVER_2}"
} | kubectl apply -f - >/dev/null
vlab::log "${SL_SW}: NTP server ${NTP_SERVER_2} and ${cut_addr} on ${up} (cuts the path to kube-apiserver) in one generation"
both_rolled_back() {
  failed_after "${gen}" &&
    [[ "$(sc '{.spec.system.ntp.servers[*]}')" == "${NTP_SERVER_2}" ]] &&
    [[ "$(sc '{.spec.l3Interfaces[*].addresses[*]}')" == *"${cut_addr}"* ]]
}
vlab::wait_for 420 5 "the generation with the cut and ${NTP_SERVER_2} to be rolled back" both_rolled_back ||
  { dump; vlab::die "the unconfirmed generation with the cut and ${NTP_SERVER_2} was not rolled back"; }
[[ "$(configured reason)" == "RolledBack" ]] || { dump; vlab::die "the cut: Configured reason $(configured reason), want RolledBack"; }
vlab::wait_for 120 3 "${SL_SW}: the switchlet to reconnect after the rollback" connected || { dump; vlab::die "${SL_SW}: the switchlet did not reconnect after the rollback"; }
found="$(ntp_server_in "${NTP_SERVER}")"
[[ "${found}" == "db conf daemon saved" ]] || { dump; vlab::die "${SL_SW}: after the rollback NTP server ${NTP_SERVER} is only in: ${found}"; }
found="$(ntp_server_in "${NTP_SERVER_2}")"
[[ "${found}" == "- - - -" ]] || { dump; vlab::die "${SL_SW}: the rolled-back NTP server ${NTP_SERVER_2} is in: ${found}"; }
check_running_config || { dump; vlab::die "the rollback did not restore CONFIG_DB"; }
check_object switchsystem "${P}-system" False/RolledBack
vlab::check_saved_config "${SL_IP}" "${saved}" || { dump; vlab::die "the rolled-back generation changed the saved configuration"; }

vlab::log "PASS: ${SL_SW} adopts port fields and applies system settings from its switchlet, and rolls back an NTP change that cuts its path to kube-apiserver"
