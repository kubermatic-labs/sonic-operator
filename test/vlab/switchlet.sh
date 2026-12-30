#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Helpers of the scenarios that talk to the switchlet on a switch. Source it
# after lib.sh.
#
# Every switch runs the switchlet its generated ZTP script installed as a
# systemd service (up.sh enrolls them). sl::run_switchlet changes the flags with a
# systemd drop-in, which sl::restore_switchlet removes again, and sl::first_boot
# emulates a reinstallation: what the ZTP script installed is removed first
# (sl::uninstall).
#
# Lab plumbing, all of it lab-only (see up.sh):
#
# - The manager runs on the host under its ServiceAccount with
#   --enable-enrollment, generated ZTP and the provisioning server on the
#   kind network's gateway address, which the switches reach; the CSR
#   approver runs next to it under its own ServiceAccount.
# - The switches reach kube-apiserver at the kind control plane's address
#   on the kind network, which its serving certificate names.
# - "First boot" is emulated: the switch fetches its generated ZTP script
#   from the provisioning server and runs it (it installs the switchlet and
#   the rollback watchdog, writes the enrollment bootstrap and sets the
#   hostname, which is set to the one the switch has). The lab's SONiC image
#   has no ZTP service of ours, and the switch is not reinstalled: its
#   configuration stays.
# - The switch's serial number is a lab value (SONiC-VS has none), given to
#   the switchlet with --switchlet-serial-number; its MAC address is read from
#   eth0 by the switchlet, as in production.
#
# Nothing here prints a join token, a private key or a bearer token. The
# token is read into a shell variable only where a scenario uses it, and
# sl::check_no_secrets fails a scenario if one reached a log.

# The scenarios use these too.
# shellcheck disable=SC2034
SL_NAMESPACE="sonic-switches"
SL_BOOTSTRAP="/etc/sonic-operator/enrollment/bootstrap.json"
SL_CREDENTIALS_DIR="/var/lib/sonic-operator/switchlet"
# shellcheck disable=SC2034
SL_GROUP="sonic-operator:switches"
# What the generated ZTP script installs.
SL_UNIT="sonic-operator-switchlet.service"
SL_BINARY="/usr/local/sbin/sonic-operator-switchlet"
SL_UNIT_FILE="/etc/systemd/system/${SL_UNIT}"
SL_DROPIN_DIR="${SL_UNIT_FILE}.d"
# Everything a reinstallation takes away: the files the script writes, its
# records, the drop-in, and the state of the switchlet, the watchdog and, with
# VLAB_SWITCHLET_UPGRADE=1, the artifact supervisor.
: "${SL_INSTALLED_FILES:=${SL_BINARY} ${SL_UNIT_FILE} ${SL_DROPIN_DIR} /usr/local/sbin/sonic-operator-host-recovery /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer /etc/sonic/sonic-operator-host-recovery.json ${SL_BOOTSTRAP} ${SL_CREDENTIALS_DIR} /var/lib/sonic-operator/ztp-installed /var/lib/sonic-operator/ztp-restart-switchlet /usr/local/sbin/sonic-operator-artifact-supervisor /etc/systemd/system/sonic-operator-artifact-supervisor.service /etc/sonic-operator-switchlet/artifact-baseline.json /var/lib/sonic-operator/ztp-restart-supervisor}"
: "${SL_INSTALLED_STATE:=/host/sonic-operator-transaction-journal /host/sonic-operator-network-journal /host/sonic-operator-host-journal /host/sonic-operator-switchconfig-ownership /host/sonic-operator-artifacts}"

# Prints the lab serial number in place of the program SONiC-VS lacks.
: "${SL_SERIAL_STUB:=/usr/local/bin/decode-syseeprom}"

# sl::require skips the scenario unless the manager compiles SwitchConfigs, and
# reads the addresses up.sh recorded.
sl::require() {
  [[ -s "${VLAB_ENROLLMENT_ENV}" ]] || vlab::die "no ${VLAB_ENROLLMENT_ENV}: bring the lab up with up.sh"
  [[ " ${VLAB_MANAGER_ARGS} " == *" --enable-switchconfig-compiler "* ]] ||
    vlab::skip "needs VLAB_MANAGER_ARGS with --enable-switchconfig-compiler"
  vlab::pid_running "${VLAB_APPROVER_PID}" || vlab::die "the CSR approver is not running (${VLAB_APPROVER_LOG})"
  # shellcheck disable=SC1090
  source "${VLAB_ENROLLMENT_ENV}"
  [[ -n "${VLAB_PROVISIONING_URL:-}" && -n "${VLAB_APISERVER_URL:-}" ]] || vlab::die "${VLAB_ENROLLMENT_ENV} is incomplete"
}

# sl::pick sets SL_SW and SL_IP to the lab leaf the scenarios use, and
# SL_OTHERS to every other lab switch.
sl::pick() {
  local s
  mapfile -t _sl_all < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
  ((${#_sl_all[@]} > 1)) || vlab::die "the switchlet scenarios need at least two lab switches"
  SL_SW=""
  for s in "${_sl_all[@]}"; do
    if [[ -z "${SL_SW}" && "${s}" == *leaf* ]]; then
      SL_SW="${s}"
    fi
  done
  [[ -n "${SL_SW}" ]] || SL_SW="${_sl_all[0]}"
  SL_OTHERS=()
  for s in "${_sl_all[@]}"; do
    [[ "${s}" == "${SL_SW}" ]] || SL_OTHERS+=("${s}")
  done
  sl::use "${SL_SW}"
}

# sl::use SWITCH makes the helpers work on SWITCH.
sl::use() {
  SL_SW="$1"
  SL_IP="$(kubectl get switch "${SL_SW}" -o jsonpath='{.spec.management.host}')"
  [[ -n "${SL_IP}" ]] || vlab::die "${SL_SW}: no management host"
}

# sl::require_leaf is sl::require for the scenarios that only need a switch
# that applies its SwitchConfig: it also picks the leaf (sl::pick), whose
# switchlet is enrolled if it is not.
sl::require_leaf() {
  sl::require
  sl::pick
  sl::ensure_switchlet
}

# sl::args_value FLAG ARGS... prints the value of -FLAG in ARGS, given as
# "-FLAG VALUE", "-FLAG=VALUE" or either with two dashes; an empty line for a
# flag without a value. It fails if ARGS do not have the flag.
sl::args_value() {
  local flag="$1" value="" found=""
  shift
  while (($# > 0)); do
    case "$1" in
    "-${flag}="* | "--${flag}="*) value="${1#*=}" found=1 ;;
    "-${flag}" | "--${flag}")
      found=1 value=""
      [[ "${2:-}" == -* ]] || value="${2:-}"
      ;;
    esac
    shift
  done
  [[ -n "${found}" ]] || return 1
  printf '%s\n' "${value}"
}

# sl::flag_value FLAG prints the value of the flag of the switchlet on SL_IP;
# sl::has_flag FLAG succeeds if it has the flag.
sl::flag_value() {
  local -a args
  mapfile -t args < <(sl::switchlet_args)
  sl::args_value "$1" "${args[@]}"
}
sl::has_flag() { sl::flag_value "$1" >/dev/null; }

# sl::ceiling_args CEILING ARGS... prints ARGS, one per line, with the write
# ceiling CEILING; "+KIND" adds KIND to the one in ARGS. It fails if ARGS
# have no write ceiling to add to.
sl::ceiling_args() {
  local want="$1" have
  shift
  if [[ "${want}" == +* ]]; then
    have="$(sl::args_value write-ceiling "$@")" || return 1
    case ",${have}," in *",${want#+},"*) want="${have}" ;; *) want="${have},${want#+}" ;; esac
  fi
  printf -- '-write-ceiling=%s\n' "${want}"
  while (($# > 0)); do
    case "$1" in
    -write-ceiling=* | --write-ceiling=*) ;;
    -write-ceiling | --write-ceiling) shift ;;
    *) printf '%s\n' "$1" ;;
    esac
    shift
  done
}

# sl::switchlet_ok succeeds while the switchlet on SL_IP runs and is enrolled and
# connected.
sl::switchlet_ok() {
  vlab::ssh "${SL_IP}" "systemctl is-active --quiet ${SL_UNIT}" && sl::enrolled
}

# sl::cut_target prints the IPv4 address SL_SW must reach for a generation to
# be confirmed: that of kube-apiserver.
sl::cut_target() {
  local addr
  addr="${VLAB_APISERVER_URL#*://}"
  addr="${addr%%[:/]*}"
  [[ "${addr}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  printf '%s\n' "${addr}"
}

# sl::cut_prefix ADDRESS prints another host address of the /30 of ADDRESS,
# with its length. On a front-panel port it makes a route that is more
# specific than eth0's.
sl::cut_prefix() {
  local last="${1##*.}" base host
  base=$((last & ~3))
  host=$((base + 1))
  ((host != last)) || host=$((base + 2))
  printf '%s.%s/30\n' "${1%.*}" "${host}"
}

# sl::path_ok succeeds while SL_SW reaches what sl::cut_target names. SSH from
# the lab host to a switch does not depend on the path to kube-apiserver.
sl::path_ok() {
  [[ "$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")" 2>/dev/null)" == 200 ]]
}

# sl::up_port prints the last front-panel port of SL_SW that is up: it has no
# lab link.
sl::up_port() {
  local p
  while read -r p; do
    if [[ "$(vlab::ssh "${SL_IP}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${p}' oper_status" </dev/null | tr -d '\r')" == "up" ]]; then
      printf '%s\n' "${p}"
      return
    fi
  done < <(sl::cdb "${SL_IP}" "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -rV)
  return 1
}

sl::switch_field() { kubectl get switch "${1:-${SL_SW}}" -o jsonpath="$2" 2>/dev/null || true; }
sl::sc_field() { kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "$1")" -o jsonpath="$2" 2>/dev/null || true; }
sl::condition() { # SWITCH TYPE FIELD
  sl::switch_field "$1" "{.status.conditions[?(@.type==\"$2\")].$3}"
}
sl::cdb() { vlab::ssh "$1" "sonic-db-cli CONFIG_DB $2" | tr -d '\r'; }
sl::vrf_exists() { [[ "$(sl::cdb "$1" "EXISTS 'VRF|$2'")" == "1" ]]; }
sl::vrf_absent() { [[ "$(sl::cdb "$1" "EXISTS 'VRF|$2'")" == "0" ]]; }

# sl::identity [GENERATION] prints the switch identity of SL_SW at the
# generation (default: the current spec.provisioningGeneration).
sl::identity() {
  local uid gen
  uid="$(sl::switch_field "${SL_SW}" '{.metadata.uid}')"
  gen="${1:-$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration}')}"
  printf 'switch:%s:%s:%s\n' "${SL_SW}" "$(printf '%s' "${uid}" | sha256sum | cut -c1-12)" "${gen}"
}

# sl::raw_args prints every flag of the switchlet that runs on SL_IP, one per
# line.
sl::raw_args() {
  vlab::ssh "${SL_IP}" "sudo cat /proc/\$(systemctl show -p MainPID --value ${SL_UNIT})/cmdline" | tr '\0' '\n' | sed 1d |
    tr -d '\r' | sed '/^$/d'
}

# sl::switchlet_args prints the same without the flags sl::run_own adds.
sl::switchlet_args() {
  local -a args
  mapfile -t args < <(sl::raw_args)
  local i
  for ((i = 0; i < ${#args[@]}; i++)); do
    case "${args[i]}" in
    -switchlet-serial-number | --switchlet-serial-number) i=$((i + 1)) ;;
    -switchlet | --switchlet | -switchlet-serial-number=* | --switchlet-serial-number=*) ;;
    *) printf '%s\n' "${args[i]}" ;;
    esac
  done
}

# sl::run_switchlet [ARGS...] restarts the installed switchlet on SL_IP with
# ARGS instead of the flags of its unit, through a drop-in; without ARGS it
# removes the drop-in, so that the unit runs as the ZTP script installed it.
sl::run_switchlet() {
  local a
  for a in "$@"; do
    # Neither systemd nor the shell may read anything into them.
    [[ "${a}" =~ ^[A-Za-z0-9_./:=,@+-]+$ ]] || vlab::die "${SL_SW}: cannot pass the flag ${a} in a systemd unit"
  done
  vlab::ssh "${SL_IP}" "sudo bash -s -- $(printf '%q ' "${SL_UNIT}" "${SL_DROPIN_DIR}" "${SL_BINARY}" "$@")" <<'EOF'
set -eu
unit="$1" dir="$2" binary="$3"
shift 3
rm -rf "${dir}"
if [ $# -gt 0 ]; then
  install -d -m 0755 "${dir}"
  printf '[Service]\nExecStart=\nExecStart=%s\n' "${binary} $*" >"${dir}/vlab.conf"
fi
systemctl daemon-reload
systemctl reset-failed "${unit}" 2>/dev/null || true
systemctl restart "${unit}"
pid="$(systemctl show -p MainPID --value "${unit}")"
sleep 5
# Restart=always hides a program that ends: it must be the same process.
if ! systemctl is-active --quiet "${unit}" || [ "${pid}" = 0 ] || [ "$(systemctl show -p MainPID --value "${unit}")" != "${pid}" ]; then
  journalctl --no-pager -o cat -n 20 -u "${unit}"
  exit 1
fi
EOF
}

# sl::serial prints the lab serial number of SL_SW.
sl::serial() { printf 'VLAB-%s\n' "${SL_SW}"; }

# sl::run_own ARGS... restarts the switchlet on SL_IP with ARGS and the lab
# serial number, and waits until it is back.
sl::run_own() {
  sl::run_switchlet "$@" -switchlet "-switchlet-serial-number=$(sl::serial)" || return 1
  vlab::wait_for 120 3 "the switchlet on ${SL_SW}" sl::switchlet_ok
}

# sl::restore_switchlet restarts the switchlet on SL_IP as its ZTP script installed
# it, and waits until it is back.
sl::restore_switchlet() {
  vlab::log "${SL_SW}: restarting the switchlet as its ZTP script installed it"
  sl::run_switchlet || return 1
  vlab::wait_for 120 3 "the switchlet on ${SL_SW}" sl::switchlet_ok
}

# sl::switchlet_log [SINCE] prints the switchlet's log on SL_IP.
# shellcheck disable=SC2120 # the scenarios pass SINCE
sl::switchlet_log() {
  vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -o cat -u ${SL_UNIT} ${1:+--since @$(date -u -d "$1" +%s)}" | tr -d '\r'
}

# sl::ztp_source_address prints the address the provisioning server sees for
# requests of SL_SW. The switches leave the kind network through their node,
# so it is the node's address; it is read from the server's own answer to a
# request that matches no Switch, which issues no token. The leaf's
# spec.ztp is removed for that, so a probe never matches it.
sl::ztp_source_address() {
  local file="${VLAB_WORK_DIR}/ztp-source-${SL_SW}" body addr
  if [[ -s "${file}" ]]; then
    cat "${file}"
    return
  fi
  if [[ -n "$(sl::switch_field "${SL_SW}" '{.spec.ztp}')" ]]; then
    kubectl patch switch "${SL_SW}" --type=json -p '[{"op": "remove", "path": "/spec/ztp"}]' >/dev/null
  fi
  body="$(vlab::ssh "${SL_IP}" "curl -sS -m 15 '${VLAB_PROVISIONING_URL}/ztp'" 2>&1 | tr -d '\r')" || true
  addr="$(sed -n 's/.*no switch configured for ZTP source address "\([^"]*\)".*/\1/p' <<<"${body}" | head -n1)"
  if [[ -z "${addr}" ]]; then
    vlab::log "${SL_SW}: GET ${VLAB_PROVISIONING_URL}/ztp from the switch answered: ${body:0:300}"
    vlab::die "${SL_SW}: cannot reach the provisioning server or read its source address (is ${VLAB_PROVISIONING_URL} reachable from the switches?)"
  fi
  printf '%s\n' "${addr}" >"${file}"
  printf '%s\n' "${addr}"
}

# sl::run_ztp runs the generated ZTP script of SL_SW on the switch, as on
# first boot. The script holds the join token: it is kept private on the
# switch and removed, and never printed. Fails unless it wrote a bootstrap
# for GENERATION.
sl::run_ztp() {
  local gen="$1" out
  vlab::log "${SL_SW}: running its generated ZTP script from ${VLAB_PROVISIONING_URL}/ztp"
  if ! out="$(vlab::ssh "${SL_IP}" "bash -s -- '${VLAB_PROVISIONING_URL}/ztp'" <<'EOF' 2>&1
set -eu
umask 077
f="$(mktemp)"
h="$(mktemp)"
trap 'rm -f "$f" "$h"' EXIT
code="$(curl -sS -m 30 -D "$h" -o "$f" -w '%{http_code}' "$1")"
if [ "${code}" != 200 ]; then
  # An error answer carries no token.
  echo "GET /ztp answered ${code}: $(head -c 400 "$f")"
  exit 1
fi
grep -i '^X-Sonic-Enrollment:' "$h" || true
sudo bash "$f" >/dev/null
EOF
  )"; then
    vlab::log "${SL_SW}: ZTP failed: ${out}"
    return 1
  fi
  [[ -z "${out}" ]] || vlab::log "${SL_SW}: ZTP: ${out}"
  local got
  got="$(sl::bootstrap_field provisioningGeneration)"
  if [[ "${got}" != "${gen}" ]]; then
    vlab::log "${SL_SW}: the bootstrap is for provisioning generation '${got}', want ${gen}"
    return 1
  fi
}

# sl::bootstrap_field FIELD prints a field of the bootstrap on SL_IP. Never
# use it for joinToken outside sl::join_token.
sl::bootstrap_field() {
  vlab::ssh "${SL_IP}" "sudo python3 -c 'import json, sys; print(json.load(open(sys.argv[1])).get(sys.argv[2], \"\"))' ${SL_BOOTSTRAP} $1" 2>/dev/null | tr -d '\r'
}

# sl::join_token prints the join token of the bootstrap on SL_IP, for a
# variable only.
sl::join_token() { sl::bootstrap_field joinToken; }

# sl::cert_field ARGS prints what openssl x509 ARGS prints for the switch's
# client certificate (subject, serial, dates: nothing secret).
sl::cert_field() {
  vlab::ssh "${SL_IP}" "sudo openssl x509 -noout $* -in ${SL_CREDENTIALS_DIR}/client.pem" 2>/dev/null | tr -d '\r'
}

# sl::cert_cn prints the common name of the switch's client certificate.
sl::cert_cn() {
  sl::cert_field -subject -nameopt multiline | sed -n 's/^ *commonName *= *//p'
}

# sl::api_status_from_switch PATH prints the HTTP status kube-apiserver
# answers the switch's own client certificate for GET PATH, from the switch.
sl::api_status_from_switch() {
  vlab::ssh "${SL_IP}" "bash -s -- '${VLAB_APISERVER_URL}$1' ${SL_BOOTSTRAP} ${SL_CREDENTIALS_DIR}/client.pem" <<'EOF' | tr -d '\r'
set -eu
umask 077
ca="$(mktemp)"
trap 'rm -f "$ca"' EXIT
sudo python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["apiServerCABundle"])' "$2" >"$ca"
sudo curl -sS -m 15 -o /dev/null -w '%{http_code}' --cacert "$ca" --cert "$3" "$1" || true
EOF
}

# sl::sc_path SWITCH and sl::lease_path SWITCH print the API paths of the
# SwitchConfig and the Lease the switch has at its current generation.
sl::sc_path() { printf '/apis/sonic.k8c.io/v1alpha1/namespaces/%s/switchconfigs/%s\n' "${SL_NAMESPACE}" "$(vlab::object_name "$1")"; }
sl::lease_path() { printf '/apis/coordination.k8s.io/v1/namespaces/%s/leases/%s\n' "${SL_NAMESPACE}" "$(vlab::object_name "$1")"; }

# sl::watch_from_switch PATH NAME prints the events of a watch on the objects
# named NAME below PATH, opened from the switch with its client certificate as
# it is now, one JSON object per line. It ends after ten minutes, when
# kube-apiserver ends the watch, or with the ssh session.
sl::watch_from_switch() {
  vlab::ssh "${SL_IP}" "bash -s -- '${VLAB_APISERVER_URL}$1?watch=true&timeoutSeconds=600&fieldSelector=metadata.name%3D$2' ${SL_BOOTSTRAP} ${SL_CREDENTIALS_DIR}/client.pem" <<'EOF'
set -eu
umask 077
d="$(mktemp -d)"
trap 'rm -rf "$d"' EXIT
# Copies: ZTP replaces both files while the watch goes on.
sudo python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["apiServerCABundle"])' "$2" >"$d/ca"
sudo cat "$3" >"$d/client.pem"
curl -sS -N -m 600 --cacert "$d/ca" --cert "$d/client.pem" "$1" || true
EOF
}

# sl::connected SWITCH succeeds while the manager reports its switchlet
# connected.
sl::connected() {
  [[ "$(sl::condition "$1" SwitchletConnected status)" == "True" ]]
}

# sl::enrolled succeeds once SL_SW is enrolled at its current generation,
# its switchlet renews the Lease, and the client certificate on the switch
# is for the current identity.
sl::enrolled() {
  local gen
  gen="$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration}')"
  [[ -n "${gen}" && "$(sl::switch_field "${SL_SW}" '{.status.enrolledProvisioningGeneration}')" == "${gen}" ]] || return 1
  sl::connected "${SL_SW}" || return 1
  [[ "$(sl::cert_cn)" == "$(sl::identity "${gen}")" ]]
}

# sl::device_reported succeeds once the manager took the device facts of SL_SW
# over from its switchlet.
sl::device_reported() { [[ "$(sl::condition "${SL_SW}" DeviceReported status)" == "True" ]]; }

# sl::is_switchlet succeeds if SL_SW runs an enrolled switchlet.
sl::is_switchlet() {
  sl::switchlet_ok
}

# sl::open_window opens a provisioning window for the next generation of
# SL_SW, with the spec enrollment binds the join token to, and prints the
# new generation. The switch is delivered by its switchlet from then on.
sl::open_window() {
  local gen next mac host src patch s
  # Every switch reaches the provisioning server from the node's address, and
  # a request that matches two switches is refused: only the switch that
  # provisions keeps spec.ztp.
  while read -r s; do
    [[ -n "${s}" && "${s}" != "${SL_SW}" && -n "$(sl::switch_field "${s}" '{.spec.ztp}')" ]] || continue
    kubectl patch switch "${s}" --type=json -p '[{"op": "remove", "path": "/spec/ztp"}]' >/dev/null
  done < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
  gen="$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration}')"
  next=$((${gen:-0} + 1))
  mac="$(vlab::ssh "${SL_IP}" "cat /sys/class/net/eth0/address" | tr -d '\r')"
  host="$(sl::cdb "${SL_IP}" "HGET 'DEVICE_METADATA|localhost' hostname")"
  src="$(sl::ztp_source_address)"
  [[ -n "${mac}" && -n "${host}" ]] || vlab::die "${SL_SW}: cannot read the MAC address of eth0 or the hostname"
  patch="$(jq -n --arg mac "${mac}" --arg serial "$(sl::serial)" --arg host "${host}" --arg src "${src}" --argjson gen "${next}" \
    '{spec: {macAddress: $mac, serialNumber: $serial, hostname: $host, ztp: {sourceAddress: $src}, provisioningGeneration: $gen}}')"
  kubectl patch switch "${SL_SW}" --type=merge -p "${patch}" >/dev/null
  # shellcheck disable=SC2329 # called by vlab::wait_for
  window_open() { # the condition can still be that of the generation before
    [[ "$(sl::switch_field "${SL_SW}" '{.status.enrollment.provisioningGeneration}')" == "${next}" &&
      "$(sl::condition "${SL_SW}" ProvisioningWindowOpen status)" == "True" ]]
  }
  if ! vlab::wait_for 120 2 "the provisioning window of ${SL_SW}" window_open >&2; then
    # Whether the manager opened it (status.enrollment, "Opened provisioning
    # window") and the condition was lost, or it never got that far.
    kubectl get switch "${SL_SW}" -o yaml >&2 || true
    grep -F "${SL_SW}" "${VLAB_MANAGER_LOG}" | grep -iE '"controller": ?"(enrollment|switch)"|provisioning window' | tail -n 30 >&2 || true
    vlab::die "${SL_SW}: no provisioning window opened for generation ${next}"
  fi
  printf '%s\n' "${next}"
}

# sl::uninstall takes from SL_IP what a reinstallation does: the switchlet, the
# rollback watchdog and the artifact supervisor its ZTP script installed, their
# credentials, journals and ownership record. CONFIG_DB is not touched. With a
# transaction or an upgrade in flight nothing is removed, what ran is started
# again, and it fails. A stub prints
# the lab serial number that SONiC-VS does not have.
sl::uninstall() {
  # shellcheck disable=SC2086 # SL_INSTALLED_FILES and SL_INSTALLED_STATE are lists
  vlab::ssh "${SL_IP}" "sudo bash -s -- $(printf '%q ' "${SL_UNIT}" "$(sl::serial)" "${SL_SERIAL_STUB}" ${SL_INSTALLED_FILES}) -- $(printf '%q ' ${SL_INSTALLED_STATE})" <<'EOF'
set -eu
unit="$1" serial="$2" stub="$3"
shift 3
files=()
while [ "$1" != -- ]; do
  files+=("$1")
  shift
done
shift
timer=sonic-operator-host-recovery.timer
service=sonic-operator-host-recovery.service
stopped=()
cleared=""
finish() {
  if [ -z "${cleared}" ]; then
    for u in "${stopped[@]}"; do systemctl start "${u}" || true; done
  fi
}
trap finish EXIT
supervisor=sonic-operator-artifact-supervisor.service
for u in "${unit}" "${timer}" "${supervisor}"; do
  if systemctl is-active --quiet "${u}"; then
    stopped+=("${u}")
    systemctl stop "${u}"
  fi
done
# A pass that already runs is never stopped, only waited for.
i=0
while :; do
  case "$(systemctl show -p ActiveState --value "${service}")" in
  active | activating | deactivating | reloading) ;;
  *) break ;;
  esac
  i=$((i + 1))
  if [ "${i}" -gt 60 ]; then
    echo "${service} is still running after 60s; nothing was removed"
    exit 1
  fi
  sleep 1
done
for dir in "$@"; do
  if [ -e "${dir}/journal.json" ]; then
    python3 - "${dir}/journal.json" <<'PY'
import json, sys
journal = json.load(open(sys.argv[1]))
if journal.get("entry"):
    sys.exit("a SwitchConfig transaction is in flight in %s; nothing was removed" % sys.argv[1])
# The artifact supervisor's journal has a phase instead of an entry.
if journal.get("phase", "Confirmed") not in ("Confirmed", "RolledBack", "Conflict"):
    sys.exit("an upgrade is in flight in %s (%s); nothing was removed" % (sys.argv[1], journal["phase"]))
PY
  fi
  if [ -e "${dir}/watchdog/journal.json" ]; then
    python3 - "${dir}/watchdog/journal.json" <<'PY'
import json, sys
journal = json.load(open(sys.argv[1]))
if not journal.get("released"):
    sys.exit("an upgrade of the rollback watchdog is in flight in %s (%s); nothing was removed" % (sys.argv[1], journal["phase"]))
PY
  fi
done
cleared=1
systemctl disable "${unit}" "${timer}" "${supervisor}" >/dev/null 2>&1 || true
rm -rf -- "${files[@]}" "$@"
systemctl daemon-reload
printf '#!/bin/sh\necho %s\n' "${serial}" >"${stub}"
chmod 0755 "${stub}"
EOF
}

# sl::reload_config MODE BACKUP stops the switchlet on SL_IP and loads a
# configuration. "bare" is config_db.json in traditional FRR mode without
# routing configuration, "unified" the same file in unified FRR mode without
# BGP configuration; both first copy it to the file BACKUP on the switch.
# "backup" is that copy. A transaction that is in flight is rolled back first,
# by the rollback watchdog.
sl::reload_config() {
  # The unit is gone if a first boot failed after it was taken away.
  vlab::ssh "${SL_IP}" "sudo systemctl stop ${SL_UNIT} 2>/dev/null || ! systemctl is-active --quiet ${SL_UNIT}" || return 1
  vlab::sync_saved_config "${SL_IP}" || return 1
  vlab::ssh "${SL_IP}" "sudo bash -s -- $1 $2" <<'EOF' || return 1
trap '' HUP PIPE
main() {
  set -eu
  local name config=/etc/sonic/config_db.json
  name="$(hostname)"
  if [ "$1" = backup ]; then
    # Without a copy the configuration was not changed.
    [ -e "$2" ] || return 0
    cp "$2" "${config}"
  else
    cp "${config}" "$2.tmp"
    mv "$2.tmp" "$2"
    python3 - "${config}" "$1" <<'PY'
import json, os, sys
path, mode = sys.argv[1:]
with open(path) as f:
    db = json.load(f)
drop = ("BGP", "ROUTE_MAP", "PREFIX")
if mode == "bare":
    # What the ZTP script counts as routing configuration (frr-mode-check).
    drop = ("BGP", "STATIC_ROUTE", "VRF", "VXLAN", "ROUTE", "PREFIX", "INTERFACE", "LOOPBACK_INTERFACE",
            "VLAN_INTERFACE", "PORTCHANNEL_INTERFACE", "VLAN_SUB_INTERFACE")
for table in [t for t in db if t.startswith(drop)]:
    del db[table]
db["BGP_DEVICE_GLOBAL"] = {"STATE": {"idf_isolation_state": "unisolated", "tsa_enabled": "false", "wcmp_enabled": "false"}}
meta = db["DEVICE_METADATA"]["localhost"]
for field in ("bgp_asn", "frr_mgmt_framework_config", "docker_routing_config_mode"):
    meta.pop(field, None)
if mode == "unified":
    meta.update(frr_mgmt_framework_config="true", docker_routing_config_mode="unified")
with open(path + ".vlab", "w") as f:
    json.dump(db, f, indent=4, sort_keys=True)
os.replace(path + ".vlab", path)
PY
  fi
  # SONiC refuses a reload ("Retry later") until swss is up for 120 seconds,
  # which it may not be yet after the reload before.
  local out rc end=$((SECONDS + 180))
  while :; do
    rc=0
    out="$(timeout -k 30 300 config reload -y 2>&1)" || rc=$?
    [ "${rc}" != 0 ] || break
    if [[ "${out}" != *"Retry later"* ]] || [ "${SECONDS}" -ge "${end}" ]; then
      echo "config reload failed (exit ${rc}): $(tail -n 3 <<<"${out}")" >&2
      return 1
    fi
    sleep 5
  done
  # The reload sets the hostname of DEVICE_METADATA; keep the VM's own.
  echo "${name}" >/etc/hostname
  hostname "${name}"
}
main "$@"
EOF
}

# sl::first_boot enrolls SL_SW from scratch: what a ZTP script installed is
# removed with its key, bootstrap and journals, and the generated ZTP script of
# a new provisioning generation installs it again.
sl::first_boot() {
  local gen
  vlab::sync_saved_config "${SL_IP}"
  vlab::log "${SL_SW}: removing the switchlet, the rollback watchdog and their state, as a reinstallation does"
  sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
  gen="$(sl::open_window)"
  sl::run_ztp "${gen}" || vlab::die "${SL_SW}: ZTP did not install the switchlet"
  sl::wait_enrolled
}

# sl::wait_enrolled waits until SL_SW is enrolled and connected.
sl::wait_enrolled() {
  if ! vlab::wait_for 300 5 "${SL_SW} to enroll and renew its Lease" sl::enrolled; then
    kubectl get switch "${SL_SW}" -o yaml >&2 || true
    kubectl get csr >&2 || true
    sl::switchlet_log "" | tail -n 40 >&2
    vlab::die "${SL_SW} did not enroll"
  fi
  vlab::log "${SL_SW}: enrolled as $(sl::identity) ($(sl::cert_field -enddate)); SwitchletConnected $(sl::condition "${SL_SW}" SwitchletConnected reason)"
}

# sl::ensure_switchlet enrolls SL_SW unless it is already delivered by an
# enrolled switchlet.
sl::ensure_switchlet() {
  if sl::is_switchlet; then
    vlab::log "${SL_SW}: delivered by its switchlet as $(sl::identity)"
    return
  fi
  vlab::log "${SL_SW}: not delivered by an enrolled switchlet; enrolling it first"
  sl::first_boot
}

# sl::vrf SWITCH NAME VRF creates a SwitchVRF the SwitchConfig compiler
# delivers.
sl::vrf() {
  kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVRF
metadata:
  name: $2
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: $1
  managementPolicy: Manage
  name: $3
EOF
}

# sl::applied_after SWITCH GEN succeeds once a SwitchConfig generation after
# GEN is applied.
sl::applied_after() {
  local g a
  g="$(sl::sc_field "$1" '{.metadata.generation}')"
  a="$(sl::sc_field "$1" '{.status.appliedGeneration}')"
  [[ -n "${g}" && "${g}" != "$2" && "${a}" == "${g}" ]]
}

# sl::wait_applied SWITCH GEN WHAT waits until a generation after GEN is
# applied.
sl::wait_applied() {
  if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "$3" sl::applied_after "$1" "$2"; then
    kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "$1")" -o yaml >&2 || true
    vlab::die "$3: not applied"
  fi
  vlab::log "$3: generation $(sl::sc_field "$1" '{.metadata.generation}') applied, Configured $(sl::sc_field "$1" '{.status.conditions[?(@.type=="Configured")].reason}')"
}

# sl::sc_generation SWITCH prints the SwitchConfig's generation.
sl::sc_generation() { sl::sc_field "$1" '{.metadata.generation}'; }

# sl::wait_sc_generation_after SWITCH GEN waits until the compiler wrote a
# generation after GEN.
sl::wait_sc_generation_after() {
  # shellcheck disable=SC2329 # called by vlab::wait_for
  newer() { local g; g="$(sl::sc_generation "$1")"; [[ -n "${g}" && "${g}" != "$2" ]]; }
  vlab::wait_for 120 2 "a new SwitchConfig generation of $1" newer "$1" "$2"
}

# sl::check_no_secrets TOKEN fails if the join token TOKEN or a private key
# shows in the manager's or the approver's log, the events, or the switchlet's
# log on SL_IP.
sl::check_no_secrets() {
  local token="$1" where=()
  [[ -n "${token}" ]] || vlab::die "no join token to look for"
  # The token is handed to grep on a file descriptor, not on its command
  # line.
  has_token() { grep -qF -f <(printf '%s\n' "${token}") "$@"; }
  has_token "${VLAB_MANAGER_LOG}" && where+=("manager log")
  has_token "${VLAB_APPROVER_LOG}" && where+=("approver log")
  grep -q -- "PRIVATE KEY" "${VLAB_MANAGER_LOG}" "${VLAB_APPROVER_LOG}" && where+=("a private key in the manager or approver log")
  local events log
  events="$(kubectl get events -A -o json)"
  has_token <<<"${events}" && where+=("events")
  log="$(sl::switchlet_log "")"
  has_token <<<"${log}" && where+=("switchlet log")
  grep -q -- "PRIVATE KEY" <<<"${log}" && where+=("a private key in the switchlet log")
  if ((${#where[@]} > 0)); then
    vlab::die "a credential leaked into: ${where[*]}"
  fi
  vlab::log "no join token or private key in the manager, approver and switchlet logs or the events"
}
