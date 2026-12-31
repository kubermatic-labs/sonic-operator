#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the FRR mode of the base configuration, set by the generated ZTP
# script, and a BGP peer that is Up in the first generation of a switchlet.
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
# 4. The same leaf boots for the first time without a saved configuration. Its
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
# neighbor and address are removed. What cannot be cleaned up is named in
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
# The configuration the leaf has in 4. while it has no config_db.json.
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

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-bgp-peer-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
leaf_changed=""
spine_addressed=""
spine_neighbor=""
spine_instance=""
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

# 4. The same without a saved configuration.
vlab::log "4. ${SL_SW}: back to traditional FRR mode without routing and without a switchlet"
sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
sl::reload_config bare "${KEPT}" || vlab::die "${SL_SW}: loading the configuration without routing failed"
vlab::wait_for 300 10 "bgpcfgd on ${SL_SW}" daemon_runs bgpcfgd || vlab::die "${SL_SW}: bgp does not run bgpcfgd in traditional mode"
vlab::wait_for 180 5 "${SL_SW}: ${port} up" port_up || vlab::die "${SL_SW}: ${port} is not up after the reload"
gen="$(sl::open_window)"
vlab::ssh "${SL_IP}" "sudo mv ${SAVED} ${KEPT}"
cdb "HSET 'DEVICE_METADATA|localhost' type not-provisioned" >/dev/null
cdb "HSET 'ZTP|mode' profile active inband false out-of-band true ipv4 true ipv6 true" >/dev/null
vlab::log "4. ${SL_SW}: first boot without ${SAVED}"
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
vlab::log "4. ${SL_SW}: loading its saved configuration, as a reboot does"
vlab::ssh "${SL_IP}" "sudo cp ${SAVED} ${KEPT}"
sl::reload_config backup "${KEPT}" || vlab::die "${SL_SW}: loading the saved configuration failed"
vlab::wait_for 300 10 "frrcfgd on ${SL_SW}" daemon_runs frrcfgd || fail "${SL_SW}: bgp does not run frrcfgd after the reload"
mode="$(frr_mode)"
[[ "${mode}" == "running true unified saved true unified " ]] || fail "${SL_SW}: the FRR mode did not survive the reload: ${mode}"

vlab::log "PASS: ${SL_SW}: its ZTP script set FRR mode Unified, with and without a saved configuration; the first generation of its switchlet created the BGP peer ${SPINE_ADDR} with its policy and enabled it, and the session to ${SPINE} is established"
