#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Helpers of the scenarios that talk to the agent or the switchlet on a
# switch. Source it after lib.sh.
#
# With VLAB_DELIVERY=switchlet every switch runs the switchlet its generated
# ZTP script installed as a systemd service (up.sh enrolls them). There is
# no agent container. sl::run_agent changes the flags with a systemd drop-in,
# which sl::start_switchlet removes again, and sl::first_boot emulates a
# reinstallation: what the ZTP script installed is removed first
# (sl::uninstall). The next paragraphs are about VLAB_DELIVERY=push.
#
# The scenarios 050 to 070 move one lab leaf from push delivery to a switchlet that
# enrolled with a join token, the way a switch does on first boot, and back:
#
# - 050 enrolls it from scratch: no key, no bootstrap. It leaves the leaf
#   delivered by its switchlet.
# - 060 revokes its identity and enrolls it again as the next identity.
# - 065 cuts it from kube-apiserver while it applies a generation.
# - 070 waits for a certificate rotation and then hands the leaf back to
#   push delivery (sl::to_push), so that the lab ends as it started.
#
# 060, 065 and 070 enroll first if the leaf is not delivered by an enrolled
# switchlet, so each also runs alone; only 070 hands the leaf back.
#
# Lab plumbing, all of it lab-only (VLAB_ENROLLMENT=1, see up.sh):
#
# - The manager runs on the host under its ServiceAccount with
#   --enable-enrollment, generated ZTP and the provisioning server on the
#   kind network's gateway address, which the switches reach; the CSR
#   approver runs next to it under its own ServiceAccount.
# - The switches reach kube-apiserver at the kind control plane's address
#   on the kind network, which its serving certificate names.
# - "First boot" is emulated: the switch fetches its generated ZTP script
#   from the provisioning server and runs it (it writes the enrollment
#   bootstrap and sets the hostname, which is set to the one the switch
#   has), and the agent container is restarted with --switchlet. The lab's
#   SONiC image has no ZTP service of ours, and the switch is not
#   reinstalled: its configuration stays, and only the agent's journals are
#   emptied (sl::forget_push).
# - The switch's serial number is a lab value (SONiC-VS has none), given to
#   the agent with --switchlet-serial-number; its MAC address is read from
#   eth0 by the agent, as in production.
#
# Nothing here prints a join token, a private key or a bearer token. The
# token is read into a shell variable only where a scenario uses it, and
# sl::check_no_secrets fails a scenario if one reached a log.

# The scenarios use these too.
# shellcheck disable=SC2034
SL_NAMESPACE="sonic-switches"
SL_BOOTSTRAP="/etc/sonic-operator/enrollment/bootstrap.json"
SL_CREDENTIALS_DIR="/var/lib/sonic-operator/switchlet"
# The agent's journals and ownership record: the directories sl::run_agent
# mounts for them.
: "${SL_JOURNAL_DIRS:=/var/lib/sonic-operator-network /var/lib/sonic-operator-txn /var/lib/sonic-operator-host-journal}"
# shellcheck disable=SC2034
SL_GROUP="sonic-operator:switches"
# Fixed flags of redeploy_agent.sh, which sl::agent_args leaves out, and the
# switchlet flags these helpers add.
SL_FIXED_FLAGS=" -port -bind-address -tls-cert-file -tls-key-file -tls-client-ca-file -switchlet-serial-number "

# What the generated ZTP script installs, with VLAB_DELIVERY=switchlet.
SL_UNIT="sonic-operator-agent.service"
SL_BINARY="/usr/local/sbin/sonic-operator-agent"
SL_UNIT_FILE="/etc/systemd/system/${SL_UNIT}"
SL_DROPIN_DIR="${SL_UNIT_FILE}.d"
# Everything a reinstallation takes away: the files the script writes, its
# records, the drop-in, and the state of the switchlet, the watchdog and, with
# VLAB_SWITCHLET_UPGRADE=1, the artifact supervisor.
: "${SL_INSTALLED_FILES:=${SL_BINARY} ${SL_UNIT_FILE} ${SL_DROPIN_DIR} /usr/local/sbin/sonic-operator-host-recovery /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer /etc/sonic/sonic-operator-host-recovery.json ${SL_BOOTSTRAP} ${SL_CREDENTIALS_DIR} /var/lib/sonic-operator/ztp-installed /var/lib/sonic-operator/ztp-restart-switchlet /usr/local/sbin/sonic-operator-artifact-supervisor /etc/systemd/system/sonic-operator-artifact-supervisor.service /etc/sonic-operator-agent/artifact-baseline.json /var/lib/sonic-operator/ztp-restart-supervisor}"
: "${SL_INSTALLED_STATE:=/host/sonic-operator-transaction-journal /host/sonic-operator-network-journal /host/sonic-operator-vlan-journal /host/sonic-operator-breakout-journal /host/sonic-operator-host-journal /host/sonic-operator-switchconfig-ownership /host/sonic-operator-artifacts}"

# Prints the lab serial number in place of the program SONiC-VS lacks.
: "${SL_SERIAL_STUB:=/usr/local/bin/decode-syseeprom}"

# sl::require [install] skips the scenario unless the lab runs enrollment.
# With VLAB_DELIVERY=push and VLAB_ZTP_INSTALL=1 the generated ZTP script
# installs the switchlet next to the agent container of the other scenarios:
# only the scenarios that pass "install" run then.
sl::require() {
  vlab::switchlet_lab || [[ "${VLAB_ZTP_INSTALL}" != 1 || "${1:-}" == install ]] ||
    vlab::skip "VLAB_ZTP_INSTALL=1: the generated ZTP script installs the switchlet, which 095, 096, 097 and 099 cover"
  [[ "${VLAB_ENROLLMENT}" == 1 && -s "${VLAB_ENROLLMENT_ENV}" ]] ||
    vlab::skip "needs VLAB_ENROLLMENT=1 for up.sh (the CSR approver, and the manager under its ServiceAccount with --enable-enrollment and the provisioning server)"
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
  SL_ARGS_FILE="${VLAB_WORK_DIR}/push-agent-args-${SL_SW}"
}

# sl::require_delivery [FLAG...] is for the scenarios that run with either
# delivery: with VLAB_DELIVERY=push it skips unless the manager has
# --deliver-switchconfig and FLAG..., with VLAB_DELIVERY=switchlet it needs
# what sl::require needs. It then picks the leaf (sl::pick) and skips unless
# its agent runs SwitchConfig transactions; with VLAB_DELIVERY=switchlet its
# switchlet must be enrolled.
# shellcheck disable=SC2120 # the scenarios pass FLAG
sl::require_delivery() {
  local flag
  if vlab::switchlet_lab; then
    sl::require
    sl::pick
    sl::ensure_switchlet
  else
    for flag in --observe-only=false --enable-switchconfig-compiler --deliver-switchconfig --allow-network-config "$@"; do
      [[ " ${VLAB_MANAGER_ARGS} " == *" ${flag} "* ]] ||
        vlab::skip "needs VLAB_MANAGER_ARGS with --observe-only=false --enable-switchconfig-compiler --deliver-switchconfig --allow-network-config $* (missing ${flag})"
    done
    sl::pick
  fi
  sl::has_flag switchconfig-transactions ||
    vlab::skip "the agent on ${SL_SW} runs without -switchconfig-transactions (set AGENT_ARGS for redeploy_agent.sh)"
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

# sl::flag_value FLAG prints the value of the flag of the agent on SL_IP;
# sl::has_flag FLAG succeeds if it has the flag.
sl::flag_value() {
  local -a args
  mapfile -t args < <(sl::agent_args)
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

# sl::agent_ok succeeds while the agent on SL_IP answers the lab host (push),
# or its switchlet runs and is enrolled and connected.
sl::agent_ok() {
  if vlab::switchlet_lab; then
    vlab::ssh "${SL_IP}" "systemctl is-active --quiet ${SL_UNIT}" && sl::enrolled
  else
    vlab::agent_tls_ok "${SL_IP}"
  fi
}

# sl::cut_target prints the IPv4 address SL_SW must reach for a generation to
# be confirmed: the lab host as the switch sees it, which takes the path of
# the manager's agent connection (push), or kube-apiserver.
sl::cut_target() {
  local addr
  if vlab::switchlet_lab; then
    addr="${VLAB_APISERVER_URL#*://}"
    addr="${addr%%[:/]*}"
  else
    # shellcheck disable=SC2016 # it expands on the switch
    addr="$(vlab::ssh "${SL_IP}" 'echo "${SSH_CLIENT%% *}"' | tr -d '\r')"
  fi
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
  if vlab::switchlet_lab; then
    [[ "$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")" 2>/dev/null)" == 200 ]]
  else
    vlab::agent_tls_ok "${SL_IP}"
  fi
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
sl::sc_field() { kubectl get switchconfig -n "${SL_NAMESPACE}" "$1" -o jsonpath="$2" 2>/dev/null || true; }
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

# sl::raw_args prints every flag of the agent on SL_IP, one per line: of the
# container, or of the running service.
sl::raw_args() {
  if vlab::switchlet_lab; then
    vlab::ssh "${SL_IP}" "sudo cat /proc/\$(systemctl show -p MainPID --value ${SL_UNIT})/cmdline" | tr '\0' '\n' | sed 1d
  else
    vlab::ssh "${SL_IP}" "docker inspect -f '{{range .Args}}{{println .}}{{end}}' ${VLAB_AGENT_CONTAINER}"
  fi | tr -d '\r' | sed '/^$/d'
}

# sl::agent_args prints the agent's flags on SL_IP, one per line, without the
# fixed ones of redeploy_agent.sh and the switchlet flags.
sl::agent_args() {
  local -a args
  mapfile -t args < <(sl::raw_args)
  local i
  for ((i = 0; i < ${#args[@]}; i++)); do
    if [[ "${SL_FIXED_FLAGS}" == *" ${args[i]} "* ]]; then
      i=$((i + 1))
      continue
    fi
    case "${args[i]}" in
    -switchlet | --switchlet | -switchlet-serial-number=* | --switchlet-serial-number=*) ;;
    *) printf '%s\n' "${args[i]}" ;;
    esac
  done
}

# sl::run_installed [ARGS...] restarts the installed switchlet on SL_IP with
# ARGS instead of the flags of its unit, through a drop-in; without ARGS it
# removes the drop-in, so that the unit runs as the ZTP script installed it.
sl::run_installed() {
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

# sl::run_agent ARGS... restarts the agent on SL_IP with the mounts and fixed
# flags of redeploy_agent.sh, the enrollment bootstrap directory and the
# switchlet's command record, and ARGS. With VLAB_DELIVERY=switchlet it
# restarts the installed switchlet with ARGS.
sl::run_agent() {
  local image
  if vlab::switchlet_lab; then
    sl::run_installed "$@"
    return
  fi
  image="$(vlab::ssh "${SL_IP}" "docker inspect -f '{{.Config.Image}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"
  [[ -n "${image}" ]] || vlab::die "${SL_SW}: cannot read the agent's image"
  vlab::ssh "${SL_IP}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${image}" "$@")" <<'EOF'
set -eu
name="$1" image="$2"
shift 2
tls=/etc/sonic-operator-agent-lab
sudo install -d -m 0700 -o root -g root /etc/sonic-operator /etc/sonic-operator/enrollment /var/lib/sonic-operator /var/lib/sonic-operator/switchlet /host/sonic-operator-switchlet-commands /var/lib/sonic-operator-host-units
# The Docker socket only for an agent with SONiC container access, as in
# redeploy_agent.sh.
sock=""
case " $* " in
*" -sonic-container-socket "* | *" --sonic-container-socket "*) sock="-v /var/run/docker.sock:/var/run/docker.sock" ;;
esac
# Host units: their directory and the host files of the host write path,
# as in redeploy_agent.sh.
units=""
case " $* " in
*" -host-unit-dir "* | *" --host-unit-dir "*)
  for m in /var/lib/sonic-operator-host-units:rw /etc/chrony:rw /etc/network:rw /etc/systemd/system/interfaces-config.service.d:rw \
    /usr/share/sonic/templates:ro /usr/bin/chrony-config.sh:ro /usr/local/sbin/chronyd-starter.sh:ro /usr/sbin/chronyd:ro /usr/bin/interfaces-config.sh:ro; do
    if [ -e "${m%:*}" ]; then units="${units} -v ${m%:*}:${m}"; fi
  done
  ;;
esac
# /etc/sonic stays read-only: the lab sends only NTP to the host write path,
# which writes /etc/chrony. A management or SNMP change writes into
# /etc/sonic itself (a new file renamed over the old one, so a mount of the
# single file does not do), and the agent refuses it, naming /etc/sonic,
# before anything is written.
docker rm -f "${name}" >/dev/null
# shellcheck disable=SC2086 # sock and units are lists of mount flags
docker run -d --user 0 ${sock} ${units} --name "${name}" --entrypoint /switch-agent-server --network host --restart unless-stopped \
  -v /var/run/dbus:/var/run/dbus:rw -v /etc/sonic:/etc/sonic:ro -v /usr/share/sonic/device:/usr/share/sonic/device:ro -v "${tls}:${tls}:ro" \
  -v /var/lib/sonic-operator-network:/var/lib/sonic-operator-network:rw \
  -v /var/lib/sonic-operator-txn:/var/lib/sonic-operator-txn:rw \
  -v /var/lib/sonic-operator-host-journal:/var/lib/sonic-operator-host-journal:rw \
  -v /var/lib/sonic-operator:/var/lib/sonic-operator:rw \
  -v /host/sonic-operator-switchlet-commands:/host/sonic-operator-switchlet-commands:rw \
  -v /etc/sonic-operator/enrollment:/etc/sonic-operator/enrollment:ro \
  "${image}" -port 57400 -bind-address 0.0.0.0 \
  -tls-cert-file "${tls}/server.crt" -tls-key-file "${tls}/server.key" -tls-client-ca-file "${tls}/ca.crt" \
  "$@" >/dev/null
sleep 3
[ "$(docker inspect -f '{{.State.Running}}' "${name}")" = true ] || { docker logs --tail 20 "${name}"; exit 1; }
EOF
}

# sl::serial prints the lab serial number of SL_SW.
sl::serial() { printf 'VLAB-%s\n' "${SL_SW}"; }

# sl::run_own ARGS... restarts the agent on SL_IP with ARGS and what this
# lab's delivery needs, and waits until it is back.
sl::run_own() {
  if vlab::switchlet_lab; then
    sl::run_agent "$@" -switchlet "-switchlet-serial-number=$(sl::serial)"
  else
    sl::run_agent "$@"
  fi || return 1
  vlab::wait_for 120 3 "the agent on ${SL_SW}" sl::agent_ok
}

# sl::restore_agent ARGS... restarts the agent on SL_IP as it was, with ARGS
# (push) or as its ZTP script installed it, and waits until it is back.
sl::restore_agent() {
  if vlab::switchlet_lab; then sl::run_installed; else sl::run_agent "$@"; fi || return 1
  vlab::wait_for 120 3 "the agent on ${SL_SW}" sl::agent_ok
}

# sl::start_switchlet restarts the agent on SL_IP as switchlet, with the
# flags it had under push delivery (kept in SL_ARGS_FILE the first time), or
# as its ZTP script installed it.
sl::start_switchlet() {
  if vlab::switchlet_lab; then
    vlab::log "${SL_SW}: restarting the switchlet as its ZTP script installed it"
    sl::run_installed
    return
  fi
  if [[ ! -s "${SL_ARGS_FILE}" ]]; then
    sl::agent_args >"${SL_ARGS_FILE}"
    [[ -s "${SL_ARGS_FILE}" ]] || vlab::die "${SL_SW}: cannot read the agent's flags"
  fi
  local -a args
  mapfile -t args <"${SL_ARGS_FILE}"
  [[ " ${args[*]} " == *" -switchconfig-transactions "* ]] ||
    vlab::skip "the agent on ${SL_SW} runs without -switchconfig-transactions, which the switchlet requires (set AGENT_ARGS for redeploy_agent.sh)"
  vlab::log "${SL_SW}: restarting the agent as switchlet with ${args[*]}"
  sl::run_agent "${args[@]}" -switchlet -switchlet-serial-number "$(sl::serial)"
}

# sl::agent_log [SINCE] prints the agent's log on SL_IP.
# shellcheck disable=SC2120 # the scenarios pass SINCE
sl::agent_log() {
  if vlab::switchlet_lab; then
    vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -o cat -u ${SL_UNIT} ${1:+--since @$(date -u -d "$1" +%s)}" | tr -d '\r'
    return
  fi
  vlab::ssh "${SL_IP}" "docker logs ${1:+--since $1} ${VLAB_AGENT_CONTAINER} 2>&1" | tr -d '\r'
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

sl::sc_path() { printf '/apis/sonic.k8c.io/v1alpha1/namespaces/%s/switchconfigs/%s\n' "${SL_NAMESPACE}" "$1"; }
sl::lease_path() { printf '/apis/coordination.k8s.io/v1/namespaces/%s/leases/%s\n' "${SL_NAMESPACE}" "$1"; }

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

# sl::is_switchlet succeeds if SL_SW is delivered by an enrolled switchlet.
sl::is_switchlet() {
  [[ "$(sl::switch_field "${SL_SW}" '{.spec.configDelivery}')" == "Switchlet" ]] || return 1
  if vlab::switchlet_lab; then
    sl::agent_ok
    return
  fi
  grep -qx -- -switchlet <<<"$(sl::raw_args)" && sl::enrolled
}

# sl::open_window opens a provisioning window for the next generation of
# SL_SW, with the spec enrollment binds the join token to, and prints the
# new generation. The switch is delivered by its switchlet from then on.
sl::open_window() {
  local gen next mac host src patch s
  # Every switch reaches the provisioning server from the node's address, and
  # a request that matches two switches is refused: only the switch that
  # provisions keeps spec.ztp.
  if vlab::switchlet_lab; then
    while read -r s; do
      [[ -n "${s}" && "${s}" != "${SL_SW}" && -n "$(sl::switch_field "${s}" '{.spec.ztp}')" ]] || continue
      kubectl patch switch "${s}" --type=json -p '[{"op": "remove", "path": "/spec/ztp"}]' >/dev/null
    done < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
  fi
  gen="$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration}')"
  next=$((${gen:-0} + 1))
  mac="$(vlab::ssh "${SL_IP}" "cat /sys/class/net/eth0/address" | tr -d '\r')"
  host="$(sl::cdb "${SL_IP}" "HGET 'DEVICE_METADATA|localhost' hostname")"
  src="$(sl::ztp_source_address)"
  [[ -n "${mac}" && -n "${host}" ]] || vlab::die "${SL_SW}: cannot read the MAC address of eth0 or the hostname"
  patch="$(jq -n --arg mac "${mac}" --arg serial "$(sl::serial)" --arg host "${host}" --arg src "${src}" --argjson gen "${next}" \
    '{spec: {macAddress: $mac, serialNumber: $serial, hostname: $host, ztp: {sourceAddress: $src}, configDelivery: "Switchlet", provisioningGeneration: $gen}}')"
  kubectl patch switch "${SL_SW}" --type=merge -p "${patch}" >/dev/null
  # shellcheck disable=SC2329 # called by vlab::wait_for
  window_open() { [[ "$(sl::condition "${SL_SW}" ProvisioningWindowOpen status)" == "True" ]]; }
  if ! vlab::wait_for 120 2 "the provisioning window of ${SL_SW}" window_open >&2; then
    # Whether the manager opened it (status.enrollment, "Opened provisioning
    # window") and the condition was lost, or it never got that far.
    kubectl get switch "${SL_SW}" -o yaml >&2 || true
    grep -F "${SL_SW}" "${VLAB_MANAGER_LOG}" | grep -iE '"controller": ?"(enrollment|switch)"|provisioning window' | tail -n 30 >&2 || true
    vlab::die "${SL_SW}: no provisioning window opened for generation ${next}"
  fi
  printf '%s\n' "${next}"
}

# sl::forget_push stops the agent on SL_IP and empties its journals and its
# ownership record, as a reinstall does: a switchlet refuses a switch that
# holds records of push delivery (PushDeliveryState), and those of ports stay
# for good, because a port is never deleted. CONFIG_DB is not touched. The
# rollback watchdog writes to the same directories, so its timer pauses
# meanwhile. With a transaction in flight nothing is removed, the agent is
# started again, and it fails.
sl::forget_push() {
  # shellcheck disable=SC2086 # SL_JOURNAL_DIRS is a list
  vlab::ssh "${SL_IP}" "sudo bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" ${SL_JOURNAL_DIRS})" <<'EOF'
set -eu
container="$1"
shift
timer=sonic-operator-host-recovery.timer
service=sonic-operator-host-recovery.service
paused=""
cleared=""
finish() {
  if [ -z "${cleared}" ]; then docker start "${container}" >/dev/null || true; fi
  if [ -n "${paused}" ]; then systemctl start "${timer}"; fi
}
trap finish EXIT
docker stop "${container}" >/dev/null
if systemctl is-active --quiet "${timer}"; then
  paused=1
  systemctl stop "${timer}"
fi
# A pass that already runs is never stopped, only waited for.
i=0
while :; do
  case "$(systemctl show -p ActiveState --value "${service}")" in
  active | activating | deactivating | reloading) ;;
  *) break ;;
  esac
  i=$((i + 1))
  if [ "${i}" -gt 60 ]; then
    echo "${service} is still running after 60s; the journals were not cleared"
    exit 1
  fi
  sleep 1
done
for dir in "$@"; do
  if [ -e "${dir}/journal.json" ]; then
    python3 - "${dir}/journal.json" <<'PY'
import json, sys
if json.load(open(sys.argv[1])).get("entry"):
    sys.exit("a SwitchConfig transaction is in flight in %s; the journals were not cleared" % sys.argv[1])
PY
  fi
done
for dir in "$@"; do
  if [ -d "${dir}" ]; then find "${dir}" -mindepth 1 -delete; fi
done
cleared=1
EOF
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
done
cleared=1
systemctl disable "${unit}" "${timer}" "${supervisor}" >/dev/null 2>&1 || true
rm -rf -- "${files[@]}" "$@"
systemctl daemon-reload
printf '#!/bin/sh\necho %s\n' "${serial}" >"${stub}"
chmod 0755 "${stub}"
EOF
}

# sl::first_boot enrolls SL_SW from scratch: a new provisioning generation,
# no key, no bootstrap and no journals on the switch, the agent restarted as
# switchlet, then the generated ZTP script. With VLAB_DELIVERY=switchlet the
# script also installs the switchlet and the watchdog.
sl::first_boot() {
  local gen
  vlab::sync_saved_config "${SL_IP}"
  if vlab::switchlet_lab; then
    vlab::log "${SL_SW}: removing the switchlet, the rollback watchdog and their state, as a reinstallation does"
    sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
    gen="$(sl::open_window)"
    sl::run_ztp "${gen}" || vlab::die "${SL_SW}: ZTP did not install the switchlet"
    sl::wait_enrolled
    return
  fi
  gen="$(sl::open_window)"
  vlab::log "${SL_SW}: provisioning window open for generation ${gen}; wiping the switch's key, bootstrap and journals"
  sl::forget_push || vlab::die "${SL_SW}: the agent's journals were not cleared"
  vlab::ssh "${SL_IP}" "sudo rm -rf ${SL_CREDENTIALS_DIR} ${SL_BOOTSTRAP}"
  sl::start_switchlet
  sl::run_ztp "${gen}" || vlab::die "${SL_SW}: ZTP did not write the enrollment bootstrap"
  sl::wait_enrolled
}

# sl::wait_enrolled waits until SL_SW is enrolled and connected.
sl::wait_enrolled() {
  if ! vlab::wait_for 300 5 "${SL_SW} to enroll and renew its Lease" sl::enrolled; then
    kubectl get switch "${SL_SW}" -o yaml >&2 || true
    kubectl get csr >&2 || true
    sl::agent_log "" | tail -n 40 >&2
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
    kubectl get switchconfig -n "${SL_NAMESPACE}" "$1" -o yaml >&2 || true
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
# shows in the manager's or the approver's log, the events, or the agent's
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
  log="$(sl::agent_log "")"
  has_token <<<"${log}" && where+=("agent log")
  grep -q -- "PRIVATE KEY" <<<"${log}" && where+=("a private key in the agent log")
  if ((${#where[@]} > 0)); then
    vlab::die "a credential leaked into: ${where[*]}"
  fi
  vlab::log "no join token or private key in the manager, approver and agent logs or the events"
}

# The SwitchVRF and VRF sl::to_push adds and removes by push to prove that
# push delivery took over again.
SL_PUSH_VRF_OBJECT="vlab-to-push"
SL_PUSH_VRF="Vrftopush"

# sl::switch_ready SWITCH succeeds if the Switch's status.state is Ready.
sl::switch_ready() { [[ "$(sl::switch_field "$1" '{.status.state}')" == "Ready" ]]; }

# sl::to_push hands SL_SW back to push delivery: the agent runs with its push
# flags again, spec.configDelivery is Push, and spec.provisioningGeneration
# is bumped, which revokes the switchlet's identity. The scenario's objects
# must be gone before.
sl::to_push() {
  [[ -s "${SL_ARGS_FILE}" ]] || vlab::die "${SL_SW}: no record of the agent's push flags (${SL_ARGS_FILE})"
  local -a args
  mapfile -t args <"${SL_ARGS_FILE}"
  local gen scgen
  gen="$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration}')"
  scgen="$(sl::sc_generation "${SL_SW}")"
  vlab::log "${SL_SW}: back to push delivery; revoking the switchlet's identity with provisioning generation $((gen + 1))"
  kubectl patch switch "${SL_SW}" --type=merge -p "{\"spec\": {\"configDelivery\": \"Push\", \"provisioningGeneration\": $((gen + 1))}}" >/dev/null
  # Keep the switchlet's log: collect.sh only sees the agent that replaces it.
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  sl::agent_log "" >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/switchlet.log" 2>&1 || true
  sl::run_agent "${args[@]}"
  vlab::ssh "${SL_IP}" "sudo rm -rf ${SL_CREDENTIALS_DIR} ${SL_BOOTSTRAP}"
  vlab::wait_for 60 2 "the agent on ${SL_SW}" vlab::agent_tls_ok "${SL_IP}" || vlab::die "the agent on ${SL_SW} did not come back"
  rm -f "${SL_ARGS_FILE}"
  # The SwitchConfig still says the switchlet's last generation is applied,
  # so that proves nothing. Push delivery has taken over once a generation
  # after the switchlet's is applied to an agent that runs without
  # -switchlet and holds no credentials, and a VRF added and removed by push
  # shows up in and leaves CONFIG_DB.
  if grep -qx -- -switchlet <<<"$(vlab::ssh "${SL_IP}" "docker inspect -f '{{range .Args}}{{println .}}{{end}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"; then
    vlab::die "${SL_SW}: the agent still runs with -switchlet"
  fi
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW} to be Ready under push delivery" sl::switch_ready "${SL_SW}" ||
    vlab::die "${SL_SW} did not become Ready under push delivery"
  ! sl::vrf_exists "${SL_IP}" "${SL_PUSH_VRF}" || vlab::die "${SL_SW}: VRF|${SL_PUSH_VRF} exists before the push check"
  sl::vrf "${SL_SW}" "${SL_PUSH_VRF_OBJECT}" "${SL_PUSH_VRF}"
  sl::wait_applied "${SL_SW}" "${scgen}" "${SL_SW}: generation with ${SL_PUSH_VRF} by push"
  vlab::wait_for 60 2 "VRF|${SL_PUSH_VRF} on ${SL_SW}" sl::vrf_exists "${SL_IP}" "${SL_PUSH_VRF}" ||
    vlab::die "${SL_SW}: VRF|${SL_PUSH_VRF} is not in CONFIG_DB after push delivery"
  scgen="$(sl::sc_generation "${SL_SW}")"
  kubectl delete switchvrf "${SL_PUSH_VRF_OBJECT}" --wait=false >/dev/null
  sl::wait_applied "${SL_SW}" "${scgen}" "${SL_SW}: generation without ${SL_PUSH_VRF} by push"
  vlab::wait_for 60 2 "VRF|${SL_PUSH_VRF} to go from ${SL_SW}" sl::vrf_absent "${SL_IP}" "${SL_PUSH_VRF}" ||
    vlab::die "${SL_SW}: VRF|${SL_PUSH_VRF} is still in CONFIG_DB"
  sl::switch_ready "${SL_SW}" || vlab::die "${SL_SW}: not Ready after the push check"
  vlab::log "${SL_SW}: delivered by push again"
}
