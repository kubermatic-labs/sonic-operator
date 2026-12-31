#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: syslog servers, DNS servers and the time zone through the switchlet
# (#356).
#
# On the switchlet leaf from 050 (enrolled first if it is not):
#
# 1. The switch has a syslog server that was set by hand. A SwitchSystem with
#    another one is refused with ForeignConflict, names the row, and changes
#    nothing. One that declares exactly this server is applied and changes
#    neither CONFIG_DB nor the saved configuration.
# 2. The lab's init_setup.sh puts a DNS server into resolvconf's head file, which
#    neither CONFIG_DB nor DHCP knows and which stays in use next to static
#    servers. The first claim of DNS is refused with ForeignConflict, also with
#    replaceDHCP, names the server and where to look, and changes nothing. The
#    server is removed as docs/usage/host-resources.md says: from the head file,
#    then a restart of resolv-config.
# 3. The SwitchSystem changes the syslog servers and adds a DNS server and a
#    time zone. All of it is in CONFIG_DB, in effect (rsyslog.conf and a
#    rsyslogd that was started after it, resolv.conf, /etc/localtime) and in the
#    saved configuration.
# 4. A generation changes all three and cuts the switch's path to
#    kube-apiserver, so the switchlet cannot confirm it. It is rolled back at the
#    deadline: the settings from 3 are in effect again, and the saved
#    configuration is unchanged.
#
# These settings need no host profile. The scenario adds host to the
# switchlet's write ceiling for its own run.
#
# Deleting a SwitchSystem leaves its settings on the switch. At the end, also on
# failure, the scenario puts back the rows, the head file and the time zone from
# before. What cannot be cleaned up is named in LEFT ON lines of
# scenarios/switchlet-system-services-cleanup.log in the artifacts, and the
# scenario exits with VLAB_UNCLEAN_CODE.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"
# shellcheck source=test/vlab/hostconfig.sh
source "${VLAB_DIR}/hostconfig.sh"

P="vlab-056"
BY_HAND="192.0.2.56"
SYSLOG="192.0.2.57"
SYSLOG_2="192.0.2.58"
DNS="192.0.2.153"
DNS_2="192.0.2.154"
ZONE="Europe/Berlin"
ZONE_2="Asia/Tokyo"
HEAD="/etc/resolvconf/resolv.conf.d/head"
HEAD_KEPT="/root/vlab-056-resolvconf-head"

vlab::require jq
sl::require
sl::pick
# The helpers of hostconfig.sh use it.
# shellcheck disable=SC2034
ip="${SL_IP}"
sl::ensure_switchlet

mapfile -t args < <(sl::switchlet_args)
mapfile -t host_args < <(sl::ceiling_args +host "${args[@]}")
((${#host_args[@]} > 0)) || vlab::die "${SL_SW}: the switchlet runs without -write-ceiling"

cdb() { sl::cdb "${SL_IP}" "$1"; }
sc() { sl::sc_field "${SL_SW}" "$1"; }
configured() { sc "{.status.conditions[?(@.type==\"Configured\")].$1}"; }
failed_after() { # GENERATION
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$1" && "$(sc '{.status.failedGeneration}')" == "${g}" ]]
}
dump() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o yaml >&2 || true
  kubectl get switchsystem "${P}" -o yaml >&2 || true
  sl::switchlet_log "" | tail -n 60 >&2 || true
}
fail() {
  dump
  vlab::die "$*"
}
object() { # STATUS/REASON of the object's Applied condition
  [[ "$(kubectl get switchsystem "${P}" -o jsonpath='{.status.conditions[?(@.type=="Applied")].status}/{.status.conditions[?(@.type=="Applied")].reason}' 2>/dev/null)" == "$1" ]]
}
check_object() {
  vlab::wait_for 60 2 "SwitchSystem ${P}: Applied $1" object "$1" || fail "SwitchSystem ${P} does not report Applied $1"
}
# system_object SYSLOG [DNS ZONE]
system_object() {
  cat <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchSystem
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  syslog:
    servers:
    - address: $1
      port: 1514
      protocol: tcp
      severity: warn
YAML
  if (($# > 1)); then
    cat <<YAML
  dns:
    servers: ["$2"]
    replaceDHCP: true
  timeZone: $3
YAML
  fi
}
# settings prints the three settings as "db=SYSLOG,DNS,ZONE running=... saved=...",
# with several servers separated by +. For a rsyslogd that runs an older
# configuration it adds "stale".
# Etc/UTC is printed as UTC: they are the same zone, the image starts with the
# first, and hostcfgd sets the second for the row the image starts with.
settings() {
  vlab::ssh "${SL_IP}" "sudo python3 -" <<'PY' | tr -d '\r'
import json, os, re, subprocess, time
run = lambda *a: subprocess.run(a, capture_output=True, text=True).stdout.strip()
def rows(table): return sorted(k.split("|", 1)[1] for k in run("sonic-db-cli", "CONFIG_DB", "KEYS", table + "|*").split())
def show(name, syslog, dns, zone): return "%s=%s,%s,%s" % (name, "+".join(sorted(syslog)), "+".join(sorted(dns)), zone)
conf = open("/etc/rsyslog.conf").read()
resolv = [l.split()[1] for l in open("/etc/resolv.conf") if l.startswith("nameserver ")]
zone = os.path.normpath(os.path.join("/etc", os.readlink("/etc/localtime"))).split("/zoneinfo/")[-1] if os.path.islink("/etc/localtime") else "UTC"
zone = "UTC" if zone == "Etc/UTC" else zone
saved = json.load(open("/etc/sonic/config_db.json"))
print(show("db", rows("SYSLOG_SERVER"), rows("DNS_NAMESERVER"), run("sonic-db-cli", "CONFIG_DB", "HGET", "DEVICE_METADATA|localhost", "timezone")),
      show("running", re.findall(r'^action\(type="omfwd" Target="([^"]+)"', conf, re.M), resolv, zone),
      show("saved", saved.get("SYSLOG_SERVER", {}), saved.get("DNS_NAMESERVER", {}), saved["DEVICE_METADATA"]["localhost"].get("timezone", "")), end="")
pid = run("systemctl", "show", "--property=MainPID", "--value", "rsyslog.service")
age = run("ps", "-o", "etimes=", "-p", pid) if pid not in ("", "0") else ""
print("" if age and time.time() - int(age) >= os.stat("/etc/rsyslog.conf").st_mtime - 2 else " stale")
PY
}
everywhere() { printf 'db=%s running=%s saved=%s\n' "$1" "$1" "$1"; }
no_object() {
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" && -z "$(sc '{.spec.system.syslog}{.spec.system.dns}{.spec.system.timeZone}')" ]] || return 1
  [[ -z "${cut}" || "$(sc '{.spec.l3Interfaces[*].addresses[*]}')" != *"${cut}"* ]]
}

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-system-services-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
restarted=0
changed=0
head_kept=0
updates=""
cut=""
unclean=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $*"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$*" >>"${REPORT}"
}
restored() { [[ "$(settings)" == "${original}" ]]; }
head_step="" # what to do about the head file, for the LEFT ON lines
restore_head() {
  ((head_kept)) || return 0
  vlab::ssh "${SL_IP}" "sudo sh -c 'cat ${HEAD_KEPT} >${HEAD} && cmp ${HEAD_KEPT} ${HEAD}'" >&2
}
cleanup() {
  local rc=$? key
  trap '' TERM INT HUP PIPE
  set +e
  kubectl delete switchsystem "${P}" --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl delete switchl3interface "${P}-cut" --ignore-not-found --wait=false >/dev/null 2>&1
  if ((restarted)) && ! vlab::wait_for 420 5 "${SL_SW}: an applied generation without the scenario's objects" no_object; then
    dump
    left "the scenario's objects in its SwitchConfig. Manual step: delete the SwitchSystem ${P} and the SwitchL3Interface ${P}-cut, wait until the generation is applied, then restore the settings: ${original}${head_step}"
  elif ((changed)); then
    # First, so that every restart of resolv-config that follows reads it.
    restore_head || left "${HEAD} without the lab's DNS server. Manual step${head_step/, and/:}"
    for key in "SYSLOG_SERVER|${BY_HAND}" "SYSLOG_SERVER|${SYSLOG}" "SYSLOG_SERVER|${SYSLOG_2}" "DNS_NAMESERVER|${DNS}" "DNS_NAMESERVER|${DNS_2}"; do
      cdb "DEL '${key}'" >/dev/null
    done
    if [[ -n "${zone_row}" ]]; then
      cdb "HSET 'DEVICE_METADATA|localhost' timezone '${zone_row}'" >/dev/null
    else
      cdb "HDEL 'DEVICE_METADATA|localhost' timezone" >/dev/null
    fi
    vlab::ssh "${SL_IP}" "sudo timedatectl set-timezone '${zone_running}'; sudo systemctl restart rsyslog-config resolv-config" >&2
    vlab::sync_saved_config "${SL_IP}" || left "the running configuration is not saved. Manual step: once no transaction is in flight, 'sudo config save -y'"
    vlab::wait_for 60 5 "${SL_SW}: the settings from before the scenario" restored ||
      left "syslog, DNS or time zone settings: $(settings). Manual step: restore ${original} in CONFIG_DB, run 'sudo timedatectl set-timezone ${zone_running}; sudo systemctl restart rsyslog-config resolv-config', and save${head_step}"
    # resolv-config leaves resolvconf's updates on without static servers.
    [[ "${updates}" != off ]] || vlab::ssh "${SL_IP}" "sudo /sbin/resolvconf --disable-updates" >&2
    ((!head_kept)) || [[ -n "${unclean}" ]] || vlab::ssh "${SL_IP}" "sudo rm -f ${HEAD_KEPT}" >&2
  fi
  if ((restarted)); then
    sl::restore_switchlet ||
      left "a switchlet with the flags of this scenario, or none that is connected. Manual step on the switch: sudo rm -rf ${SL_DROPIN_DIR}; sudo systemctl daemon-reload; sudo systemctl restart ${SL_UNIT}"
  fi
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}

others="$(kubectl get switchsystems -o json | jq -r --arg sw "${SL_SW}" '.items[] | select(.spec.switchRef.name == $sw) | .metadata.name')"
[[ -z "${others}" ]] || vlab::skip "${SL_SW} already has a SwitchSystem: ${others}"
vlab::sync_saved_config "${SL_IP}"
original="$(settings)"
vlab::log "${SL_SW}: before: ${original}"
[[ "${original}" == "db=,,"* ]] || vlab::skip "${SL_SW} already has syslog or DNS servers: ${original}"
zone_row="$(cdb "HGET 'DEVICE_METADATA|localhost' timezone")"
zone_running="${original#* running=}"
zone_running="${zone_running%% *}"
zone_running="${zone_running##*,}"
[[ "${zone_row:-UTC}" == *UTC && "${zone_running}" == *UTC ]] || vlab::skip "${SL_SW} already has a time zone: ${original}"
head_dns="$(vlab::ssh "${SL_IP}" "sudo cat ${HEAD}" | tr -d '\r' | awk '$1 == "nameserver" { print $2; exit }')"
[[ -n "${head_dns}" && "${original#* running=}" == *"${head_dns}"* ]] ||
  vlab::die "${SL_SW}: ${HEAD} has no DNS server in use, which test/emulation/clos/init_setup.sh puts there: ${original}. If ${HEAD_KEPT} is on the switch, an earlier run left it: copy it to ${HEAD} and restart resolv-config"
updates="$(vlab::ssh "${SL_IP}" "sudo /sbin/resolvconf --updates-are-enabled && echo on || echo off" | tr -d '\r')"

trap cleanup EXIT
vlab::log "${SL_SW}: restarting the switchlet with ${host_args[*]}"
restarted=1
sl::run_own "${host_args[@]}" || fail "${SL_SW}: the switchlet did not reconnect with host writes"

# 1. A syslog server that was set by hand.
changed=1
cdb "HSET 'SYSLOG_SERVER|${BY_HAND}' port 1514 protocol tcp severity warn" >/dev/null
vlab::sync_saved_config "${SL_IP}"
by_hand_runs() { [[ "$(settings)" == *" running=${BY_HAND},"* ]]; }
vlab::wait_for 60 3 "${SL_SW}: rsyslog to use ${BY_HAND}" by_hand_runs || fail "${SL_SW}: hostcfgd did not configure ${BY_HAND}: $(settings)"
keep_running_config
saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
before="$(settings)"
gen="$(sl::sc_generation "${SL_SW}")"
system_object "${SYSLOG}" | kubectl apply -f - >/dev/null
vlab::wait_for 240 5 "the first claim with another syslog server to be refused" failed_after "${gen}" ||
  fail "a SwitchSystem that replaces a syslog server set by hand was not refused"
[[ "$(configured message)" == *ForeignConflict*"SYSLOG_SERVER|${BY_HAND}"* ]] || fail "the refusal does not name the row: $(configured message)"
[[ "$(settings)" == "${before}" ]] || fail "the refused generation changed the settings: $(settings), before ${before}"
check_running_config || fail "the refused generation changed CONFIG_DB"
check_object False/RolledBack

gen="$(sl::sc_generation "${SL_SW}")"
system_object "${BY_HAND}" | kubectl apply -f - >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: the syslog server set by hand, taken over"
[[ "$(settings)" == "${before}" ]] || fail "taking the syslog server over changed the settings: $(settings), before ${before}"
check_running_config || fail "taking the syslog server over changed CONFIG_DB"
vlab::check_saved_config "${SL_IP}" "${saved}" || fail "taking the syslog server over changed the saved configuration"
check_object True/Applied

# 2. A DNS server in resolvconf's head file.
before="$(settings)"
gen="$(sl::sc_generation "${SL_SW}")"
system_object "${SYSLOG_2}" "${DNS_2}" "${ZONE_2}" | kubectl apply -f - >/dev/null
vlab::wait_for 240 5 "the first claim of DNS to be refused because of ${head_dns}" failed_after "${gen}" ||
  fail "a SwitchSystem that replaces the DNS server ${head_dns} of ${HEAD} was not refused"
[[ "$(configured message)" == *ForeignConflict*"/etc/resolv.conf ${head_dns}"*"${HEAD%/*}"* ]] ||
  fail "the refusal does not name the DNS server ${head_dns} and ${HEAD%/*}: $(configured message)"
[[ "$(settings)" == "${before}" ]] || fail "the refused generation changed the settings: $(settings), before ${before}"
check_running_config || fail "the refused generation changed CONFIG_DB"
vlab::check_saved_config "${SL_IP}" "${saved}" || fail "the refused generation changed the saved configuration"
check_object False/RolledBack

vlab::ssh "${SL_IP}" "sudo cp ${HEAD} ${HEAD_KEPT}" || vlab::die "${SL_SW}: cannot keep a copy of ${HEAD}"
head_kept=1
head_step=", and 'sudo cp ${HEAD_KEPT} ${HEAD}; sudo systemctl restart resolv-config'"
vlab::ssh "${SL_IP}" "sudo sed -i '/^nameserver /d' ${HEAD} && sudo systemctl restart resolv-config" >&2
head_gone() { local s; s="$(settings)" && [[ "${s}" == "db="* && "${s}" != *"${head_dns}"* ]]; }
vlab::wait_for 60 3 "${SL_SW}: ${head_dns} to be out of use" head_gone ||
  fail "${SL_SW}: still uses ${head_dns} after its removal from ${HEAD}: $(settings)"

# 3. All three settings.
gen="$(sl::sc_generation "${SL_SW}")"
system_object "${SYSLOG}" "${DNS}" "${ZONE}" | kubectl apply -f - >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: syslog, DNS and time zone from its switchlet"
want="$(everywhere "${SYSLOG},${DNS},${ZONE}")"
found="$(settings)"
[[ "${found}" == "${want}" ]] || fail "${SL_SW}: applied, but the switch has ${found}, want ${want}"
check_running_config SYSLOG_SERVER DNS_NAMESERVER DEVICE_METADATA || fail "the generation changed CONFIG_DB beyond the three settings"
check_object True/Applied

# 4. A change that cannot be confirmed: see 057.
target="$(sl::cut_target)" || vlab::die "kube-apiserver's address in ${VLAB_APISERVER_URL} is not an IPv4 address"
up="$(sl::up_port)" || vlab::die "${SL_SW}: no front-panel port that is up"
certificate_lasts() {
  local end
  end="$(sl::cert_field -enddate | sed 's/^[^=]*=//')"
  [[ -n "${end}" ]] && (($(date -u -d "${end}" +%s) - $(date +%s) >= 420))
}
vlab::wait_for 240 5 "the client certificate of ${SL_SW} to be valid for another 7 minutes" certificate_lasts ||
  fail "${SL_SW}: the client certificate ends too soon and was not renewed: $(sl::cert_field -enddate)"
vlab::wait_for 60 3 "${SL_SW}: the switchlet to be connected before the cut" sl::enrolled || fail "${SL_SW}: the switchlet is not connected"
keep_running_config
saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
gen="$(sl::sc_generation "${SL_SW}")"
cut="$(sl::cut_prefix "${target}")"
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
  addresses: ["${cut}"]
---
YAML
  system_object "${SYSLOG_2}" "${DNS_2}" "${ZONE_2}"
} | kubectl apply -f - >/dev/null
vlab::log "${SL_SW}: other settings and ${cut} on ${up} (cuts the path to kube-apiserver) in one generation"
both_rolled_back() {
  failed_after "${gen}" && [[ "$(sc '{.spec.system.timeZone}')" == "${ZONE_2}" ]] &&
    [[ "$(sc '{.spec.l3Interfaces[*].addresses[*]}')" == *"${cut}"* ]]
}
vlab::wait_for 420 5 "the generation with the cut and the other settings to be rolled back" both_rolled_back ||
  fail "the unconfirmed generation was not rolled back"
vlab::wait_for 120 3 "${SL_SW}: the switchlet to reconnect after the rollback" sl::enrolled || fail "${SL_SW}: the switchlet did not reconnect after the rollback"
found="$(settings)"
[[ "${found}" == "${want}" ]] || fail "${SL_SW}: after the rollback the switch has ${found}, want ${want}"
check_running_config || fail "the rollback did not restore CONFIG_DB"
vlab::check_saved_config "${SL_IP}" "${saved}" || fail "the rolled-back generation changed the saved configuration"
check_object False/RolledBack

vlab::log "PASS: ${SL_SW} takes a syslog server over, refuses to replace a DNS server of resolvconf, applies syslog, DNS and time zone settings from its switchlet, and rolls them back"
