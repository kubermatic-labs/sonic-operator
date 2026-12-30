#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: a DHCP relay on a VLAN, delivered by the switchlet.
#
# On the switchlet leaf from 050 (enrolled first if it is not), whose third
# front-panel port has the lab client:
#
# 1. The dhcp_relay feature is disabled, as it is on SONiC-VS. A generation
#    with a VLAN, its routed interface and a SwitchDHCPRelay is rolled back,
#    because there is no relay to start: no VLAN is left, running or saved.
# 2. With the feature enabled, a generation with another server is applied and
#    saved. The dhcrelay process in the dhcp_relay container serves the VLAN
#    and has exactly that server in its arguments.
# 3. The client sends a DHCPDISCOVER into the VLAN. The leaf sends it to the
#    server as unicast, with its address in the VLAN as gateway. No server
#    answers: a complete lease is not tested.
# 4. A second IPv4 server and an IPv6 server are added in one generation: the
#    rows, the arguments of dhcrelay, and dhcp6relay runs.
# 5. The SwitchDHCPRelay is deleted. The switchlet does not delete a relay: the
#    rows and the processes stay, and the SwitchConfig reports DeleteBlocked.
#
# At the end, also on failure, the objects are deleted, the rows of the VLAN
# are removed by hand while the switchlet is stopped, the feature and the lab's
# addresses of the client's port are put back and saved, and the leaf enrolls
# once more, so that its journals know nothing of the relay. What cannot be
# cleaned up is named in LEFT ON lines of
# scenarios/switchlet-dhcp-relay-cleanup.log in the artifacts, and the scenario
# exits VLAB_UNCLEAN_CODE.
# vlab-scenario-kill-after: 1200

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

P="vlab-062"
VLAN=762
ADDR4="198.51.100.193"
ADDR6="2001:db8:762::1"
# Of the generation that cannot be applied, and the ones added in step 4.
SERVER_REFUSED="203.0.113.61"
SERVER_SECOND="203.0.113.62"
SERVER6="2001:db8:763::2"
SERVER_MAC="02:00:00:00:07:62"

vlab::require jq
sl::require
sl::pick
sl::ensure_switchlet

cdb() { sl::cdb "${SL_IP}" "$1"; }
sc() { sl::sc_field "${SL_SW}" "$1"; }
on() { vlab::ssh "${SL_IP}" "$1" </dev/null | tr -d '\r'; }
client() { kubectl exec -n "${VLAB_NAMESPACE}" deploy/client1 -- docker exec client1 "$@" </dev/null; }
saved() { on "sudo jq -c '$1' /etc/sonic/config_db.json"; }
relay_running() { [[ "$(on "docker inspect --format '{{.State.Running}}' dhcp_relay 2>/dev/null")" == true ]]; }
relay_stopped() { ! relay_running; }
relay_args() { on "docker exec dhcp_relay ps -eo args= 2>/dev/null" | grep "^/usr/sbin/$1\( \|\$\)"; } # PROGRAM
dump() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o yaml >&2 || true
  sl::switchlet_log "" | tail -n 60 >&2 || true
  on "systemctl status dhcp_relay.service --no-pager 2>&1 | tail -n 20; docker ps -a --filter name=dhcp_relay; docker exec dhcp_relay supervisorctl status; docker exec dhcp_relay ps -eo args=; docker exec dhcp_relay cat /etc/supervisor/conf.d/docker-dhcp-relay.supervisord.conf | grep -A1 '^\[program:.*relay'; sudo grep dhcp /var/log/syslog | tail -n 40" >&2 || true
}
fail() {
  dump
  vlab::die "$*"
}

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-dhcp-relay-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
changed=""
neighbor=""
unclean=""
KINDS=(switchdhcprelay switchl3interface switchvlan)
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $*"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$*" >>"${REPORT}"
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
settled() { # the newest generation is applied and has no VLAN of the scenario
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" && " $(sc '{.spec.vlans[*].id}') " != *" ${VLAN} "* ]]
}
vlan_rows() { cdb "KEYS '*'" | grep -E "\|Vlan${VLAN}(\||\$)" || true; }
# remove_vlan deletes what is left of the VLAN, the switchlet being stopped:
# addresses, interface, relay and members, then the VLAN once they are gone.
remove_vlan() {
  local key pattern
  for pattern in "^VLAN_INTERFACE\|Vlan${VLAN}\|" "^(VLAN_INTERFACE|DHCP_RELAY|DHCPV4_RELAY)\|Vlan${VLAN}\$" "^VLAN_MEMBER\|Vlan${VLAN}\|" "^VLAN\|Vlan${VLAN}\$"; do
    while read -r key; do
      [[ -z "${key}" ]] || cdb "DEL '${key}'" </dev/null >/dev/null
    done < <(vlan_rows | grep -E "${pattern}")
    sleep 5
  done
  [[ -z "$(vlan_rows)" ]]
}
# shellcheck disable=SC2329 # called by vlab::wait_for
link_gone() { [[ "$(on "test -e /sys/class/net/Vlan${VLAN} && echo yes || echo no")" == no ]]; }
cleanup() {
  local rc=$? key manual
  trap '' TERM INT HUP PIPE
  set +e
  [[ -z "${neighbor}" ]] || on "sudo ip neigh del ${server} dev ${uplink}" 2>/dev/null
  if [[ -n "${changed}" ]]; then
    delete_objects
    vlab::wait_for 120 5 "the scenario's objects to go" objects_gone ||
      left "objects labelled vlab.sonic.k8c.io/scenario=${P} in the cluster. Manual step: find out what holds their finalizers and delete them"
    vlab::wait_for 300 5 "${SL_SW}: the generation without the VLAN" settled
    manual="Manual step: stop ${SL_UNIT}, wait until its transaction journal has no \"entry\", delete the rows of Vlan${VLAN} from CONFIG_DB, run 'sudo config feature state dhcp_relay ${feature}', put back the lab's addresses with 'sonic-db-cli CONFIG_DB HSET KEY NULL NULL' for each of: $(paste -sd' ' "${work}/interfaces"), run 'sudo config save -y', and enroll the leaf again with 050"
    if ! on "sudo systemctl stop ${SL_UNIT}"; then
      left "its switchlet cannot be stopped, so the relay and its VLAN stay. ${manual}"
    elif ! vlab::sync_saved_config "${SL_IP}"; then # waits until no transaction is in flight
      left "a transaction in flight, the relay and its VLAN. ${manual}"
    else
      on "sudo config feature state dhcp_relay ${feature}" >&2
      if ! remove_vlan || ! vlab::wait_for 60 3 "Vlan${VLAN} to go from the kernel" link_gone; then
        left "Vlan${VLAN}: $(vlan_rows | paste -sd' '). ${manual}"
      fi
      while read -r key; do
        cdb "HSET '${key}' NULL NULL" </dev/null >/dev/null
      done <"${work}/interfaces"
      [[ "$(cdb "HGET 'FEATURE|dhcp_relay' state")" == "${feature}" ]] || left "the feature dhcp_relay is not ${feature}. ${manual}"
      # sl::first_boot saves the running configuration, and exits on failure.
      if ! (sl::first_boot) || ! vlab::wait_for 300 5 "${SL_SW}: the generation without the VLAN" settled; then
        left "its switchlet does not deliver it after the cleanup. Manual step: read the switchlet's log, and enroll the leaf again with 050"
      fi
    fi
  fi
  rm -rf "${work}"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
trap cleanup EXIT

objects_gone || vlab::die "objects of ${P} exist before the scenario"
[[ -z "$(vlan_rows)" ]] || vlab::die "${SL_SW}: Vlan${VLAN} exists before the scenario"
sl::has_flag sonic-container-socket || vlab::die "${SL_SW}: the installed switchlet has no access to the SONiC containers"

# What the image has.
feature="$(cdb "HGET 'FEATURE|dhcp_relay' state")"
images="$(on "docker images --format '{{.Repository}}:{{.Tag}}' | grep -i dhcp-relay | paste -sd' '")" || true
vlab::log "${SL_SW}: feature dhcp_relay '${feature}', images '${images}', container $(on "docker ps -a --filter name=dhcp_relay --format '{{.Status}}'"), type $(cdb "HGET 'DEVICE_METADATA|localhost' type"), has_sonic_dhcpv4_relay '$(cdb "HGET 'DEVICE_METADATA|localhost' has_sonic_dhcpv4_relay")'"
[[ -n "${images}" && "${feature}" =~ ^(enabled|disabled)$ ]] || vlab::die "${SL_SW}: the image has no dhcp_relay container that can be switched on"

# The server is the other end of the leaf's first link: a neighbor entry is
# enough for the leaf to send to it. clos-small.clab.yml and clos.clab.yml
# connect client1 to the third port of the first leaf.
mapfile -t ports < <(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | sed -n 1,3p)
((${#ports[@]} == 3)) || vlab::die "${SL_SW}: fewer than three front-panel ports"
uplink="${ports[0]}" client_port="${ports[2]}"
server="$(cdb "KEYS 'INTERFACE|${uplink}|*'" | sed 's/.*|//' | python3 -c '
import ipaddress, sys
for line in sys.stdin:
    i = ipaddress.ip_interface(line.strip())
    if i.version == 4:
        print(next(h for h in i.network.hosts() if h != i.ip))
        break')"
[[ -n "${server}" ]] || vlab::die "${SL_SW}: ${uplink} has no IPv4 address"
{
  cdb "KEYS 'INTERFACE|${client_port}'"
  cdb "KEYS 'INTERFACE|${client_port}|*'"
} | sed '/^$/d' >"${work}/interfaces"
while read -r key; do
  fields="$(cdb "HGETALL '${key}'" </dev/null)"
  [[ "${fields}" == *NULL* ]] || vlab::skip "${SL_SW}: ${key} has fields the scenario cannot restore: ${fields}"
done <"${work}/interfaces"

changed=yes
if [[ "${feature}" == enabled ]]; then
  on "sudo config feature state dhcp_relay disabled" >&2
fi
vlab::wait_for 120 3 "dhcp_relay to stop" relay_stopped || fail "${SL_SW}: dhcp_relay runs although its feature is disabled"
# A routed port cannot be a VLAN member. Addresses first, then the interface.
while read -r key; do
  cdb "DEL '${key}'" </dev/null >/dev/null
done < <(sort -r "${work}/interfaces")
vlab::sync_saved_config "${SL_IP}"

relay() { # IPV4SERVERS IPV6SERVERS (JSON lists)
  cat <<YAML
---
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchDHCPRelay
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: ${P}
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  vlanID: ${VLAN}
  ipv4Servers: $1
  ipv6Servers: $2
YAML
}

# 1. No relay to start. The objects are compiled into one generation while the
# switchlet is stopped.
failed_before="$(sc '{.status.failedGeneration}')"
on "sudo systemctl stop ${SL_UNIT}"
{
  cat <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: ${P}
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  vlanID: ${VLAN}
  reconcilePolicy: Owned
  deletionPolicy: Delete
  members: [{interfaceName: ${client_port}, taggingMode: untagged}]
---
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: ${P}
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  name: Vlan${VLAN}
  addresses: ["${ADDR4}/26", "${ADDR6}/64"]
YAML
  relay "[\"${SERVER_REFUSED}\"]" "[]"
} | kubectl apply -f - >/dev/null
servers() { sc "{.spec.vlans[?(@.id==${VLAN})].dhcpRelay.ipv4Servers[*]} {.spec.vlans[?(@.id==${VLAN})].dhcpRelay.ipv6Servers[*]}"; }
# shellcheck disable=SC2329 # called by vlab::wait_for
compiled() { [[ "$(servers)" == "$1" && "$(sc '{.spec.l3Interfaces[*].name}')" == *"Vlan${VLAN}"* ]]; }
vlab::wait_for 120 3 "a SwitchConfig with the relay" compiled "${SERVER_REFUSED} " || fail "${SL_SW}: the SwitchConfig does not have the relay"
refused="$(sc '{.metadata.generation}')"
on "sudo systemctl start ${SL_UNIT}"
# shellcheck disable=SC2329 # called by vlab::wait_for
rolled_back() {
  [[ "$(sc '{.status.appliedGeneration}')" != "${refused}" ]] || fail "${SL_SW}: a relay was applied without its container"
  [[ "$(sc '{.status.failedGeneration}')" == "${refused}" ]]
}
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW}: the generation without a relay container is rolled back" rolled_back || fail "${SL_SW}: generation ${refused} is not rolled back"
[[ -z "$(vlan_rows)" ]] || fail "${SL_SW}: rows of Vlan${VLAN} are left of the rolled back generation: $(vlan_rows | paste -sd' ')"
[[ "$(saved ".VLAN[\"Vlan${VLAN}\"]")" == null ]] || fail "${SL_SW}: Vlan${VLAN} of the rolled back generation was saved"
vlab::log "1. ${SL_SW}: generation ${refused} rolled back without a relay container: $(sc '{.status.conditions[?(@.type=="Configured")].message}')"

# 2. The relay.
on "sudo config feature state dhcp_relay enabled" >&2
vlab::wait_for 180 5 "the dhcp_relay container" relay_running || fail "${SL_SW}: the dhcp_relay container does not run with its feature enabled"
# deliver WHAT V4 V6: applies the relay with these servers and waits until its
# generation is applied, at the first try.
deliver() {
  local generation
  generation="$(sc '{.metadata.generation}')"
  relay "$2" "$3" | kubectl apply -f - >/dev/null
  # shellcheck disable=SC2329 # called by vlab::wait_for
  delivered() {
    [[ "$(sc '{.status.failedGeneration}')" == "${refused}" ]] || fail "${SL_SW}: $1: rolled back: $(sc '{.status.conditions[?(@.type=="Configured")].message}')"
    sl::applied_after "${SL_SW}" "${generation}"
  }
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW}: $1" delivered "$1" || fail "${SL_SW}: $1: not applied"
  vlab::log "${SL_SW}: $1: generation $(sc '{.metadata.generation}') applied"
}
deliver "2. the relay to ${server}" "[\"${server}\"]" "[]"
rows() { # V4 V6, comma separated: running and saved
  local want4 want6
  want4="$(jq -cn --arg s "$1" '$s | split(",")')"
  want6="$(jq -cn --arg s "$2" 'if $s == "" then null else ($s | split(",")) end')"
  [[ "$(cdb "HGET 'VLAN|Vlan${VLAN}' 'dhcp_servers@'")" == "$1" ]] || fail "${SL_SW}: CONFIG_DB does not have the relay servers $1"
  [[ "$(cdb "HGET 'DHCP_RELAY|Vlan${VLAN}' 'dhcpv6_servers@'")" == "$2" ]] || fail "${SL_SW}: CONFIG_DB does not have the relay servers '$2'"
  [[ "$(saved "[.VLAN[\"Vlan${VLAN}\"].dhcp_servers, .DHCP_RELAY[\"Vlan${VLAN}\"].dhcpv6_servers]")" == "[${want4},${want6}]" ]] || fail "${SL_SW}: config_db.json does not have the relay servers '$1' and '$2'"
}
# relays_to SERVERS...: the only dhcrelay serves the VLAN, and exactly these
# follow its last option, an upstream port. SONiC adds "-pg GATEWAY" only for a
# VLAN with a secondary address.
relays_to() {
  local args
  args="$(relay_args dhcrelay)" || return 1
  [[ "$(wc -l <<<"${args}")" == 1 && " ${args} " == *" -id Vlan${VLAN} "* && "${args}" =~ \ -iu\ [A-Za-z0-9]+\ ([0-9. ]+)$ && "${BASH_REMATCH[1]}" == "$*" ]]
}
rows "${server}" ""
relays_to "${server}" || fail "${SL_SW}: dhcrelay does not relay Vlan${VLAN} to ${server}: $(relay_args dhcrelay)"
vlab::log "2. ${SL_SW}: $(relay_args dhcrelay)"

# 3. A request of the client.
client_mac="$(client cat /sys/class/net/eth1/address)"
[[ "${client_mac}" =~ ^([0-9a-f]{2}:){5}[0-9a-f]{2}$ ]] || fail "client1: no MAC address of eth1"
neighbor=yes
on "sudo ip neigh replace ${server} lladdr ${SERVER_MAC} nud permanent dev ${uplink}"
client sh -c 'udhcpc -i eth1 -f -n -q -s /bin/true -t 15 -T 2 >/dev/null 2>&1' &
sender=$!
packet="$(on "sudo timeout 40 tcpdump -nn -vv -c 1 -i ${uplink} udp and dst host ${server} and dst port 67 2>/dev/null")" || true
wait "${sender}" 2>/dev/null || true
on "sudo ip neigh del ${server} dev ${uplink}"
neighbor=""
[[ "${packet}" == *"Gateway-IP ${ADDR4}"* && "${packet}" == *"Client-Ethernet-Address ${client_mac}"* ]] ||
  fail "${SL_SW}: the client's DHCPDISCOVER was not relayed to ${server}: '${packet}'"
vlab::log "3. ${SL_SW}: the request of ${client_mac} left ${uplink} to ${server} with gateway ${ADDR4}"

# 4. More servers, and IPv6.
mapfile -t both < <(printf '%s\n' "${server}" "${SERVER_SECOND}" | LC_ALL=C sort)
deliver "4. a second IPv4 server and an IPv6 server" "[\"${both[0]}\", \"${both[1]}\"]" "[\"${SERVER6}\"]"
rows "${both[0]},${both[1]}" "${SERVER6}"
relays_to "${both[@]}" || fail "${SL_SW}: dhcrelay does not relay Vlan${VLAN} to ${both[*]}: $(relay_args dhcrelay)"
relay_args dhcp6relay >/dev/null || fail "${SL_SW}: dhcp6relay does not run"
vlab::log "4. ${SL_SW}: $(relay_args dhcrelay); $(relay_args dhcp6relay)"

# 5. The switchlet does not delete a relay, and says so.
generation="$(sc '{.metadata.generation}')"
kubectl delete switchdhcprelay "${P}" --timeout=120s >/dev/null
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW}: the generation without the relay" sl::applied_after "${SL_SW}" "${generation}" || fail "${SL_SW}: the generation without the relay is not applied"
# shellcheck disable=SC2329 # called by vlab::wait_for
blocked() { [[ "$(sc '{.status.conditions[?(@.type=="Configured")].reason}')" == DeleteBlocked && "$(sc '{.status.conditions[?(@.type=="Configured")].message}')" == *DHCPRelay* ]]; }
vlab::wait_for 60 3 "${SL_SW}: DeleteBlocked for the relay" blocked || fail "${SL_SW}: the SwitchConfig does not report the relay as DeleteBlocked"
rows "${both[0]},${both[1]}" "${SERVER6}"
relays_to "${both[@]}" || fail "${SL_SW}: dhcrelay stopped although the relay was not deleted"
vlab::log "5. ${SL_SW}: the relay stays: $(sc '{.status.conditions[?(@.type=="Configured")].message}')"
[[ "$(sc '{.status.failedGeneration}')" == "${refused}" ]] || fail "${SL_SW}: a generation after ${refused} was rolled back (before the scenario: '${failed_before}')"

vlab::log "PASS: ${SL_SW}: the switchlet starts a DHCP relay for a VLAN and changes its servers, a client's request reaches the server's link, and a relay without a container is rolled back"
