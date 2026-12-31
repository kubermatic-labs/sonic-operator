#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: two tenants on an EVPN fabric, from intent objects alone.
#
# The switchlet leaf from 050 and the first spine (both enrolled first if they
# are not) share a link on their first front-panel port. Both are VTEPs, as in
# 061, and both carry the label that the tenants' VPCs select.
#
# 1. Both get what a base configuration with frrMode Unified leaves (a config
#    reload), and their switchlets run with redundancy in the write ceiling.
# 2. The platform's objects are written once per switch and name no tenant
#    (manifests/054-fabric.yaml). The tenants are two VPCs and two Subnets with
#    the same prefix (manifests/054-tenants.yaml), with one port on each switch.
#    One generation per switch brings all of it.
# 3. The Subnets and VPCs are Compiled and Applied, and a Subnet says that it
#    has no gateway. The EVPN session is established, and each side has both
#    VNIs with the other as remote VTEP.
# 4. In each tenant, frames that enter the port of one switch leave the port of
#    the other one, in both directions. No other port and no tunnel of the other
#    tenant sees them, on neither switch.
# 5. Tenant b is deleted: its ports leave its VLAN on both switches, its frames
#    reach nothing any more, and tenant a still works in both directions.
# 6. The L2VNI of tenant b goes. While the peers are Up, the generation without
#    it is refused, names the peers and changes nothing, and tenant a still works.
#    Once the peers are set Down, it is applied, and no row of the VNI is left,
#    neither running nor saved nor in FRR. The peers are set Up again, and tenant
#    a works in both directions.
#
# On a SONiC release whose EVPN consumers the switchlet does not know (every one
# but 202511), step 3 is instead: the generation is refused, no VXLAN row is left,
# the Subnets report Applied=False, and the scenario ends.
#
# The tenants' ports are the last two of each switch. The lab connects nothing to
# them and gives the VM no network card for them, so SONiC reports them as down.
# The kernel's devices of these ports have a carrier all the same, and the bridge
# forwards on them. That is checked before anything is changed.
#
# What it does not show: the client container sends nothing here, the frames are
# made on the switches (frames.py), and a frame "leaves" a port when the bridge
# hands it to the port's device. The lab has one leaf in CI, so the second
# VTEP is the spine. Routing, a gateway and hardware forwarding are not tested.
#
# At the end, also on failure, the objects are deleted, the config_db.json from
# before the scenario is reloaded on both switches and both enroll once more,
# the leaf last. What cannot be cleaned up is named in LEFT ON lines of
# scenarios/two-tenant-intent-cleanup.log in the artifacts, and the scenario
# exits VLAB_UNCLEAN_CODE.
#
# Needs the manager with --enable-intent-compiler; skipped otherwise.
# vlab-scenario-timeout: 3600
# vlab-scenario-kill-after: 3000

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

P="vlab-054"
A="${P}-a"
B="${P}-b"
MANIFESTS="${VLAB_DIR}/manifests"
BACKUP="/root/vlab-054-config_db.json"
TUNNEL="vtep56"
TENANT_LABEL="vlab.sonic.k8c.io/tenants"

vlab::require jq
sl::require
[[ " ${VLAB_MANAGER_ARGS} " == *" --enable-intent-compiler "* ]] ||
  vlab::skip "needs VLAB_MANAGER_ARGS with --enable-intent-compiler"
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
declare -A LINK=(["${LEAF}"]=192.0.2.1 ["${SPINE}"]=192.0.2.2)
declare -A VTEP=(["${LEAF}"]=198.51.100.56 ["${SPINE}"]=198.51.100.57)
declare -A ASN=(["${LEAF}"]=65156 ["${SPINE}"]=65157)
declare -A PEER=(["${LEAF}"]="${SPINE}" ["${SPINE}"]="${LEAF}")
# The addresses of the stations, by switch and Subnet.
declare -A MAC=(
  ["${LEAF} ${A}"]=02:56:00:00:0a:01 ["${SPINE} ${A}"]=02:56:00:00:0a:02
  ["${LEAF} ${B}"]=02:56:00:00:0b:01 ["${SPINE} ${B}"]=02:56:00:00:0b:02
)
# TENANT_PORT is by switch and Subnet, VLAN and VNI by Subnet.
declare -A IP PORT TENANT_PORT FAILED GENERATION ARGS VLAN VNI
# The spine first: the switch that enrolls last keeps spec.ztp (sl::open_window).
SWITCHES=("${SPINE}" "${LEAF}")
for s in "${SWITCHES[@]}"; do
  sl::use "${s}"
  sl::ensure_switchlet
  IP["${s}"]="${SL_IP}"
done

cdb() { sl::cdb "${IP[$1]}" "$2" </dev/null; }                # SWITCH COMMAND
sc() { sl::sc_field "$1" "$2"; }                              # SWITCH JSONPATH
on() { vlab::ssh "${IP[$1]}" "$2" </dev/null | tr -d '\r'; } # SWITCH COMMAND
vtysh_on() { on "$1" "docker exec bgp vtysh -c $(printf '%q' "$2")"; } # SWITCH COMMAND
configured() { sc "$1" '{.status.conditions[?(@.type=="Configured")].message}'; } # SWITCH
intent() { # KIND NAME CONDITION FIELD
  kubectl get "$1" "$2" -o jsonpath="{.status.conditions[?(@.type==\"$3\")].$4}" 2>/dev/null || true
}
dump() {
  local s c
  kubectl get vpc,subnet -l "vlab.sonic.k8c.io/scenario=${P}" -o yaml >&2 || true
  for s in "${SWITCHES[@]}"; do
    kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${s}")" -o yaml >&2 || true
    sl::use "${s}"
    sl::switchlet_log "" | tail -n 40 >&2 || true
    for c in "show running-config" "show bgp summary" "show evpn vni" "show bgp l2vpn evpn"; do
      vlab::log "${s}: ${c}"
      vtysh_on "${s}" "${c}" >&2 || true
    done
    on "${s}" "ip route; ip -br link; ip -d link show type vxlan; sudo bridge link; sudo bridge vlan; sudo bridge fdb | grep -E '${TUNNEL}|02:56:'" >&2 || true
  done
}
fail() {
  dump
  vlab::die "$*"
}

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/two-tenant-intent-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
changed=()
objects=""
unclean=""
FABRIC_KINDS=(switchevpnpeer switchbgppeer switchevpn switchvxlantunnel switchbgp switchl3interface)
left() { # SWITCH MESSAGE
  unclean=yes
  vlab::log "LEFT ON $1: $2"
  printf 'LEFT ON %s: %s\n' "$1" "$2" >>"${REPORT}"
}
# held prints the SwitchVLANs that the scenario's Subnets released: they hold a
# VLAN ID and ports that may still be on a switch.
held() {
  kubectl get switchvlan -o json | jq -r --arg p "Subnet/${P}-" '
    .items[] | select(.metadata.annotations["sonic.k8c.io/intent-released-by"] // "" | startswith($p)) | .metadata.name'
}
products() { # SUBNET_OR_VPC: the device objects of the intent objects with this name
  kubectl get switchvlan,switchvlanvni,switchvrf -l "sonic.k8c.io/intent-name=$1" -o name
}
# shellcheck disable=SC2329 # called by vlab::wait_for
objects_gone() {
  local names
  names="$(kubectl get "vpc,subnet,$(IFS=,; echo "${FABRIC_KINDS[*]}")" -l "vlab.sonic.k8c.io/scenario=${P}" -o name 2>/dev/null)" && [[ -z "${names}" ]] &&
    names="$(products "${A}" 2>/dev/null)" && [[ -z "${names}" ]] &&
    names="$(products "${B}" 2>/dev/null)" && [[ -z "${names}" ]] &&
    names="$(held 2>/dev/null)" && [[ -z "${names}" ]]
}
# shellcheck disable=SC2329 # called by vlab::wait_for
no_vlans() {
  local names
  names="$(kubectl get switchvlan -l "sonic.k8c.io/intent-name in (${A},${B})" -o name 2>/dev/null)" && [[ -z "${names}" ]]
}
# drop_held deletes the released SwitchVLANs, as a member of the group that may.
# The configuration that is put back does not have their VLANs.
drop_held() {
  local v
  while read -r v; do
    [[ -z "${v}" ]] || kubectl delete switchvlan "${v}" --wait=false --as=vlab-cleanup \
      --as-group=system:masters --as-group=sonic.k8c.io:intent-release >/dev/null
  done < <(held 2>/dev/null)
}
# shellcheck disable=SC2329 # called by vlab::wait_for
dropped() {
  drop_held
  objects_gone
}
# delete_objects takes the switches out of the VPCs first: their Subnets then
# release their VLANs at once, instead of waiting for a switch to confirm that
# the ports left. The switchlets are stopped.
delete_objects() {
  local s k
  for s in "${SWITCHES[@]}"; do kubectl label switch "${s}" "${TENANT_LABEL}-" >/dev/null; done
  vlab::wait_for 90 3 "the Subnets to release their VLANs" no_vlans
  for k in subnet vpc "${FABRIC_KINDS[@]}"; do
    kubectl delete "${k}" -l "vlab.sonic.k8c.io/scenario=${P}" --wait=false >/dev/null
  done
  # A Subnet that was being deleted already waits for up to 10 minutes.
  vlab::wait_for 720 5 "the scenario's objects to go" dropped
}
daemon_runs() { grep -qE "^$2 +RUNNING" <<<"$(on "$1" "docker exec bgp supervisorctl status" 2>/dev/null)"; } # SWITCH DAEMON
port_up() { [[ "$(on "$1" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:$2' oper_status")" == up ]]; }              # SWITCH PORT
# tenant_ports_usable SWITCH: the kernel forwards on the tenants' ports, and
# frames.py can use them. SONiC's oper_status says down (see the header).
tenant_ports_usable() {
  vlab::ssh "${IP[$1]}" "sudo timeout 60 python3 - check ${TENANT_PORT[$1 ${A}]} ${TENANT_PORT[$1 ${B}]}" <"${VLAB_DIR}/frames.py"
}
# port_users SWITCH PORT: what already has PORT as a member or, in the cluster,
# as a routed port. The lab's addresses on it are taken away in step 1.
port_users() {
  cdb "$1" "KEYS '*_MEMBER|*|$2'"
  kubectl get switchvlan,switchportchannel,switchl3interface -o json | jq -r --arg s "$1" --arg p "$2" '
    .items[] | select(.spec.switchRef.name == $s and ([.spec | .. | strings] | index($p))) | "\(.kind)/\(.metadata.name)"'
}
# shellcheck disable=SC2329 # called by vlab::wait_for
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
    left "${sw}" "the configuration of the scenario (unified FRR mode, no preset BGP, the tenants). ${manual}"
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
  if [[ -n "${objects}" ]]; then
    for s in "${SWITCHES[@]}"; do on "${s}" "sudo systemctl stop ${SL_UNIT}"; done
    delete_objects ||
      left "${LEAF}" "objects of ${P} in the cluster: $(kubectl get vpc,subnet -l "vlab.sonic.k8c.io/scenario=${P}" -o name | paste -sd' ') $(held | paste -sd' '). Manual step: find out what holds their finalizers and delete them, and the released SwitchVLANs as a member of the group sonic.k8c.io:intent-release"
  fi
  for s in "${changed[@]}"; do restore "${s}"; done
  rm -rf "${work}"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
trap cleanup EXIT

objects_gone || vlab::die "objects of ${P} exist before the scenario"
for s in "${SWITCHES[@]}"; do
  sl::use "${s}"
  # The link between the switches is on the first port. The last two ports have no
  # lab link in either topology, as in 058.
  mapfile -t ports < <(cdb "${s}" "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V)
  PORT["${s}"]="${ports[0]:-}"
  [[ -n "${PORT[${s}]}" ]] || vlab::die "${s}: no front-panel port"
  port_up "${s}" "${PORT[${s}]}" || vlab::die "${s}: ${PORT[${s}]}, the link between the switches, is not up"
  # The first three may have a lab link.
  ((${#ports[@]} >= 5)) || vlab::die "${s}: fewer than two front-panel ports without a lab link"
  TENANT_PORT["${s} ${A}"]="${ports[-2]}"
  TENANT_PORT["${s} ${B}"]="${ports[-1]}"
  for p in "${ports[@]: -2}"; do
    users="$(port_users "${s}" "${p}")" || vlab::die "${s}: cannot tell what uses ${p}"
    [[ -z "${users}" ]] || vlab::die "${s}: ${p} is in use before the scenario: $(paste -sd' ' <<<"${users}")"
  done
  tenant_ports_usable "${s}" || vlab::die "${s}: test frames cannot use ${ports[-2]} and ${ports[-1]}"
  vlab::log "${s}: ${ports[-2]} and ${ports[-1]} are free and usable in the kernel, SONiC says $(on "${s}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${ports[-1]}' oper_status")"
  [[ "$(on "${s}" "sudo test -e ${BACKUP} && echo yes || echo no")" == no ]] ||
    vlab::die "${s}: ${BACKUP} is left from an earlier run that could not restore the switch; restore it first"
  [[ -z "$(sc "${s}" '{.spec.bgp[*].localASN}{.spec.vxlan.tunnelName}')" ]] || vlab::die "${s}: its SwitchConfig has BGP or VXLAN before the scenario"
  [[ " $(sc "${s}" '{.status.driver.capabilities[*]}') " == *" vlan-ownership "* ]] || vlab::die "${s}: its switchlet does not report vlan-ownership"
  sl::has_flag sonic-container-socket || vlab::die "${s}: the installed switchlet has no access to the SONiC containers"
  FAILED["${s}"]="$(sc "${s}" '{.status.failedGeneration}')"
  GENERATION["${s}"]="$(sc "${s}" '{.metadata.generation}')"
  mapfile -t args < <(sl::switchlet_args)
  ARGS["${s}"]="$(sl::ceiling_args +redundancy "${args[@]}")" || vlab::die "${s}: the switchlet runs without -write-ceiling"
done

# 1. The base configuration.
for s in "${SWITCHES[@]}"; do
  sl::use "${s}"
  vlab::log "1. ${s}: unified FRR mode without BGP configuration (config reload)"
  changed+=("${s}")
  sl::reload_config unified "${BACKUP}" || vlab::die "${s}: loading the base configuration failed"
  vlab::wait_for 300 10 "frrcfgd on ${s}" daemon_runs "${s}" frrcfgd || vlab::die "${s}: bgp does not run frrcfgd in unified mode"
done
for s in "${SWITCHES[@]}"; do
  vlab::wait_for 180 5 "${s}: ${PORT[${s}]} up" port_up "${s}" "${PORT[${s}]}" || vlab::die "${s}: ${PORT[${s}]} is not up after the reload"
  vlab::wait_for 180 5 "${s}: the tenants' ports up in the kernel" tenant_ports_usable "${s}" || vlab::die "${s}: the tenants' ports are not usable after the reload"
  # The tenants' ports are routed ports in the lab, which cannot be VLAN members.
  # The configuration that is put back at the end has their addresses again.
  for p in "${TENANT_PORT[${s} ${A}]}" "${TENANT_PORT[${s} ${B}]}"; do
    while read -r key; do
      [[ -z "${key}" ]] || cdb "${s}" "DEL '${key}'" >/dev/null
    done < <(cdb "${s}" "KEYS 'INTERFACE|${p}|*'"; echo "INTERFACE|${p}")
    [[ "$(cdb "${s}" "EXISTS 'INTERFACE|${p}'")" == 0 && -z "$(cdb "${s}" "KEYS 'INTERFACE|${p}|*'")" ]] || vlab::die "${s}: ${p} is still a routed port"
  done
done

# 2. The platform's objects and the tenants, compiled before a switchlet reads
# them.
render() { # FILE NAME=VALUE...: the manifest with every ${NAME} replaced
  local file="$1" v expressions=()
  shift
  for v in "$@"; do expressions+=(-e "s|\\\${${v%%=*}}|${v#*=}|g"); done
  sed "${expressions[@]}" "${MANIFESTS}/${file}"
}
objects=yes
for s in "${SWITCHES[@]}"; do
  peer="${PEER[${s}]}"
  kubectl label switch "${s}" "${TENANT_LABEL}=${P}" --overwrite >/dev/null
  render 054-fabric.yaml "SWITCH=${s}" "PORT=${PORT[${s}]}" "LINK=${LINK[${s}]}" "VTEP=${VTEP[${s}]}" "ASN=${ASN[${s}]}" \
    "PEER_LINK=${LINK[${peer}]}" "PEER_VTEP=${VTEP[${peer}]}" "PEER_ASN=${ASN[${peer}]}" | kubectl apply -f - >/dev/null
done
render 054-tenants.yaml "LEAF=${LEAF}" "LEAF_PORT_A=${TENANT_PORT[${LEAF} ${A}]}" "LEAF_PORT_B=${TENANT_PORT[${LEAF} ${B}]}" \
  "SPINE=${SPINE}" "SPINE_PORT_A=${TENANT_PORT[${SPINE} ${A}]}" "SPINE_PORT_B=${TENANT_PORT[${SPINE} ${B}]}" | kubectl apply -f - >/dev/null
allocated() {
  local n
  for n in "${A}" "${B}"; do
    VLAN["${n}"]="$(kubectl get subnet "${n}" -o jsonpath='{.status.vlanID}')"
    VNI["${n}"]="$(kubectl get subnet "${n}" -o jsonpath='{.status.vni}')"
    [[ -n "${VLAN[${n}]}" && -n "${VNI[${n}]}" && "$(intent subnet "${n}" Compiled status)" == True && "$(intent vpc "${n}" Compiled status)" == True ]] || return 1
  done
}
vlab::wait_for 120 3 "the Subnets and VPCs Compiled" allocated ||
  fail "not Compiled: ${A}: $(intent subnet "${A}" Compiled message); ${B}: $(intent subnet "${B}" Compiled message)"
[[ "${VLAN[${A}]}" != "${VLAN[${B}]}" && "${VNI[${A}]}" != "${VNI[${B}]}" ]] || fail "both tenants have VLAN ${VLAN[${A}]} or VNI ${VNI[${A}]}"
# has_tenants SWITCH SUBNET...: its SwitchConfig has the VLANs, L2VNIs and VRFs
# of these tenants and no others, and an EVPN peer that is Up with their route
# targets.
has_tenants() {
  local s="$1" n want=""
  shift
  for n in "$@"; do want+="${VLAN[${n}]}:${VNI[${n}]} "; done
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${s}")" -o json 2>/dev/null | jq -e --arg want "${want% }" '
    ($want | split(" ") | sort) as $w | .spec |
    ([.vlans[]? | "\(.id):\(.l2vni.vni)"] | sort) == $w and (.vrfs | length) == ($w | length) and .vxlan.evpnAdminState == "Up" and
    [.bgpPeers[]?.adminState] == ["Up"] and [.evpnPeers[]?.adminState] == ["Up"] and
    (.evpnPeers[0].importRouteTargets | length) == ($w | length) and (.bgp | length) == 1' >/dev/null
}
# ports_compiled SWITCH: each tenant's port is untagged in its VLAN.
ports_compiled() {
  local n
  for n in "${A}" "${B}"; do
    [[ "$(sc "$1" "{.spec.ports[?(@.name==\"${TENANT_PORT[$1 ${n}]}\")].vlans.untagged}")" == "${VLAN[${n}]}" ]] || return 1
  done
}
# shellcheck disable=SC2329 # called by vlab::wait_for
compiled() { has_tenants "$1" "${A}" "${B}" && ports_compiled "$1" && [[ "$(sc "$1" '{.spec.l3Interfaces[*].addresses[*]}')" == *"${LINK[$1]}/30"* ]]; }
for s in "${SWITCHES[@]}"; do
  vlab::wait_for 120 3 "a SwitchConfig of ${s} with both tenants" compiled "${s}" || fail "${s}: the SwitchConfig does not have both tenants"
  vlab::log "2. ${s}: ${A} is VLAN ${VLAN[${A}]} VNI ${VNI[${A}]} on ${TENANT_PORT[${s} ${A}]}, ${B} is VLAN ${VLAN[${B}]} VNI ${VNI[${B}]} on ${TENANT_PORT[${s} ${B}]}"
done
for s in "${SWITCHES[@]}"; do
  sl::use "${s}"
  mapfile -t args <<<"${ARGS[${s}]}"
  vlab::log "2. ${s}: starting its switchlet with redundancy in the write ceiling and generation $(sc "${s}" '{.metadata.generation}')"
  sl::run_own "${args[@]}" || fail "${s}: the switchlet did not come back with redundancy in its write ceiling"
done
# shellcheck disable=SC2329 # called by vlab::wait_for
refused() { # SWITCH: its newest generation was rolled back
  local g
  g="$(sc "$1" '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc "$1" '{.status.failedGeneration}')" == "${g}" ]]
}

if [[ "${SONIC_BRANCH:-202511}" != 202511 ]]; then
  for s in "${SWITCHES[@]}"; do
    vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s}: the refusal of the overlay" refused "${s}" || fail "${s}: the overlay is not refused"
    [[ "$(configured "${s}")" == *"EVPN"* ]] || fail "${s}: the refusal does not name EVPN: $(configured "${s}")"
    [[ -z "$(cdb "${s}" "KEYS 'VXLAN_*'")" && "$(on "${s}" "sudo jq -c '[keys[] | select(startswith(\"VXLAN_\"))]' /etc/sonic/config_db.json")" == "[]" ]] ||
      fail "${s}: VXLAN rows are left of the refused generation"
    vlab::log "3. ${s}: refused, nothing of the overlay is left: $(configured "${s}")"
  done
  # shellcheck disable=SC2329 # called by vlab::wait_for
  not_applied() { [[ "$(intent subnet "$1" Applied status)" == False ]]; }
  for n in "${A}" "${B}"; do
    vlab::wait_for 60 3 "Subnet ${n} Applied=False" not_applied "${n}" || fail "Subnet ${n} does not report that it is not applied"
    vlab::log "3. Subnet ${n}: Applied=False: $(intent subnet "${n}" Applied message)"
  done
  vlab::log "PASS: ${LEAF} and ${SPINE}: two tenants from intent objects are refused on SONiC ${SONIC_BRANCH}, whose EVPN consumers were not reviewed, and their Subnets say so"
  exit 0
fi

# 3. Conditions, session and VNIs.
# shellcheck disable=SC2329 # called by vlab::wait_for
applied() { # SWITCH: fails early once a generation was rolled back
  [[ "$(sc "$1" '{.status.failedGeneration}')" == "${FAILED[$1]}" ]] || fail "$1: a generation was rolled back: $(configured "$1")"
  sl::applied_after "$1" "${GENERATION[$1]}"
}
mappings() { on "$1" "sudo jq -r '.VXLAN_TUNNEL_MAP // {} | keys[]' /etc/sonic/config_db.json" | sort; } # SWITCH: the saved ones
both_mappings="$(for n in "${A}" "${B}"; do echo "${TUNNEL}|map_${VNI[${n}]}_Vlan${VLAN[${n}]}"; done | sort)"
for s in "${SWITCHES[@]}"; do
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s}: both tenants" applied "${s}" || fail "${s}: the generation with both tenants is not applied"
  [[ "$(mappings "${s}")" == "${both_mappings}" ]] || fail "${s}: config_db.json has the VXLAN mappings '$(mappings "${s}")'"
  vlab::log "3. ${s}: generation $(sc "${s}" '{.metadata.generation}') with both tenants applied and saved"
done
# shellcheck disable=SC2329 # called by vlab::wait_for
intent_ready() { # SUBNET
  [[ "$(intent vpc "$1" Compiled status) $(intent vpc "$1" Applied status) $(intent subnet "$1" Compiled status) $(intent subnet "$1" Applied status)" == "True True True True" ]]
}
for n in "${A}" "${B}"; do
  vlab::wait_for 90 3 "VPC and Subnet ${n} Compiled and Applied" intent_ready "${n}" ||
    fail "${n}: VPC: $(intent vpc "${n}" Applied message); Subnet: $(intent subnet "${n}" Applied message)"
  [[ "$(intent subnet "${n}" Gateway status) $(intent subnet "${n}" Gateway reason)" == "False IRBNotSupported" ]] || fail "Subnet ${n}: does not report that it has no gateway"
  vlab::log "3. ${n}: VPC and Subnet Compiled and Applied, Gateway=False IRBNotSupported"
done
# shellcheck disable=SC2329 # called by vlab::wait_for
established() { # SWITCH
  [[ "$(vtysh_on "$1" "show bgp l2vpn evpn summary json" | jq -r --arg p "${LINK[${PEER[$1]}]}" '.peers[$p].state // empty' 2>/dev/null)" == Established ]]
}
# shellcheck disable=SC2329 # called by vlab::wait_for
remote_vtep() { # SWITCH SUBNET: FRR has the VNI, with the peer as remote VTEP
  vtysh_on "$1" "show evpn vni ${VNI[$2]} json" | jq -e --arg v "${VTEP[${PEER[$1]}]}" '.type == "L2" and ([.. | strings] | index($v)) != null' >/dev/null 2>&1
}
overlay_up() { # STEP SUBNET...
  local step="$1" s n
  shift
  for s in "${SWITCHES[@]}"; do
    vlab::wait_for 180 5 "${s}: the EVPN session" established "${s}" || fail "${s}: the EVPN session to ${PEER[${s}]} is not established"
    for n in "$@"; do
      vlab::wait_for 60 3 "${s}: VNI ${VNI[${n}]} with a remote VTEP" remote_vtep "${s}" "${n}" || fail "${s}: VNI ${VNI[${n}]} does not have ${VTEP[${PEER[${s}]}]} as remote VTEP"
    done
    vlab::log "${step}. ${s}: EVPN session to ${PEER[${s}]} established, $* with it as remote VTEP"
  done
}
overlay_up 3 "${A}" "${B}"

# 4. Frames in each tenant.
# probe SWITCH SUBNET sends frames into the tenant's port on SWITCH and writes
# the interfaces they pass to ${work}/near and ${work}/far. No frame may be on a
# port or a tunnel interface but the tenant's own ones.
probe() {
  local sw="$1" n="$2" far="${PEER[$1]}" near_pid far_pid stray
  vlab::ssh "${IP[${sw}]}" "sudo timeout 60 python3 - listen 20" <"${VLAB_DIR}/frames.py" >"${work}/near" &
  near_pid=$!
  vlab::ssh "${IP[${far}]}" "sudo timeout 60 python3 - listen 20" <"${VLAB_DIR}/frames.py" >"${work}/far" &
  far_pid=$!
  sleep 5
  vlab::ssh "${IP[${sw}]}" "sudo timeout 60 python3 - send ${TENANT_PORT[${sw} ${n}]} ${MAC[${sw} ${n}]} ${MAC[${far} ${n}]}" <"${VLAB_DIR}/frames.py" ||
    fail "${sw}: cannot send frames into ${TENANT_PORT[${sw} ${n}]}"
  wait "${near_pid}" || fail "${sw}: cannot listen for frames"
  wait "${far_pid}" || fail "${far}: cannot listen for frames"
  # Also proves that the listener works.
  saw near "${TENANT_PORT[${sw} ${n}]}" "${MAC[${sw} ${n}]}" || fail "${sw}: the frames did not enter ${TENANT_PORT[${sw} ${n}]}"
  stray="$({ stray_in near "${TENANT_PORT[${sw} ${n}]}" "${TUNNEL}-${VLAN[${n}]}"; stray_in far "${TENANT_PORT[${far} ${n}]}" "${TUNNEL}-${VLAN[${n}]}"; } | paste -sd';')"
  [[ -z "${stray}" ]] || fail "frames of ${n} from ${sw} left the tenant: ${stray}"
}
saw() { grep -qE "^$2 $3 " "${work}/$1"; } # near|far INTERFACE MAC
stray_in() { # near|far INTERFACE...: the other ports and tunnel interfaces
  awk -v side="$1" -v own=" $2 $3 " '($1 ~ /^(Ethernet|PortChannel)/ || $1 ~ /^vtep/) && !index(own, " " $1 " ") { print side ": " $0 }' "${work}/$1"
}
# shellcheck disable=SC2329 # called by vlab::wait_for
arrived() { # SWITCH SUBNET: from SWITCH over VXLAN to the other switch's port
  local far="${PEER[$1]}"
  probe "$1" "$2"
  saw far "${TUNNEL}-${VLAN[$2]}" "${MAC[$1 $2]}" && saw far "${TENANT_PORT[${far} $2]}" "${MAC[$1 $2]}"
}
forwards() { # STEP SUBNET: in both directions
  local s
  for s in "${LEAF}" "${SPINE}"; do
    vlab::wait_for 120 3 "frames of $2 from ${s}" arrived "${s}" "$2" ||
      fail "$2: frames from ${s} do not reach ${PEER[${s}]}; seen there: $(paste -sd';' "${work}/far")"
    vlab::log "$1. $2: frames from ${s} ${TENANT_PORT[${s} $2]} reach ${PEER[${s}]} ${TENANT_PORT[${PEER[${s}]} $2]} over VXLAN, and nothing else: $(paste -sd';' "${work}/far")"
  done
}
forwards 4 "${A}"
forwards 4 "${B}"

# 5. Tenant b goes.
vlab::log "5. deleting Subnet and VPC ${B}"
declare -A APPLIED
for s in "${SWITCHES[@]}"; do APPLIED["${s}"]="$(sc "${s}" '{.status.appliedGeneration}')"; done
kubectl delete subnet "${B}" --timeout=300s >/dev/null || fail "Subnet ${B} is not deleted: $(intent subnet "${B}" Compiled message)"
kubectl delete vpc "${B}" --timeout=60s >/dev/null || fail "VPC ${B} is not deleted"
[[ -z "$(held)" ]] || fail "Subnet ${B} gave up its VLAN with its ports: $(held | paste -sd' ')"
# shellcheck disable=SC2329 # called by vlab::wait_for
products_gone() { local names; names="$(products "${B}")" && [[ -z "${names}" ]]; }
vlab::wait_for 60 3 "the device objects of ${B} to go" products_gone || fail "device objects of ${B} are left: $(products "${B}" | paste -sd' ')"
members() { cdb "$1" "KEYS 'VLAN_MEMBER|Vlan${VLAN[$2]}|*'"; } # SWITCH SUBNET
for s in "${SWITCHES[@]}"; do
  (($(sc "${s}" '{.status.appliedGeneration}') > APPLIED[${s}])) || fail "${s}: no generation without the ports of ${B} was applied"
  [[ -z "$(members "${s}" "${B}")" ]] || fail "${s}: ports are left in the VLAN of ${B}: $(members "${s}" "${B}" | paste -sd' ')"
  [[ "$(on "${s}" "sudo jq -c '[.VLAN_MEMBER // {} | keys[] | select(startswith(\"Vlan${VLAN[${B}]}|\"))]' /etc/sonic/config_db.json")" == "[]" ]] || fail "${s}: config_db.json still has ports in the VLAN of ${B}"
  [[ "$(members "${s}" "${A}")" == "VLAN_MEMBER|Vlan${VLAN[${A}]}|${TENANT_PORT[${s} ${A}]}" ]] || fail "${s}: the VLAN of ${A} has the members '$(members "${s}" "${A}" | paste -sd' ')'"
  vlab::log "5. ${s}: ${TENANT_PORT[${s} ${B}]} left the VLAN of ${B}, running and saved"
done

# 6. The L2VNI of tenant b goes: refused while the peers are Up.
# shellcheck disable=SC2329 # called by vlab::wait_for
b_refused() { has_tenants "$1" "${A}" && refused "$1"; }
for s in "${SWITCHES[@]}"; do
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s}: the refusal of the generation without ${B}" b_refused "${s}" ||
    fail "${s}: the generation without ${B} is not refused while the peers are Up (applied generation $(sc "${s}" '{.status.appliedGeneration}') of $(sc "${s}" '{.metadata.generation}'))"
  [[ "$(configured "${s}")" == *"BGP_NEIGHBOR|default|${LINK[${PEER[${s}]}]}"* ]] || fail "${s}: the refusal does not name the peer: $(configured "${s}")"
  [[ "$(cdb "${s}" "KEYS 'VXLAN_TUNNEL_MAP|*'" | sed 's/^VXLAN_TUNNEL_MAP|//' | sort)" == "${both_mappings}" && "$(mappings "${s}")" == "${both_mappings}" ]] ||
    fail "${s}: the refused generation changed the mappings: $(cdb "${s}" "KEYS 'VXLAN_TUNNEL_MAP|*'" | paste -sd' ')"
  vlab::log "6. ${s}: refused while the peers are Up: $(configured "${s}")"
done
for s in "${SWITCHES[@]}"; do
  probe "${s}" "${B}"
  if grep -qF "${MAC[${s} ${B}]}" "${work}/far"; then fail "frames of the deleted ${B} still reach ${PEER[${s}]}: $(paste -sd';' "${work}/far")"; fi
  if saw near "${TUNNEL}-${VLAN[${B}]}" "${MAC[${s} ${B}]}"; then fail "${s}: frames of the deleted ${B} still enter its tunnel"; fi
  vlab::log "5. ${s}: frames into ${TENANT_PORT[${s} ${B}]} reach nothing any more"
done
overlay_up 5 "${A}"
forwards 5 "${A}"

# 6. Applied with the peers Down, in one generation.
peers_admin() { # Up|Down
  local s k
  for s in "${SWITCHES[@]}"; do
    for k in switchevpnpeer switchbgppeer; do
      kubectl patch "${k}" "${P}-${s}" --type=merge -p "{\"spec\":{\"adminState\":\"$1\"}}" >/dev/null
    done
  done
}
# shellcheck disable=SC2329 # called by vlab::wait_for
only_a() { # SWITCH Up|Down: the newest generation has only tenant a and these peers, and is applied
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "$1")" -o json 2>/dev/null | jq -e --arg state "$2" --argjson vlan "${VLAN[${A}]}" '
    .status.appliedGeneration == .metadata.generation and [.spec.vlans[]? | select(.l2vni) | .id] == [$vlan] and
    [.spec.bgpPeers[]?.adminState] == [$state] and [.spec.evpnPeers[]?.adminState] == [$state]' >/dev/null
}
a_mapping="${TUNNEL}|map_${VNI[${A}]}_Vlan${VLAN[${A}]}"
peers_admin Down
for s in "${SWITCHES[@]}"; do
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s}: the generation without ${B}" only_a "${s}" Down ||
    fail "${s}: the generation without the L2VNI of ${B} is not applied with the peers Down: $(configured "${s}")"
  [[ "$(cdb "${s}" "KEYS 'VXLAN_TUNNEL_MAP|*'")" == "VXLAN_TUNNEL_MAP|${a_mapping}" && "$(mappings "${s}")" == "${a_mapping}" ]] ||
    fail "${s}: other mappings than that of ${A}: running $(cdb "${s}" "KEYS 'VXLAN_TUNNEL_MAP|*'" | paste -sd' '), saved $(mappings "${s}" | paste -sd' ')"
  [[ -z "$(cdb "${s}" "KEYS 'BGP_GLOBALS_EVPN_VNI|*|${VNI[${B}]}'")$(cdb "${s}" "KEYS 'BGP_GLOBALS_EVPN_VNI_RT|*|${VNI[${B}]}|*'")" ]] || fail "${s}: BGP rows of VNI ${VNI[${B}]} are left"
  frr="$(vtysh_on "${s}" "show running-config")" && [[ "${frr}" == *"advertise-all-vni"* ]] || fail "${s}: cannot read FRR's configuration"
  if grep -qE "^ *vni ${VNI[${B}]}\$" <<<"${frr}"; then fail "${s}: FRR still has VNI ${VNI[${B}]}"; fi
  vlab::log "6. ${s}: VNI ${VNI[${B}]} is gone, running and saved"
done
peers_admin Up
for s in "${SWITCHES[@]}"; do
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s}: the peers Up" only_a "${s}" Up || fail "${s}: the generation with the peers Up is not applied: $(configured "${s}")"
done
overlay_up 6 "${A}"
forwards 6 "${A}"

vlab::log "PASS: two tenants from intent objects alone on ${LEAF} and ${SPINE}: each forwards between the switches and only in its own VNI; a deleted tenant loses its ports and its traffic, its VNI goes while the peers are Down, and the other one works"
