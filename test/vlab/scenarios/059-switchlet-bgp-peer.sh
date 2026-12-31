#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the FRR mode of the base configuration, set by the generated ZTP
# script, a BGP peer that is Up in the first generation of a switchlet, and
# BFD for that peer.
#
# On the switchlet leaf from 050 (enrolled first if it is not) and the first
# spine, which share a link on their first front-panel port:
#
# 1. The leaf loses its routing configuration, as a switch that is installed
#    without a routing preset: the image's presets are what the ZTP script
#    refuses to change the FRR mode over. This takes a config reload. FRR stays
#    in traditional mode, in which the lab starts the switches. The spine gets
#    an address on the link and, in vtysh, the leaf as neighbor. Its FRR mode
#    stays as it is.
# 2. The leaf gets spec.baseConfiguration.frrMode Unified. While its switchlet
#    is stopped, a SwitchL3Interface, a SwitchBGP with a prefix and a
#    SwitchBGPPeer with adminState Up are compiled into its SwitchConfig. Then
#    the leaf boots for the first time (sl::first_boot): its ZTP script
#    switches FRR to unified mode, running and saved, and installs the
#    switchlet, with SONiC container access for the FRR checks.
# 3. That generation is applied at the first try: no failed generation, the
#    peer is enabled in CONFIG_DB and config_db.json, FRR has its filter and
#    its prefix limit, and the session to the spine is established.
#
# 4. BFD (spec.bfd) on the running session. The leaf turns it on first, then
#    the spine (in vtysh, with a bfdd that the scenario starts if there is
#    none): BFD comes up and the BGP session is never lost. The leaf's peer
#    gets a hold time of its own, without which FRR 10.4 acts on BFD 30 s late.
#    The leaf refuses to turn BFD off while it is up, and the session stays.
# 5. The spine drops all packets of the session while the link stays up. The
#    leaf's session ends because of BFD within 10 s, measured on the switches,
#    where the hold time is 180 s, and comes back with the packets.
# 6. BFD is turned off as documented: the peer Down, BFD off, the peer Up. Then
#    the spine turns it off too, which the new session survives.
# 7. The same leaf boots for the first time without a saved configuration. Its
#    installation is taken away, it goes back to traditional mode without
#    routing, config_db.json is moved away, and CONFIG_DB gets the table and
#    the device type of SONiC's ZTP, as emulated in 096. The ZTP script sets the
#    mode, running, and writes it with the saved configuration. The same
#    generation applies, and a reload of the saved configuration, which is
#    what a reboot loads, keeps the mode.
#
# EVPN peers are in 061.
#
# At the end, also on failure, the objects and the base configuration are
# deleted, the leaf's config_db.json from before the scenario is reloaded and
# the leaf enrolls once more, so 060 finds it as 050 left it. The spine's
# neighbor, address, packet filter and bfdd are removed. What cannot be cleaned up is named in
# LEFT ON lines of scenarios/switchlet-bgp-peer-cleanup.log in the
# artifacts, and the scenario exits VLAB_UNCLEAN_CODE.
# vlab-scenario-timeout: 2700
# vlab-scenario-kill-after: 1800

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

P="vlab-059"
BACKUP="/root/vlab-059-config_db.json"
SAVED="/etc/sonic/config_db.json"
# The configuration the leaf has in 7. while it has no config_db.json.
KEPT="/root/vlab-059-first-boot.json"
LEAF_ADDR="192.0.2.1"
SPINE_ADDR="192.0.2.2"
LEAF_ASN=65059
# Only for a spine without a BGP instance.
SPINE_ASN=65060

vlab::require jq
sl::require
sl::pick
SPINE=""
for s in "${SL_OTHERS[@]}"; do
  if [[ "${s}" == *spine* ]]; then
    SPINE="${s}"
    break
  fi
done
[[ -n "${SPINE}" ]] || vlab::skip "the lab has no spine"
SPINE_IP="$(sl::switch_field "${SPINE}" '{.spec.management.host}')"
[[ -n "${SPINE_IP}" ]] || vlab::die "${SPINE}: no management host"
sl::ensure_switchlet

cdb() { sl::cdb "${SL_IP}" "$1"; }
sc() { sl::sc_field "${SL_SW}" "$1"; }
first_port() { sl::cdb "$1" "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | head -n 1; }
vtysh_on() { # IP COMMAND...: vtysh in the bgp container
  local ip="$1" flags="" c
  shift
  for c in "$@"; do flags+=" -c $(printf '%q' "${c}")"; done
  vlab::ssh "${ip}" "docker exec bgp vtysh${flags}" </dev/null | tr -d '\r'
}
dump() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o yaml >&2 || true
  sl::switchlet_log "" | tail -n 60 >&2 || true
  vtysh_on "${SL_IP}" "show running-config" >&2 || true
  vtysh_on "${SL_IP}" "show bgp summary" >&2 || true
  vtysh_on "${SPINE_IP}" "show bgp summary" >&2 || true
  # Why and how long ago the session was reset, and since when BFD is up or
  # down, on both ends.
  vtysh_on "${SL_IP}" "show bgp neighbors ${SPINE_ADDR}" "show bfd peers" >&2 || true
  vtysh_on "${SPINE_IP}" "show bgp neighbors ${LEAF_ADDR}" "show bfd peers" >&2 || true
}
fail() {
  dump
  vlab::die "$*"
}

reload_config() { sl::reload_config "$1" "${BACKUP}"; }
daemon_runs() { grep -qE "^$1 +RUNNING" <<<"$(vlab::ssh "${SL_IP}" "docker exec bgp supervisorctl status" 2>/dev/null </dev/null | tr -d '\r')"; }
# frr_mode prints the two fields of the FRR mode, running and saved.
frr_mode() {
  vlab::ssh "${SL_IP}" "sudo python3 -" <<'EOF' | tr -d '\r'
import json, subprocess
live = json.loads(subprocess.check_output(["sonic-cfggen", "-d", "--print-data"], stderr=subprocess.DEVNULL))
with open("/etc/sonic/config_db.json") as f:
    saved = json.load(f)
for name, db in (("running", live), ("saved", saved)):
    meta = db["DEVICE_METADATA"]["localhost"]
    print(name, meta.get("frr_mgmt_framework_config"), meta.get("docker_routing_config_mode"), end=" ")
EOF
}
remove_base() { # the lab's switches have no base configuration
  [[ -z "$(sl::switch_field "${SL_SW}" '{.spec.baseConfiguration}')" ]] ||
    kubectl patch switch "${SL_SW}" --type=json -p '[{"op": "remove", "path": "/spec/baseConfiguration"}]' >/dev/null
}
port_up() { [[ "$(vlab::ssh "${SL_IP}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${port}' oper_status" </dev/null | tr -d '\r')" == up ]]; }

# rule on|off|gone: the spine drops the packets of the session in both
# directions, no longer does, or has no such rule. "on" sets both rules at
# once and prints the spine's uptime in seconds before and after that.
rule() {
  local cmd
  case "$1" in
  on) cmd="read -r before _ </proc/uptime; printf '%s\n' '*filter' '-I INPUT -s ${LEAF_ADDR} -j DROP' '-I OUTPUT -d ${LEAF_ADDR} -j DROP' COMMIT | iptables-restore -w 10 --noflush && read -r after _ </proc/uptime && echo \"\${before%.*} \${after%.*}\"" ;;
  off) cmd="while iptables -w 10 -D INPUT -s ${LEAF_ADDR} -j DROP 2>/dev/null; do :; done; while iptables -w 10 -D OUTPUT -d ${LEAF_ADDR} -j DROP 2>/dev/null; do :; done" ;;
  gone) cmd="rules=\$(iptables -w 10 -S) && ! grep -qF -- '${LEAF_ADDR}/32 -j DROP' <<<\"\${rules}\"" ;;
  esac
  vlab::ssh "${SPINE_IP}" "sudo bash -c $(printf '%q' "${cmd}")" </dev/null
}
spine_bfdd_runs() { [[ "$(vlab::ssh "${SPINE_IP}" "docker exec bgp pgrep -x bfdd >/dev/null && echo yes || echo no" </dev/null | tr -d '\r')" == yes ]]; }

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-bgp-peer-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
leaf_changed=""
spine_addressed=""
spine_neighbor=""
spine_instance=""
spine_blocked=""
spine_bfdd=""
unclean=""
left() { # SWITCH MESSAGE
  unclean=yes
  vlab::log "LEFT ON $1: $2"
  printf 'LEFT ON %s: %s\n' "$1" "$2" >>"${REPORT}"
}
objects_gone() {
  local names
  names="$(kubectl get switchbgppeer/"${P}" switchbgp/"${P}" switchl3interface/"${P}" --ignore-not-found -o name 2>/dev/null)" && [[ -z "${names}" ]]
}
settled() { # the newest generation is applied and has no BGP
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" && -z "$(sc '{.spec.bgpPeers[*].address}')" ]]
}
cleanup() {
  local rc=$? restore
  trap '' TERM INT HUP PIPE
  set +e
  if [[ -n "${leaf_changed}" ]]; then
    kubectl delete switchbgppeer/"${P}" switchbgp/"${P}" switchl3interface/"${P}" --ignore-not-found --wait=false >/dev/null
    vlab::wait_for 120 5 "the scenario's objects to go" objects_gone ||
      left "${SL_SW}" "the objects ${P} in the cluster. Manual step: find out what holds their finalizers and delete switchbgppeer, switchbgp and switchl3interface ${P}"
    remove_base || left "${SL_SW}" "spec.baseConfiguration of its Switch object. Manual step: remove it"
    restore="Manual step: on the switch, stop ${SL_UNIT}, wait until its transaction journal has no \"entry\", copy ${BACKUP} to /etc/sonic/config_db.json, run 'sudo config reload -y' and remove ${BACKUP}; then enroll the leaf again with 050"
    # A failure in 4. can leave the leaf without a saved configuration.
    vlab::ssh "${SL_IP}" "sudo bash -c 'test -e ${SAVED} || test ! -e ${KEPT} || cp ${KEPT} ${SAVED}'"
    if ! reload_config backup; then
      left "${SL_SW}" "the configuration of the scenario (no preset routing, perhaps unified FRR mode). ${restore}"
    elif ! vlab::wait_for 300 10 "bgpcfgd on ${SL_SW}" daemon_runs bgpcfgd; then
      left "${SL_SW}" "bgp does not run bgpcfgd after the configuration was put back. ${restore}"
    # sl::first_boot exits on failure.
    elif ! (sl::first_boot) || ! vlab::wait_for 300 5 "${SL_SW}: the generation without the peer" settled; then
      left "${SL_SW}" "its configuration is back, but its switchlet does not deliver it. Manual step: read the switchlet's log, and enroll the leaf again with 050"
    else
      vlab::ssh "${SL_IP}" "sudo rm -f ${BACKUP} ${KEPT}" || left "${SL_SW}" "${BACKUP} or ${KEPT}. Manual step: remove them"
    fi
  fi
  if [[ -n "${spine_blocked}" ]]; then
    rule off
    rule gone || left "${SPINE}" "iptables rules that drop the packets of ${LEAF_ADDR}. Manual step: on the switch, delete them from INPUT and OUTPUT with 'sudo iptables -D'"
  fi
  if [[ -n "${spine_neighbor}" ]]; then
    if [[ -n "${spine_instance}" ]]; then
      vtysh_on "${SPINE_IP}" "configure terminal" "no router bgp ${spine_asn}" >&2
    else
      vtysh_on "${SPINE_IP}" "configure terminal" "router bgp ${spine_asn}" "no neighbor ${LEAF_ADDR}" >&2
    fi
    config="$(vtysh_on "${SPINE_IP}" "show running-config")"
    if [[ -z "${config}" ]] || grep -qF "neighbor ${LEAF_ADDR} " <<<"${config}"; then
      left "${SPINE}" "the BGP neighbor ${LEAF_ADDR}. Manual step: in vtysh, 'no neighbor ${LEAF_ADDR}' in 'router bgp ${spine_asn}'"
    fi
  fi
  if [[ -n "${spine_bfdd}" ]]; then
    vlab::ssh "${SPINE_IP}" "docker exec bgp pkill -x bfdd" </dev/null
    sleep 2
    [[ "$(vlab::ssh "${SPINE_IP}" "docker exec bgp pgrep -x bfdd >/dev/null || echo gone" </dev/null | tr -d '\r')" == gone ]] ||
      left "${SPINE}" "a bfdd in the bgp container. Manual step: docker exec bgp pkill -x bfdd"
  fi
  if [[ -n "${spine_addressed}" ]]; then
    sl::cdb "${SPINE_IP}" "DEL 'INTERFACE|${spine_port}|${SPINE_ADDR}/30'" >/dev/null
    if [[ "$(sl::cdb "${SPINE_IP}" "EXISTS 'INTERFACE|${spine_port}|${SPINE_ADDR}/30'")" != 0 ]] || ! vlab::sync_saved_config "${SPINE_IP}"; then
      left "${SPINE}" "the address ${SPINE_ADDR}/30 on ${spine_port}. Manual step: sudo config interface ip remove ${spine_port} ${SPINE_ADDR}/30; sudo config save -y"
    fi
  fi
  rm -rf "${work}"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
trap cleanup EXIT

port="$(first_port "${SL_IP}")"
spine_port="$(first_port "${SPINE_IP}")"
[[ -n "${port}" && -n "${spine_port}" ]] || vlab::die "no front-panel port"
[[ "$(vlab::ssh "${SL_IP}" "sudo test -e ${BACKUP} && echo yes || echo no" | tr -d '\r')" == no ]] ||
  vlab::die "${SL_SW}: ${BACKUP} is left from an earlier run that could not restore the leaf; restore it first"
objects_gone || vlab::die "objects ${P} exist before the scenario"
[[ -z "$(sl::switch_field "${SL_SW}" '{.spec.baseConfiguration}')" ]] || vlab::die "${SL_SW}: it has a base configuration before the scenario"
[[ -z "$(sc '{.spec.bgp[*].localASN}')" ]] || vlab::die "${SL_SW}: its SwitchConfig has BGP before the scenario"

# The FRR checks need the container access of the ZTP script's flags.
sl::has_flag sonic-container-socket || vlab::die "${SL_SW}: the installed switchlet has no access to the SONiC containers"

# 1. The two ends of the link.
vlab::log "1. ${SPINE}: ${SPINE_ADDR}/30 on ${spine_port} and the neighbor ${LEAF_ADDR}"
[[ "$(sl::cdb "${SPINE_IP}" "EXISTS 'INTERFACE|${spine_port}'")" == 1 ]] || vlab::skip "${SPINE}: ${spine_port} is not a routed port"
spine_addressed=yes
sl::cdb "${SPINE_IP}" "HSET 'INTERFACE|${spine_port}|${SPINE_ADDR}/30' NULL NULL" >/dev/null
spine_asn="$(vtysh_on "${SPINE_IP}" "show running-config" | sed -n 's/^router bgp \([0-9]*\)$/\1/p' | head -n 1)"
if [[ -z "${spine_asn}" ]]; then
  spine_asn="${SPINE_ASN}"
  spine_instance=yes
fi
spine_neighbor=yes
vtysh_on "${SPINE_IP}" "configure terminal" "router bgp ${spine_asn}" "neighbor ${LEAF_ADDR} remote-as ${LEAF_ASN}" \
  "address-family ipv4 unicast" "neighbor ${LEAF_ADDR} activate" >&2

vlab::log "1. ${SL_SW}: traditional FRR mode without routing configuration (config reload)"
leaf_changed=yes
reload_config bare || vlab::die "${SL_SW}: loading the configuration without routing failed"
vlab::wait_for 300 10 "bgpcfgd on ${SL_SW}" daemon_runs bgpcfgd || vlab::die "${SL_SW}: bgp does not run bgpcfgd in traditional mode"
! daemon_runs frrcfgd || vlab::die "${SL_SW}: bgp runs frrcfgd before the ZTP script; the scenario proves nothing"
mode="$(frr_mode)"
[[ "${mode}" =~ ^running\ (None|false)\ (None|separated)\ saved\ (None|false)\ (None|separated)\ $ ]] || vlab::die "${SL_SW}: FRR is not in traditional mode before the ZTP script: ${mode}"
vlab::wait_for 180 5 "${SL_SW}: ${port} up" port_up || vlab::die "${SL_SW}: ${port} is not up after the reload"

# 2. The first generation, complete before the switch reads it.
kubectl patch switch "${SL_SW}" --type=merge -p '{"spec": {"baseConfiguration": {"frrMode": "Unified"}}}' >/dev/null
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  name: ${port}
  addresses: ["${LEAF_ADDR}/30"]
---
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchBGP
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  localASN: ${LEAF_ASN}
  routerID: ${LEAF_ADDR}
  prefixes: ["192.0.2.0/30"]
---
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchBGPPeer
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  address: ${SPINE_ADDR}
  remoteASN: ${spine_asn}
  localAddress: ${LEAF_ADDR}
  addressFamilies: ["ipv4Unicast"]
  adminState: Up
EOF
compiled() {
  [[ "$(sc '{.spec.bgpPeers[*].address} {.spec.bgpPeers[*].adminState} {.spec.bgp[*].prefixes[*]}')" == "${SPINE_ADDR} Up 192.0.2.0/30" &&
    "$(sc '{.spec.l3Interfaces[*].addresses[*]}')" == *"${LEAF_ADDR}/30"* && "$(sc '{.spec.system.frrMode}')" == Unified ]]
}
vlab::wait_for 120 3 "a SwitchConfig of ${SL_SW} with the peer Up" compiled || fail "${SL_SW}: the SwitchConfig does not have the peer"
vlab::log "2. ${SL_SW}: first boot with generation $(sc '{.metadata.generation}'), which has the peer ${SPINE_ADDR} Up"
sl::first_boot
mode="$(frr_mode)"
[[ "${mode}" == "running true unified saved true unified " ]] || fail "${SL_SW}: the ZTP script did not set the FRR mode: ${mode}"
daemon_runs frrcfgd || fail "${SL_SW}: bgp does not run frrcfgd after the ZTP script"
! daemon_runs bgpcfgd || fail "${SL_SW}: bgp still runs bgpcfgd after the ZTP script"
vlab::log "2. ${SL_SW}: its ZTP script switched FRR to unified mode"
# The new provisioning generation has a new SwitchConfig.
sl::wait_applied "${SL_SW}" "" "${SL_SW}: the first generation, with the peer Up"

# 3. One generation was enough, and the peer has its policy.
failed="$(sc '{.status.failedGeneration}')"
[[ "${failed:-0}" == 0 ]] || fail "${SL_SW}: a generation was rolled back"
[[ "$(cdb "HGET 'BGP_NEIGHBOR|default|${SPINE_ADDR}' admin_status")" == up ]] || fail "${SL_SW}: the peer is not enabled in CONFIG_DB"
saved="$(vlab::ssh "${SL_IP}" "sudo python3 -c 'import json; print(json.load(open(\"/etc/sonic/config_db.json\"))[\"BGP_NEIGHBOR\"][\"default|${SPINE_ADDR}\"][\"admin_status\"])'" | tr -d '\r')"
[[ "${saved}" == up ]] || fail "${SL_SW}: the enabled peer is not in config_db.json"
config="$(vtysh_on "${SL_IP}" "show running-config")"
for line in "neighbor ${SPINE_ADDR} prefix-list .* out" "neighbor ${SPINE_ADDR} maximum-prefix 1000" "network 192.0.2.0/30"; do
  grep -qE "^ +${line}" <<<"${config}" || fail "${SL_SW}: FRR has no line '${line}'"
done
established() {
  [[ "$(vtysh_on "${SL_IP}" "show bgp ipv4 unicast summary json" | jq -r --arg p "${SPINE_ADDR}" '.peers[$p].state // empty' 2>/dev/null)" == Established ]]
}
vlab::wait_for 180 5 "${SL_SW}: the session to ${SPINE_ADDR}" established || fail "${SL_SW}: the BGP session to ${SPINE} is not established"

# 4. BFD on the running session.
neighbor() { # JQ_FILTER: of the leaf's BGP neighbor
  vtysh_on "${SL_IP}" "show bgp neighbors ${SPINE_ADDR} json" | jq -r --arg p "${SPINE_ADDR}" ".[\$p] | $1" 2>/dev/null
}
# session identifies the running session: another one has other counters.
session() { neighbor '"\(.bgpState) \(.connectionsEstablished) \(.connectionsDropped)"'; }
bfd_is() { [[ "$(vtysh_on "${SL_IP}" "show bfd peers json" | jq -r --arg p "${SPINE_ADDR}" '.[] | select(.peer == $p) | .status' 2>/dev/null)" == "$1" ]]; }
same_session() { # WHAT
  local now
  now="$(session)"
  [[ "${now}" == "${running}" ]] || fail "${SL_SW}: $1: the BGP session was lost: '${running}' before, '${now}' now"
}
patch_peer() { kubectl patch switchbgppeer "${P}" --type=merge -p "{\"spec\": $1}" >/dev/null; }
apply_peer() { # SPEC WHAT
  local g
  g="$(sl::sc_generation "${SL_SW}")"
  patch_peer "$1"
  sl::wait_applied "${SL_SW}" "${g}" "${SL_SW}: $2"
}
spine_bfd() { vtysh_on "${SPINE_IP}" "configure terminal" "router bgp ${spine_asn}" "$1neighbor ${LEAF_ADDR} bfd" >&2; }

running="$(session)"
[[ "${running}" == "Established "* ]] || fail "${SL_SW}: the session cannot be read: '${running}'"
apply_peer '{"bfd": {"enabled": true}}' "BFD on, the spine without it"
[[ "$(cdb "HGET 'BGP_NEIGHBOR|default|${SPINE_ADDR}' bfd")" == true ]] || fail "${SL_SW}: BFD is not in CONFIG_DB"
grep -qE "^ +neighbor ${SPINE_ADDR} bfd" <<<"$(vtysh_on "${SL_IP}" "show running-config")" || fail "${SL_SW}: BFD is not in FRR"
# FRR 10.4 ends the session 30 s after BFD, unless the peer has a hold time of
# its own. It prints the line also for the default timers.
grep -qE "^ +neighbor ${SPINE_ADDR} timers 60 180" <<<"$(vtysh_on "${SL_IP}" "show running-config")" || fail "${SL_SW}: the peer has no hold time of its own in FRR"
sleep 10
! bfd_is up || fail "${SL_SW}: BFD is up although the spine does not run it"
same_session "BFD on on one side"

if ! spine_bfdd_runs; then
  spine_bfdd=yes
  vlab::ssh "${SPINE_IP}" "docker exec bgp /usr/lib/frr/bfdd -A 127.0.0.1 -d" </dev/null >&2
  vlab::wait_for 30 2 "bfdd on ${SPINE}" spine_bfdd_runs || fail "${SPINE}: bfdd does not start"
fi
spine_bfd ""
vlab::wait_for 60 2 "BFD between ${SL_SW} and ${SPINE}" bfd_is up || fail "${SL_SW}: BFD does not come up"
sleep 10
same_session "BFD on on both sides"
vlab::log "4. ${SL_SW}: BFD is up, the BGP session was kept (${running})"

generation="$(sl::sc_generation "${SL_SW}")"
patch_peer '{"bfd": {"enabled": false}}'
sl::wait_sc_generation_after "${SL_SW}" "${generation}" || fail "${SL_SW}: BFD off is not compiled"
refused="$(sl::sc_generation "${SL_SW}")"
is_refused() { [[ "$(sc '{.status.failedGeneration}')" == "${refused}" ]]; }
vlab::wait_for 300 5 "generation ${refused} to be refused" is_refused || fail "${SL_SW}: BFD was turned off while it is up"
message="$(sc '{.status.conditions[?(@.type=="Configured")].message}')"
[[ "${message}" == *"BFD session is up"* ]] || fail "${SL_SW}: the refusal does not name the BFD session: ${message}"
bfd_is up || fail "${SL_SW}: BFD is not up after the refusal"
same_session "the refused change"
apply_peer '{"bfd": {"enabled": true}}' "BFD on again after the refusal"
same_session "the declared BFD put back"
vlab::log "4. ${SL_SW}: turning BFD off while it is up is refused, the session was kept"

# 5. The link stays up, but nothing passes.
hold="$(neighbor '.bgpTimerHoldTimeMsecs / 1000 | floor')"
[[ "${hold}" =~ ^[1-9][0-9]*$ ]] || fail "${SL_SW}: the hold time cannot be read: '${hold}'"
ended() { local s; s="$(neighbor .bgpState)"; [[ -n "${s}" && "${s}" != null && "${s}" != Established ]]; }
# bfd_reset: BFD on the leaf ended the last session. FRR 10.7 says so. FRR
# 10.4 only says that it sent a notification, which it also does when the hold
# timer expires (0400), and has the cause in the code: 060A is Cease/BFD Down.
bfd_reset() {
  [[ "$(neighbor '"\(.lastResetDueTo)/\(.lastErrorCodeSubcode)"')" =~ ^(BFD\ down\ initiated/.*|BGP\ Notification\ send/060A)$ ]]
}
# took prints at most how many seconds after the cut the session ended. Both
# are ages on the switch where it happened, so the time that the scenario's own
# commands take does not count. The spine's age is read last: a slow read can
# only make the result larger, and the smallest of five counts.
took() {
  local reset now best=""
  for _ in 1 2 3 4 5; do
    reset="$(neighbor '.lastResetTimerMsecs / 1000 | floor')"
    now="$(vlab::ssh "${SPINE_IP}" "cut -d. -f1 /proc/uptime" </dev/null | tr -d '\r')"
    [[ "${reset}" =~ ^[0-9]+$ && "${now}" =~ ^[0-9]+$ ]] || continue
    [[ -n "${best}" ]] && ((now - cut_at - reset >= best)) || best=$((now - cut_at - reset))
  done
  echo "${best}"
}
same_session "the wait for the cut"
spine_blocked=yes
started=${SECONDS}
cut="$(rule on | tr -d '\r')" || fail "${SPINE}: cannot drop the packets of ${LEAF_ADDR}"
[[ "${cut}" =~ ^([0-9]+)\ ([0-9]+)$ ]] || fail "${SPINE}: no time of the cut: '${cut}'"
cut_at="${BASH_REMATCH[2]}"
vlab::log "5. ${SPINE}: drops the packets of ${LEAF_ADDR}; the command took $((SECONDS - started)) s, $((BASH_REMATCH[2] - BASH_REMATCH[1])) s of it for the rules"
vlab::wait_for "$((hold + 30))" 1 "the session to end" ended || fail "${SL_SW}: the session does not end"
elapsed="$(took)"
reason="$(neighbor '"\(.lastResetDueTo), \(.lastNotificationReason // "no notification")"')"
port_up || fail "${SL_SW}: ${port} went down; the scenario proves nothing about BFD"
[[ -n "${elapsed}" ]] || fail "${SL_SW}: the time of the reset cannot be read"
bfd_reset || fail "${SL_SW}: the session ended ${elapsed} s after the cut because of '${reason}', not of BFD"
# BFD needs about 1 s; both ages are whole seconds.
((elapsed >= -2 && elapsed <= 10)) || fail "${SL_SW}: the session ended ${elapsed} s after the cut, not within 10 s"
((hold >= 30)) || fail "${SL_SW}: the hold time is ${hold} s, too short to tell it from BFD"
vlab::log "5. ${SL_SW}: the session ended at most ${elapsed} s after the cut (${reason}), ${port} is up and the hold time is ${hold} s"
rule off
rule gone || fail "${SPINE}: the packet filter is still there"
spine_blocked=""
vlab::wait_for 300 5 "${SL_SW}: the session to come back" established || fail "${SL_SW}: the session does not come back"
vlab::wait_for 60 2 "BFD to come back" bfd_is up || fail "${SL_SW}: BFD does not come back"

# 6. The documented way to turn it off.
apply_peer '{"adminState": "Down"}' "the peer Down"
apply_peer '{"bfd": {"enabled": false}}' "BFD off"
apply_peer '{"adminState": "Up"}' "the peer Up"
vlab::wait_for 300 5 "${SL_SW}: the session without BFD" established || fail "${SL_SW}: the session does not come back without BFD"
! grep -qE "^ +neighbor ${SPINE_ADDR} bfd" <<<"$(vtysh_on "${SL_IP}" "show running-config")" || fail "${SL_SW}: BFD is still in FRR"
! grep -qE "^ +neighbor ${SPINE_ADDR} timers" <<<"$(vtysh_on "${SL_IP}" "show running-config")" || fail "${SL_SW}: the hold time written for BFD is still in FRR"
running="$(session)"
spine_bfd "no "
sleep 10
same_session "BFD off on the spine"

# 7. The same without a saved configuration.
vlab::log "7. ${SL_SW}: back to traditional FRR mode without routing and without a switchlet"
sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
sl::reload_config bare "${KEPT}" || vlab::die "${SL_SW}: loading the configuration without routing failed"
vlab::wait_for 300 10 "bgpcfgd on ${SL_SW}" daemon_runs bgpcfgd || vlab::die "${SL_SW}: bgp does not run bgpcfgd in traditional mode"
vlab::wait_for 180 5 "${SL_SW}: ${port} up" port_up || vlab::die "${SL_SW}: ${port} is not up after the reload"
gen="$(sl::open_window)"
vlab::ssh "${SL_IP}" "sudo mv ${SAVED} ${KEPT}"
cdb "HSET 'DEVICE_METADATA|localhost' type not-provisioned" >/dev/null
cdb "HSET 'ZTP|mode' profile active inband false out-of-band true ipv4 true ipv6 true" >/dev/null
vlab::log "7. ${SL_SW}: first boot without ${SAVED}"
sl::run_ztp "${gen}" || fail "${SL_SW}: the first boot failed"
mode="$(frr_mode)"
[[ "${mode}" == "running true unified saved true unified " ]] || fail "${SL_SW}: the first boot did not set the FRR mode: ${mode}"
daemon_runs frrcfgd || fail "${SL_SW}: bgp does not run frrcfgd after the first boot"
! daemon_runs bgpcfgd || fail "${SL_SW}: bgp still runs bgpcfgd after the first boot"
# The end of ZTP.
cdb "DEL 'ZTP|mode'" >/dev/null
sl::wait_enrolled
sl::wait_applied "${SL_SW}" "" "${SL_SW}: the first generation after a first boot without a saved configuration"
vlab::wait_for 180 5 "${SL_SW}: the session to ${SPINE_ADDR}" established || fail "${SL_SW}: the BGP session to ${SPINE} is not established after the first boot"
vlab::log "7. ${SL_SW}: loading its saved configuration, as a reboot does"
vlab::ssh "${SL_IP}" "sudo cp ${SAVED} ${KEPT}"
sl::reload_config backup "${KEPT}" || vlab::die "${SL_SW}: loading the saved configuration failed"
vlab::wait_for 300 10 "frrcfgd on ${SL_SW}" daemon_runs frrcfgd || fail "${SL_SW}: bgp does not run frrcfgd after the reload"
mode="$(frr_mode)"
[[ "${mode}" == "running true unified saved true unified " ]] || fail "${SL_SW}: the FRR mode did not survive the reload: ${mode}"

vlab::log "PASS: ${SL_SW}: its ZTP script set FRR mode Unified, with and without a saved configuration; the first generation of its switchlet created the BGP peer ${SPINE_ADDR} with its policy and enabled it, and the session to ${SPINE} is established. BFD was turned on without losing it, and ended it at most ${elapsed} s after packets stopped passing"
