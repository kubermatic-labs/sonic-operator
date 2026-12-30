#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: an L2VNI between two VTEPs, delivered by their switchlets.
#
# The switchlet leaf from 050 and the first spine (both enrolled first if they
# are not) share a link on their first front-panel port. Both are VTEPs:
#
# 1. Both get what a base configuration with frrMode Unified leaves: FRR in
#    unified mode and no BGP configuration (a config reload, as in 059). Their
#    switchlets restart with redundancy in the write ceiling, which EVPN needs.
# 2. One generation per switch brings the whole fabric: the address on the link,
#    a loopback as VTEP address, BGP with that loopback as prefix and the peer's
#    as the only prefix accepted from it, a VLAN, the VXLAN tunnel, the L2VNI,
#    the EVPN advertisement, and the BGP and EVPN peer with adminState Up. The leaf's network card behind the link is down when its
#    switchlet starts: the kernel still reports a carrier, SONiC reports the port
#    as down, and the generation is rolled back as not ready, with nothing of the
#    overlay saved. With the card up again the same generation is applied. The
#    spine's applies at the first try. The switchlet's own checks (reviewed
#    frrcfgd, YANG model and FRR version, the VLAN/VNI map in ASIC_DB) run as on
#    hardware.
# 3. The EVPN session is established, each side has the VNI with the other as
#    remote VTEP, received its type-3 route, and reaches it over the link.
# 4. The lab client sends frames into the leaf's VLAN: the spine receives the
#    client's MAC address as a type-2 route and the frame itself over VXLAN.
#    Then the spine's bgp container restarts, as in a reboot: with the
#    configuration SONiC generates at its start, both sides have the session,
#    the VNI and the route to the other VTEP again.
# 5. The leaf gets the state that a switchlet from before #372 leaves: the field
#    send_community in the row of its EVPN peer, in CONFIG_DB, config_db.json and
#    the switchlet's journal. The next generation, a routed port next to the
#    overlay, removes the field without ending the session, and the overlay
#    survives a restart of the leaf's bgp container as well.
# 6. With the leaf's peers and its advertisement Down, the session ends and the
#    spine loses the leaf's routes. The deleted objects leave the EVPN rows on
#    the switch, which the SwitchConfig reports as DeleteBlocked.
#
# On a SONiC release whose frrcfgd, YANG model or FRR version the switchlet does
# not know (every one but 202511), step 2 is instead: the generation is refused,
# no VXLAN row reaches CONFIG_DB or config_db.json, and the scenario ends.
#
# At the end, also on failure, the objects are deleted, the config_db.json from
# before the scenario is reloaded on both switches and both enroll once more,
# the leaf last, so 065 finds it as 060 left it. What cannot be cleaned up is
# named in LEFT ON lines of scenarios/switchlet-l2vni-cleanup.log in the
# artifacts, and the scenario exits VLAB_UNCLEAN_CODE.
# vlab-scenario-timeout: 2700
# vlab-scenario-kill-after: 2400

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

P="vlab-061"
BACKUP="/root/vlab-061-config_db.json"
VLAN=761
VNI=10761
RT="65000:${VNI}"
TUNNEL="vtep761"
LO="Loopback61"
# A routed port next to the overlay.
EXTRA_ADDR="203.0.113.61/32"
# The client's address, and one in its subnet that nothing has.
CLIENT_ADDR="198.51.100.129/25"
CLIENT_TARGET="198.51.100.130"

vlab::require jq
sl::require
sl::pick
LEAF="${SL_SW}"
SPINE=""
for s in "${SL_OTHERS[@]}"; do
  if [[ "${s}" == *spine* ]]; then
    SPINE="${s}"
    break
  fi
done
[[ -n "${SPINE}" ]] || vlab::skip "the lab has no spine"
# A lab switch's own values: its link address, VTEP address and ASN.
declare -A LINK=(["${LEAF}"]=192.0.2.1 ["${SPINE}"]=192.0.2.2)
declare -A VTEP=(["${LEAF}"]=198.51.100.61 ["${SPINE}"]=198.51.100.62)
declare -A ASN=(["${LEAF}"]=65061 ["${SPINE}"]=65062)
declare -A PEER=(["${LEAF}"]="${SPINE}" ["${SPINE}"]="${LEAF}")
declare -A IP PORT FAILED GENERATION ARGS
# The spine first: the switch that enrolls last keeps spec.ztp (sl::open_window).
SWITCHES=("${SPINE}" "${LEAF}")
for s in "${SWITCHES[@]}"; do
  sl::use "${s}"
  sl::ensure_switchlet
  IP["${s}"]="${SL_IP}"
done

cdb() { sl::cdb "${IP[$1]}" "$2"; }             # SWITCH COMMAND
sc() { sl::sc_field "$1" "$2"; }                # SWITCH JSONPATH
on() { vlab::ssh "${IP[$1]}" "$2" </dev/null | tr -d '\r'; } # SWITCH COMMAND
vtysh_on() { on "$1" "docker exec bgp vtysh -c $(printf '%q' "$2")"; } # SWITCH COMMAND
# record SWITCH writes every state of FRR's EVPN configuration and of its rows in
# CONFIG_DB to a file while a generation is applied: after a rollback neither
# is left. It stops when its file on the switch is gone (stop_records).
RECORDING="/tmp/vlab-l2vni-recording"
declare -A RECORDER RECORD
record() {
  local command
  # shellcheck disable=SC2016 # expanded on the switch
  command='touch '"${RECORDING}"'; last=""; end=$((SECONDS + 420)); while [ -e '"${RECORDING}"' ] && [ "$SECONDS" -lt "$end" ]; do
    now="$(docker exec bgp vtysh -c "show running-config" 2>&1 | sed -n "/^router bgp/,/^exit$/p"
      sonic-db-cli CONFIG_DB KEYS "BGP_GLOBALS*" | sort
      sonic-db-cli CONFIG_DB KEYS "VXLAN_*" | sort)"
    if [ "$now" != "$last" ]; then echo "== $(date -u +%T.%N)"; echo "$now"; last="$now"; fi
    sleep 0.5; done'
  RECORD["$1"]="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-l2vni-frr-$1.log"
  on "$1" "${command}" >"${RECORD[$1]}" 2>&1 &
  RECORDER["$1"]=$!
}
stop_records() {
  local s
  for s in "${!RECORDER[@]}"; do
    on "${s}" "rm -f ${RECORDING}" || true
    wait "${RECORDER[${s}]}" || true
    unset "RECORDER[${s}]"
  done
}
dump() {
  local s
  for s in "${SWITCHES[@]}"; do
    if [[ -n "${RECORD[${s}]:-}" ]]; then
      vlab::log "${s}: FRR's BGP configuration and the EVPN rows while the generation was applied"
      cat "${RECORD[${s}]}" >&2 || true
    fi
    vlab::log "${s}: frrcfgd in the syslog"
    on "${s}" "sudo grep -E 'frrcfgd|bgpd\\[' /var/log/syslog | tail -n 150" >&2 || true
    kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${s}")" -o yaml >&2 || true
    sl::use "${s}"
    sl::switchlet_log "" | tail -n 40 >&2 || true
    for c in "show running-config" "show bgp summary" "show evpn vni" "show bgp l2vpn evpn"; do
      vlab::log "${s}: ${c}"
      vtysh_on "${s}" "${c}" >&2 || true
    done
    on "${s}" "ip route; ip -d link show type vxlan; sudo bridge vlan; sudo bridge fdb | grep ${TUNNEL}" >&2 || true
    on "${s}" "sonic-db-cli COUNTERS_DB HGETALL COUNTERS_TUNNEL_NAME_MAP; sonic-db-cli ASIC_DB KEYS 'ASIC_STATE:SAI_OBJECT_TYPE_TUNNEL*'" >&2 || true
  done
}
fail() {
  dump
  vlab::die "$*"
}

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-l2vni-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
changed=()
card_down=""
client_addressed=""
unclean=""
KINDS=(switchevpnpeer switchbgppeer switchevpn switchvlanvni switchvxlantunnel switchbgp switchvlan switchl3interface)
left() { # SWITCH MESSAGE
  unclean=yes
  vlab::log "LEFT ON $1: $2"
  printf 'LEFT ON %s: %s\n' "$1" "$2" >>"${REPORT}"
}
delete_objects() {
  local k
  for k in "${KINDS[@]}"; do
    kubectl delete "${k}" -l "vlab.sonic.k8c.io/scenario=${P}" --wait=false >/dev/null || return 1
  done
}
objects_gone() {
  local names
  names="$(kubectl get "$(IFS=,; echo "${KINDS[*]}")" -l "vlab.sonic.k8c.io/scenario=${P}" -o name 2>/dev/null)" && [[ -z "${names}" ]]
}
client() { kubectl exec -n "${VLAB_NAMESPACE}" deploy/client1 -- docker exec client1 "$@" </dev/null; }
daemon_runs() { grep -qE "^$2 +RUNNING" <<<"$(on "$1" "docker exec bgp supervisorctl status" 2>/dev/null)"; } # SWITCH DAEMON
port_up() { [[ "$(on "$1" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${PORT[$1]}' oper_status")" == up ]]; }
settled() { # SWITCH: the newest generation is applied and has no overlay
  local g
  g="$(sc "$1" '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc "$1" '{.status.appliedGeneration}')" == "${g}" && -z "$(sc "$1" '{.spec.vxlan.tunnelName}{.spec.bgpPeers[*].address}')" ]]
}
restore() { # SWITCH: its configuration and switchlet from before the scenario
  local sw="$1" manual
  sl::use "${sw}"
  manual="Manual step: on the switch, stop ${SL_UNIT}, wait until its transaction journal has no \"entry\", copy ${BACKUP} to /etc/sonic/config_db.json, run 'sudo config reload -y' and remove ${BACKUP}; then enroll it again, the leaf with 050, or tear the lab down"
  if ! sl::reload_config backup "${BACKUP}"; then
    left "${sw}" "the configuration of the scenario (unified FRR mode, no preset BGP, the overlay). ${manual}"
  elif ! vlab::wait_for 300 10 "bgpcfgd on ${sw}" daemon_runs "${sw}" bgpcfgd; then
    left "${sw}" "bgp does not run bgpcfgd after the configuration was put back. ${manual}"
  elif [[ -n "$(cdb "${sw}" "KEYS 'VXLAN_*'")" ]]; then
    left "${sw}" "VXLAN rows in CONFIG_DB after the configuration was put back. ${manual}"
  # sl::first_boot exits on failure.
  elif ! (sl::first_boot) || ! vlab::wait_for 300 5 "${sw}: the generation without the overlay" settled "${sw}"; then
    left "${sw}" "its configuration is back, but its switchlet does not deliver it. Manual step: read the switchlet's log, and enroll it again, the leaf with 050"
  else
    vlab::ssh "${SL_IP}" "sudo rm -f ${BACKUP}" || left "${sw}" "${BACKUP}. Manual step: remove it"
  fi
}
cleanup() {
  local rc=$? s
  trap '' TERM INT HUP PIPE
  set +e
  stop_records
  if [[ -n "${card_down}" ]] && ! on "${LEAF}" "sudo ip link set eth1 up"; then
    left "${LEAF}" "its network card eth1 is down. Manual step: sudo ip link set eth1 up"
  fi
  if [[ -n "${client_addressed}" ]]; then client ip address del "${CLIENT_ADDR}" dev eth1; fi
  if ((${#changed[@]} > 0)); then
    delete_objects
    vlab::wait_for 120 5 "the scenario's objects to go" objects_gone ||
      left "${LEAF}" "objects labelled vlab.sonic.k8c.io/scenario=${P} in the cluster. Manual step: find out what holds their finalizers and delete them"
    for s in "${changed[@]}"; do restore "${s}"; done
  fi
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
trap cleanup EXIT

objects_gone || vlab::die "objects of ${P} exist before the scenario"
for s in "${SWITCHES[@]}"; do
  sl::use "${s}"
  PORT["${s}"]="$(cdb "${s}" "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | head -n 1)"
  [[ -n "${PORT[${s}]}" ]] || vlab::die "${s}: no front-panel port"
  [[ "$(on "${s}" "sudo test -e ${BACKUP} && echo yes || echo no")" == no ]] ||
    vlab::die "${s}: ${BACKUP} is left from an earlier run that could not restore the switch; restore it first"
  [[ -z "$(sc "${s}" '{.spec.bgp[*].localASN}{.spec.vxlan.tunnelName}')" ]] || vlab::die "${s}: its SwitchConfig has BGP or VXLAN before the scenario"
  sl::has_flag sonic-container-socket || vlab::die "${s}: the installed switchlet has no access to the SONiC containers"
  FAILED["${s}"]="$(sc "${s}" '{.status.failedGeneration}')"
  GENERATION["${s}"]="$(sc "${s}" '{.metadata.generation}')"
  mapfile -t args < <(sl::switchlet_args)
  ARGS["${s}"]="$(sl::ceiling_args +redundancy "${args[@]}")" || vlab::die "${s}: the switchlet runs without -write-ceiling"
done
# clos-small.clab.yml and clos.clab.yml connect client1 to the third port of
# the first leaf.
client_port="$(cdb "${LEAF}" "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | sed -n 3p)"

# 1. The base configuration.
for s in "${SWITCHES[@]}"; do
  sl::use "${s}"
  vlab::log "1. ${s}: unified FRR mode without BGP configuration (config reload)"
  changed+=("${s}")
  sl::reload_config unified "${BACKUP}" || vlab::die "${s}: loading the base configuration failed"
  vlab::wait_for 300 10 "frrcfgd on ${s}" daemon_runs "${s}" frrcfgd || vlab::die "${s}: bgp does not run frrcfgd in unified mode"
done
for s in "${SWITCHES[@]}"; do
  vlab::wait_for 180 5 "${s}: ${PORT[${s}]} up" port_up "${s}" || vlab::die "${s}: ${PORT[${s}]} is not up after the reload"
done
# The client's port is a routed port in the lab, which cannot be a VLAN member.
# The configuration that is put back at the end has its addresses again.
while read -r key; do
  # ssh would read the other keys from the loop's stdin.
  [[ -z "${key}" ]] || cdb "${LEAF}" "DEL '${key}'" </dev/null >/dev/null
done < <({ cdb "${LEAF}" "KEYS 'INTERFACE|${client_port}|*'"; echo "INTERFACE|${client_port}"; })
[[ "$(cdb "${LEAF}" "EXISTS 'INTERFACE|${client_port}'")" == 0 && -z "$(cdb "${LEAF}" "KEYS 'INTERFACE|${client_port}|*'")" ]] || vlab::die "${LEAF}: ${client_port} is still a routed port"

# object KIND SWITCH NAME prints the head of an object; the fields of its spec
# follow, indented by two.
object() {
  cat <<YAML
---
apiVersion: sonic.k8c.io/v1alpha1
kind: $1
metadata:
  name: ${P}-$2${3:+-$3}
  labels:
    vlab.sonic.k8c.io/scenario: ${P}
spec:
  switchRef:
    name: $2
  managementPolicy: Manage
YAML
}
overlay() { # SWITCH MEMBERS (a JSON list body): the objects of one VTEP
  local sw="$1" peer="${PEER[$1]}"
  object SwitchL3Interface "${sw}" link
  cat <<YAML
  name: ${PORT[${sw}]}
  addresses: ["${LINK[${sw}]}/30"]
YAML
  object SwitchL3Interface "${sw}" vtep
  cat <<YAML
  name: ${LO}
  addresses: ["${VTEP[${sw}]}/32"]
YAML
  object SwitchVLAN "${sw}"
  cat <<YAML
  vlanID: ${VLAN}
  reconcilePolicy: Owned
  deletionPolicy: Delete
  members: [$2]
YAML
  object SwitchBGP "${sw}"
  cat <<YAML
  localASN: ${ASN[${sw}]}
  routerID: ${VTEP[${sw}]}
  prefixes: ["${VTEP[${sw}]}/32"]
YAML
  object SwitchVXLANTunnel "${sw}"
  cat <<YAML
  name: ${TUNNEL}
  sourceAddress: ${VTEP[${sw}]}
  evpnNVO: nvo761
YAML
  object SwitchVLANVNI "${sw}"
  cat <<YAML
  tunnel: ${TUNNEL}
  vlanID: ${VLAN}
  vni: ${VNI}
  routeDistinguisher: "${ASN[${sw}]}:${VNI}"
  importRouteTargets: ["${RT}"]
  exportRouteTargets: ["${RT}"]
YAML
  object SwitchEVPN "${sw}"
  cat <<YAML
  tunnel: ${TUNNEL}
  mappingRefs: [{name: ${P}-${sw}}]
  adminState: Up
YAML
  object SwitchBGPPeer "${sw}"
  cat <<YAML
  address: ${LINK[${peer}]}
  remoteASN: ${ASN[${peer}]}
  localAddress: ${LINK[${sw}]}
  addressFamilies: ["ipv4Unicast"]
  importPrefixes: ["${VTEP[${peer}]}/32"]
  adminState: Up
YAML
  object SwitchEVPNPeer "${sw}"
  cat <<YAML
  address: ${LINK[${peer}]}
  remoteASN: ${ASN[${peer}]}
  localAddress: ${LINK[${sw}]}
  mappingRefs: [{name: ${P}-${sw}}]
  adminState: Up
YAML
}

# 2. The whole fabric, compiled before a switchlet reads it (as in 059).
overlay "${LEAF}" "{interfaceName: ${client_port}, taggingMode: untagged}" | kubectl apply -f - >/dev/null
overlay "${SPINE}" "" | kubectl apply -f - >/dev/null
compiled() { # SWITCH
  [[ "$(sc "$1" '{.spec.bgpPeers[*].adminState} {.spec.evpnPeers[*].adminState} {.spec.vxlan.evpnAdminState} {.spec.vlans[*].l2vni.vni} {.spec.bgp[*].prefixes[*]}')" == "Up Up Up ${VNI} ${VTEP[$1]}/32" &&
    "$(sc "$1" '{.spec.l3Interfaces[*].addresses[*]}')" == *"${LINK[$1]}/30"* ]]
}
for s in "${SWITCHES[@]}"; do
  vlab::wait_for 120 3 "a SwitchConfig of ${s} with the overlay" compiled "${s}" || fail "${s}: the SwitchConfig does not have the overlay"
done
start() { # SWITCH: its switchlet, with redundancy in the write ceiling
  local args
  sl::use "$1"
  mapfile -t args <<<"${ARGS[$1]}"
  vlab::log "2. $1: starting its switchlet with redundancy in the write ceiling and generation $(sc "$1" '{.metadata.generation}')"
  record "$1"
  sl::run_own "${args[@]}" || fail "$1: the switchlet did not come back with redundancy in its write ceiling"
}
no_overlay() { # SWITCH: neither running nor saved
  [[ -z "$(cdb "$1" "KEYS 'VXLAN_*'")" && "$(on "$1" "sudo jq -c '[keys[] | select(startswith(\"VXLAN_\"))]' /etc/sonic/config_db.json")" == "[]" ]]
}
if [[ "${SONIC_BRANCH:-202511}" != 202511 ]]; then
  # shellcheck disable=SC2329 # called by vlab::wait_for
  refused() { # SWITCH
    local g
    g="$(sc "$1" '{.metadata.generation}')"
    [[ "$(sc "$1" '{.status.appliedGeneration}')" != "${g}" ]] || fail "$1: the overlay was applied on a release that was not reviewed for EVPN"
    [[ "$(sc "$1" '{.status.failedGeneration}')" == "${g}" ]]
  }
  for s in "${SWITCHES[@]}"; do
    start "${s}"
    vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s}: the refusal of the overlay" refused "${s}" || fail "${s}: the overlay is not refused"
    message="$(sc "${s}" '{.status.conditions[?(@.type=="Configured")].message}')"
    [[ "${message}" == *"EVPN"* ]] || fail "${s}: the refusal does not name EVPN: ${message}"
    no_overlay "${s}" || fail "${s}: VXLAN rows are left of the refused generation"
    vlab::log "2. ${s}: refused, nothing of the overlay is left: ${message}"
  done
  vlab::log "PASS: ${LEAF} and ${SPINE}: their switchlets refuse an L2VNI on SONiC ${SONIC_BRANCH}, whose EVPN consumers were not reviewed"
  exit 0
fi

# The first front-panel port of SONiC-VS is on eth1 of the VM.
card_down=yes
on "${LEAF}" "sudo ip link set eth1 down"
port_down() { [[ "$(on "${LEAF}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${PORT[${LEAF}]}' oper_status")" == down ]]; }
vlab::wait_for 60 3 "${LEAF}: ${PORT[${LEAF}]} down" port_down || fail "${LEAF}: ${PORT[${LEAF}]} is not down in PORT_TABLE with eth1 down"
vlab::log "2. ${LEAF}: eth1 is down; the kernel's ${PORT[${LEAF}]}: $(on "${LEAF}" "ip -o link show ${PORT[${LEAF}]}")"
since="$(on "${LEAF}" "date -u +%Y-%m-%dT%H:%M:%SZ")"
for s in "${SWITCHES[@]}"; do start "${s}"; done
broken=""
not_ready() { # fails early if the broken underlay was accepted
  [[ "$(sc "${LEAF}" '{.status.appliedGeneration}')" != "$(sc "${LEAF}" '{.metadata.generation}')" ]] || fail "${LEAF}: the overlay was applied over a broken underlay"
  broken="$(sl::switchlet_log "${since}" | grep 'not ready (attempt .*has no actual carrier' | tail -n 1)"
}
sl::use "${LEAF}"
vlab::wait_for 300 3 "${LEAF}: the refusal of the broken underlay" not_ready || fail "${LEAF}: the broken underlay is not refused"
[[ "$(on "${LEAF}" "sudo jq -c '[keys[] | select(startswith(\"VXLAN_\"))]' /etc/sonic/config_db.json")" == "[]" ]] || fail "${LEAF}: VXLAN rows were saved over a broken underlay"
on "${LEAF}" "sudo ip link set eth1 up"
card_down=""
vlab::log "2. ${LEAF}: refused over the broken underlay, eth1 is up again: ${broken}"
applied() { # SWITCH: fails early once a generation was rolled back
  [[ "$(sc "$1" '{.status.failedGeneration}')" == "${FAILED[$1]}" ]] || fail "$1: a generation was rolled back: $(sc "$1" '{.status.conditions[?(@.type=="Configured")].message}')"
  sl::applied_after "$1" "${GENERATION[$1]}"
}
for s in "${SWITCHES[@]}"; do
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s}: the overlay" applied "${s}" || fail "${s}: the overlay is not applied"
  vlab::log "2. ${s}: generation $(sc "${s}" '{.metadata.generation}') with the overlay applied, $(sc "${s}" '{.status.conditions[?(@.type=="Configured")].reason}')"
  saved="$(on "${s}" "sudo jq -r '.VXLAN_TUNNEL_MAP | keys[]' /etc/sonic/config_db.json")"
  [[ "${saved}" == "${TUNNEL}|map_${VNI}_Vlan${VLAN}" ]] || fail "${s}: config_db.json has the VXLAN mappings '${saved}'"
  vlab::log "2. ${s}: ASIC_DB $(on "${s}" "sonic-db-cli ASIC_DB KEYS 'ASIC_STATE:SAI_OBJECT_TYPE_TUNNEL*'" | paste -sd' ')"
done

# 3. The session, the VNI and the type-3 routes.
established() { # SWITCH
  [[ "$(vtysh_on "$1" "show bgp l2vpn evpn summary json" | jq -r --arg p "${LINK[${PEER[$1]}]}" '.peers[$p].state // empty' 2>/dev/null)" == Established ]]
}
remote_vtep() { # SWITCH: FRR has the VNI, with the peer as remote VTEP
  vtysh_on "$1" "show evpn vni ${VNI} json" | jq -e --arg v "${VTEP[${PEER[$1]}]}" '.type == "L2" and ([.. | strings] | index($v)) != null' >/dev/null 2>&1
}
type3() { # SWITCH VTEP: it has the type-3 route of VTEP
  vtysh_on "$1" "show bgp l2vpn evpn route type multicast json" | jq -e --arg v "$2" '[paths(type == "object") | map(tostring) | join("/")] | any(test("\\[3\\].*\\[" + $v + "\\]$"))' >/dev/null 2>&1
}
underlay() { # SWITCH: the kernel reaches the peer's VTEP over the link, not over the management port's default route
  on "$1" "ip -j route get ${VTEP[${PEER[$1]}]} from ${VTEP[$1]}" | jq -e --arg d "${PORT[$1]}" --arg g "${LINK[${PEER[$1]}]}" '.[0].dev == $d and .[0].gateway == $g' >/dev/null 2>&1
}
overlay_up() { # STEP: both sides
  local s peer
  for s in "${SWITCHES[@]}"; do
    peer="${PEER[${s}]}"
    vlab::wait_for 180 5 "${s}: the EVPN session to ${peer}" established "${s}" || fail "${s}: the EVPN session to ${peer} is not established"
    vlab::wait_for 60 3 "${s}: the type-3 route of ${peer}" type3 "${s}" "${VTEP[${peer}]}" || fail "${s}: no type-3 route of ${peer}"
    vlab::wait_for 60 3 "${s}: VNI ${VNI} with the remote VTEP ${peer}" remote_vtep "${s}" || fail "${s}: VNI ${VNI} does not have ${VTEP[${peer}]} as remote VTEP"
    vlab::wait_for 60 3 "${s}: the route to the VTEP of ${peer}" underlay "${s}" || fail "${s}: does not reach ${VTEP[${peer}]} over ${PORT[${s}]}: $(on "${s}" "ip route get ${VTEP[${peer}]} from ${VTEP[${s}]}" 2>&1)"
    vlab::log "$1. ${s}: EVPN session to ${peer} established, VNI ${VNI} with the remote VTEP ${VTEP[${peer}]} from its type-3 route"
  done
}
overlay_up 3

# 4. The client's frames.
client_mac="$(client cat /sys/class/net/eth1/address)"
[[ "${client_mac}" =~ ^([0-9a-f]{2}:){5}[0-9a-f]{2}$ ]] || fail "client1: no MAC address of eth1"
# Its ARP requests are flooded to the remote VTEP. Nothing answers them.
client_addressed=yes
client ip address add "${CLIENT_ADDR}" dev eth1
client ping -c 60 -W 1 "${CLIENT_TARGET}" >/dev/null 2>&1 &
sender=$!
frame="$(on "${SPINE}" "sudo timeout 50 tcpdump -nn -e -c 1 -i ${TUNNEL}-${VLAN} ether src ${client_mac} 2>/dev/null")" || true
type2() {
  grep -qF "[${client_mac}]" <<<"$(vtysh_on "${SPINE}" "show bgp l2vpn evpn route type macip json")"
}
vlab::wait_for 60 3 "${SPINE}: the type-2 route of ${client_mac}" type2 || fail "${SPINE}: no type-2 route of the client ${client_mac}"
kill "${sender}" 2>/dev/null || true
wait "${sender}" 2>/dev/null || true
[[ "${frame}" == *"${client_mac}"* ]] || fail "${SPINE}: no frame of the client ${client_mac} arrived over VXLAN"
vlab::log "4. ${SPINE}: type-2 route of the client ${client_mac}, and over VXLAN: ${frame}"

vlab::log "4. ${SPINE}: restarting its bgp container"
on "${SPINE}" "sudo systemctl restart bgp" || fail "${SPINE}: bgp does not restart"
vlab::wait_for 180 3 "${SPINE}: bgpd" daemon_runs "${SPINE}" bgpd || fail "${SPINE}: bgpd does not run after the restart"
overlay_up 4

# legacy_field SWITCH gives the EVPN peer of SWITCH the field that an older
# switchlet wrote, with its switchlet stopped meanwhile.
legacy_field() {
  local row="BGP_NEIGHBOR_AF|default|${LINK[${PEER[$1]}]}|l2vpn_evpn"
  sl::use "$1"
  on "$1" "sudo systemctl stop ${SL_UNIT}" || return 1
  vlab::ssh "${SL_IP}" "sudo python3 - /host/sonic-operator-network-journal '${row}'" <<'EOF' || return 1
import fcntl, hashlib, json, os, sys

path, row = sys.argv[1:]


def encode(state):
    # As Go's json.Marshal writes it.
    text = json.dumps(state, separators=(",", ":"), ensure_ascii=False)
    for c in "<>&\u2028\u2029":
        text = text.replace(c, "\\u%04x" % ord(c))
    return text.encode()


def digest(state):
    return hashlib.sha256(encode(dict(state, checksum=""))).hexdigest()


# The rollback watchdog takes the same lock.
with open(os.path.join(path, ".lock"), "r+") as lock:
    fcntl.flock(lock, fcntl.LOCK_EX)
    with open(os.path.join(path, "network.json"), "r+b") as f:
        state = json.load(f)
        if digest(state) != state["checksum"]:
            sys.exit("cannot write the network journal as the switchlet does")
        record = state["records"]["EVPNPeer|" + row.split("|", 1)[1].rsplit("|", 1)[0]]
        for part in ("fields", "owned"):
            record[part][row] = dict(sorted(dict(record[part][row], send_community="extended").items()))
        state["checksum"] = digest(state)
        f.seek(0)
        f.write(encode(state))
        f.truncate()
        os.fsync(f.fileno())
EOF
  cdb "$1" "HSET '${row}' send_community extended" >/dev/null || return 1
  on "$1" "sudo config save -y" >/dev/null || return 1
  on "$1" "sudo systemctl start ${SL_UNIT}" || return 1
  vlab::wait_for 120 3 "the switchlet on $1" sl::switchlet_ok
}
# frrcfgd's command for the field acts on the IPv4 session: in the EVPN address
# family FRR does not have it.
frr_has_field() { grep -qE "^ *no neighbor ${LINK[${PEER[$1]}]} send-community" <<<"$(vtysh_on "$1" "show running-config")"; } # SWITCH
# An answer without the neighbor, for example of a vtysh that fails, says
# nothing about the field.
frr_lacks_field() { # SWITCH
  local config neighbor="neighbor ${LINK[${PEER[$1]}]}"
  config="$(vtysh_on "$1" "show running-config")" || return 1
  grep -qE "^ *${neighbor} remote-as " <<<"${config}" && ! grep -qE "^ *no ${neighbor} send-community" <<<"${config}"
}
# session SWITCH prints when the session of SWITCH was established, and how often.
session() {
  vtysh_on "$1" "show bgp neighbors ${LINK[${PEER[$1]}]} json" | jq -c '.[] | [.bgpState, .bgpTimerUpEstablishedEpoch, .connectionsEstablished]'
}
# FRR computes the time anew for each answer, from two clocks in whole seconds:
# for one session it can differ by a second.
same_session() { # BEFORE NOW, as session prints them
  jq -en --argjson a "$1" --argjson b "$2" '$a[0] == "Established" and $a[0] == $b[0] and $a[2] == $b[2] and ($a[1] - $b[1] | fabs) <= 2' >/dev/null
}

# next SWITCH GENERATION WHAT waits until a generation after GENERATION is
# applied, and fails if it was rolled back.
next() {
  GENERATION["$1"]="$2"
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "$1: $3" applied "$1" || fail "$1: $3: not applied"
  vlab::log "$1: $3: generation $(sc "$1" '{.metadata.generation}') applied"
}

# 5. The field of an older switchlet, and a routed port next to the overlay.
field_row="BGP_NEIGHBOR_AF|default|${LINK[${SPINE}]}|l2vpn_evpn"
legacy_field "${LEAF}" || fail "${LEAF}: cannot give it the state of an older switchlet"
vlab::wait_for 60 3 "${LEAF}: send_community in FRR" frr_has_field "${LEAF}" || fail "${LEAF}: frrcfgd did not take send_community over"
[[ "$(cdb "${LEAF}" "HGET '${field_row}' send_community")" == extended ]] || fail "${LEAF}: the new switchlet removed send_community without a new generation"
session="$(session "${LEAF}")"
vlab::log "5. ${LEAF}: send_community on its EVPN peer, as an older switchlet leaves it; session ${session}"
extra_port="$(cdb "${LEAF}" "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -n 1)"
generation="$(sc "${LEAF}" '{.metadata.generation}')"
{
  object SwitchL3Interface "${LEAF}" extra
  cat <<YAML
  name: ${extra_port}
  addresses: ["${EXTRA_ADDR}"]
YAML
} | kubectl apply -f - >/dev/null
next "${LEAF}" "${generation}" "5. the routed port ${extra_port} next to the overlay"
[[ "$(cdb "${LEAF}" "EXISTS 'INTERFACE|${extra_port}|${EXTRA_ADDR}'")" == 1 ]] || fail "${LEAF}: ${extra_port} does not have ${EXTRA_ADDR}"
established "${SPINE}" || fail "${SPINE}: the EVPN session ended"
live="$(cdb "${LEAF}" "HKEYS '${field_row}'")"
[[ "${live}" == *route_map_in* && "${live}" != *send_community* ]] || fail "${LEAF}: CONFIG_DB has the EVPN peer with the fields ${live//$'\n'/ }"
saved="$(on "${LEAF}" "sudo jq -c --arg r '${field_row#*|}' '.BGP_NEIGHBOR_AF[\$r] | keys' /etc/sonic/config_db.json")"
[[ "${saved}" == *route_map_in* && "${saved}" != *send_community* ]] || fail "${LEAF}: config_db.json has the EVPN peer with the fields ${saved}"
vlab::wait_for 60 3 "${LEAF}: send_community gone from FRR" frr_lacks_field "${LEAF}" || fail "${LEAF}: frrcfgd did not take the removal over"
now="$(session "${LEAF}")"
same_session "${session}" "${now}" || fail "${LEAF}: the session was ${session} before the removal of send_community and is ${now}"
for s in "${SWITCHES[@]}"; do underlay "${s}" || fail "${s}: the underlay is lost after the removal of send_community"; done
vlab::log "5. ${LEAF}: send_community removed, in config_db.json too, and the session is the same: ${now}"
vlab::log "5. ${LEAF}: restarting its bgp container"
on "${LEAF}" "sudo systemctl restart bgp" || fail "${LEAF}: bgp does not restart"
vlab::wait_for 180 3 "${LEAF}: bgpd" daemon_runs "${LEAF}" bgpd || fail "${LEAF}: bgpd does not run after the restart"
overlay_up 5

# 6. The withdrawal, peers first, and the deletion.
generation="$(sc "${LEAF}" '{.metadata.generation}')"
kubectl patch switchbgppeer,switchevpnpeer "${P}-${LEAF}" --type merge -p '{"spec":{"adminState":"Down"}}' >/dev/null
peers_down() { [[ "$(sc "${LEAF}" '{.spec.bgpPeers[*].adminState} {.spec.evpnPeers[*].adminState}')" == "Down Down" ]]; }
vlab::wait_for 60 2 "a SwitchConfig of ${LEAF} with the peers Down" peers_down || fail "${LEAF}: the peers are not Down in the SwitchConfig"
next "${LEAF}" "${generation}" "6. the peers Down"
withdrawn() { ! type3 "${SPINE}" "${VTEP[${LEAF}]}" && ! type2 && ! remote_vtep "${SPINE}"; }
vlab::wait_for 60 3 "${SPINE}: the routes of ${LEAF} to go" withdrawn || fail "${SPINE}: still has EVPN routes of ${LEAF}"
generation="$(sc "${LEAF}" '{.metadata.generation}')"
kubectl patch switchevpn "${P}-${LEAF}" --type merge -p '{"spec":{"adminState":"Down"}}' >/dev/null
next "${LEAF}" "${generation}" "6. the EVPN advertisement Down"
generation="$(sc "${LEAF}" '{.metadata.generation}')"
delete_objects || fail "deleting the objects failed"
vlab::wait_for 120 5 "the scenario's objects to go" objects_gone || fail "the objects of ${P} are still there"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${LEAF}: the generation without the overlay" settled "${LEAF}" || fail "${LEAF}: the generation without the overlay is not applied"
vlab::log "6. ${LEAF}: $(sc "${LEAF}" '{.status.conditions[?(@.type=="Configured")].reason}'): $(sc "${LEAF}" '{.status.conditions[?(@.type=="Configured")].message}')"

vlab::log "PASS: ${LEAF} and ${SPINE}: their switchlets brought up an L2VNI over EVPN in one generation each, the client's frames reach the other VTEP, and the leaf's routes are withdrawn again"
