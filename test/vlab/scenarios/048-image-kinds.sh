#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the kinds a generation rolls back when they are not in effect
# work without SONiC container access.
#
# The installed switchlet is restarted without --sonic-container-socket for the
# scenario, so it checks with Redis and netlink alone. A SwitchPortChannel and a
# SwitchL3Interface on a loopback go through a SwitchConfig generation;
# PortChannel and L3Interface must be verified in effect, or the generation is
# rolled back. Deleting both objects deletes what they created; the lab's
# interface configuration of the member port is restored.
#
# A SwitchStaticRoute, whose checks need the bgp container (FRR's route
# state) but whose preflight does not, is refused before anything is written:
# its generation fails, and STATIC_ROUTE never gets the route
# (kubermatic-labs/sonic-operator#159).
#
# MLAG needs two leaves and EVPN needs FRR in unified mode (frrcfgd) and
# container access. The small topology has one leaf, this scenario takes the
# container access away, and the lab starts its switches in traditional mode
# (only 059 puts its leaf into unified mode), so neither is covered here.
#
# Needs the manager with --enable-switchconfig-compiler; skipped otherwise.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

SC_NAMESPACE="sonic-switches"
P="vlab-045"
LAG="PortChannel45"
LO="Loopback45"
LO_ADDR="198.51.100.45/32"
ROUTE="203.0.113.48/32"
ROUTE_VIA="198.51.100.48"

sl::require_leaf
sw="${SL_SW}" ip="${SL_IP}"
mapfile -t switchlet_args < <(sl::switchlet_args)

cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
sdb() { vlab::ssh "${ip}" "sonic-db-cli STATE_DB $*" | tr -d '\r'; }
sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "$(vlab::object_name "${sw}")" -o jsonpath="$1" 2>/dev/null || true; }
applied_after() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$1" && "$(sc_field '{.status.appliedGeneration}')" == "${g}" ]]
}
dump() {
  kubectl get switchconfig -n "${SC_NAMESPACE}" "$(vlab::object_name "${sw}")" -o yaml >&2 || true
  kubectl get switchportchannel "${P}-lag" -o yaml >&2 || true
  kubectl get switchl3interface "${P}-lo" -o yaml >&2 || true
  kubectl get switchstaticroute "${P}-route" -o yaml >&2 || true
  sl::switchlet_log "" | tail -n 40 >&2 || true
}
wait_applied() { # GEN WHAT
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "$2" applied_after "$1" || { dump; vlab::die "$2: not applied"; }
  vlab::log "$2: generation $(sc_field '{.metadata.generation}') applied"
}
applied() { # KIND NAME
  [[ "$(kubectl get "$1" "$2" -o jsonpath='{.status.conditions[?(@.type=="Applied")].status}')" == "True" ]]
}
key_exists() { [[ "$(cdb EXISTS "'$1'")" == "1" ]]; }

work="$(mktemp -d)"
seeded=0
created=0
route_created=0
restarted=0
cleanup() {
  local rc=$?
  set +e
  if ((route_created)); then
    kubectl delete switchstaticroute "${P}-route" --ignore-not-found >/dev/null 2>&1
    sleep 20
    cdb DEL "'STATIC_ROUTE|default|${ROUTE}'" >/dev/null
  fi
  if ((created)); then
    kubectl delete switchportchannel "${P}-lag" --ignore-not-found >/dev/null 2>&1
    kubectl delete switchl3interface "${P}-lo" --ignore-not-found >/dev/null 2>&1
    sleep 30
    # What the generation without the objects did not delete.
    cdb DEL "'PORTCHANNEL_MEMBER|${LAG}|${port}'" >/dev/null
    sleep 5
    cdb DEL "'PORTCHANNEL|${LAG}'" "'LOOPBACK_INTERFACE|${LO}|${LO_ADDR}'" >/dev/null
    sleep 5
    cdb DEL "'LOOPBACK_INTERFACE|${LO}'" >/dev/null
  fi
  if ((seeded)); then
    sleep 5
    while read -r key; do
      cdb HSET "'${key}'" NULL NULL </dev/null >/dev/null
    done <"${work}/interfaces"
    vlab::sync_saved_config "${ip}"
  fi
  rm -rf "${work}"
  if ((restarted)) && ! sl::restore_switchlet; then
    vlab::log "ERROR: ${sw}: the switchlet did not come back with SONiC container access"
    exit 1
  fi
  exit "${rc}"
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null

# 1. The switchlet runs without container access.
no_socket=()
for a in "${switchlet_args[@]}"; do
  [[ "${a}" == *sonic-container-socket=* ]] || no_socket+=("${a}")
done
since="$(vlab::ssh "${ip}" "date -u +%Y-%m-%dT%H:%M:%SZ" | tr -d '\r')"
restarted=1
sl::run_own "${no_socket[@]}" || vlab::die "${sw}: the switchlet did not come back without SONiC container access"
! sl::has_flag sonic-container-socket || vlab::die "${sw}: the switchlet still runs with SONiC container access"
grep -q 'SONiC container access off' <<<"$(sl::switchlet_log "${since}")" ||
  vlab::die "${sw}: the switchlet does not report which kinds need container access"
vlab::log "${sw} (${ip}): the switchlet runs without SONiC container access"

# 2. A free member port: the last front-panel port has no lab link. The
# lab's addresses on it make it a routed port, which cannot be a LAG member.
port="$(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -1)"
[[ -n "${port}" ]] || vlab::die "${sw}: no front-panel port"
mtu="$(cdb HGET "'PORT|${port}'" mtu)"
[[ -n "${mtu}" ]] || mtu=9100
for k in "PORTCHANNEL|${LAG}" "LOOPBACK_INTERFACE|${LO}" "LOOPBACK_INTERFACE|${LO}|${LO_ADDR}"; do
  ! key_exists "${k}" || vlab::die "${sw}: ${k} exists before the scenario"
done
[[ -z "$(cdb KEYS "'PORTCHANNEL_MEMBER|*|${port}'")" ]] || vlab::die "${sw}: ${port} is a LAG member before the scenario"
{
  cdb KEYS "'INTERFACE|${port}'"
  cdb KEYS "'INTERFACE|${port}|*'"
} | sed '/^$/d' >"${work}/interfaces"
while read -r key; do
  fields="$(cdb HGETALL "'${key}'" </dev/null)"
  [[ "${fields}" == *NULL* ]] || vlab::skip "${sw}: ${key} has fields the scenario cannot restore: ${fields}"
done <"${work}/interfaces"
seeded=1
while read -r key; do
  cdb DEL "'${key}'" </dev/null >/dev/null
done < <(sort -r "${work}/interfaces")
sleep 5
vlab::sync_saved_config "${ip}"

# 3. A port channel and a loopback through one generation.
generation="$(sc_field '{.metadata.generation}')"
created=1
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchPortChannel
metadata:
  name: ${P}-lag
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${LAG}
  members: [${port}]
  minLinks: 1
  mtu: ${mtu}
---
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${P}-lo
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${LO}
  addresses: ["${LO_ADDR}"]
EOF
wait_applied "${generation}" "${LAG} with ${port} and ${LO} ${LO_ADDR}"
vlab::wait_for 60 2 "Applied on ${P}-lag" applied switchportchannel "${P}-lag" || { dump; vlab::die "${P}-lag is not Applied"; }
vlab::wait_for 60 2 "Applied on ${P}-lo" applied switchl3interface "${P}-lo" || { dump; vlab::die "${P}-lo is not Applied"; }
# The evidence the switchlet used, read independently on the switch.
teamd="$(sdb HGETALL "'LAG_TABLE|${LAG}'")"
grep -q 'runner.active' <<<"${teamd}" || vlab::die "${sw}: tlm_teamd reports no runner for ${LAG}: ${teamd}"
vlab::log "${sw}: STATE_DB LAG_TABLE|${LAG}: $(tr '\n' ' ' <<<"${teamd}")"
vlab::log "${sw}: $(vlab::ssh "${ip}" "ip -br address show dev ${LO}; ip -d -br link show dev ${LAG}; ip -br link show dev ${port}" | tr -d '\r' | tr '\n' ';')"
vlab::ssh "${ip}" "ip -br address show dev ${LO}" | grep -q "${LO_ADDR}" || vlab::die "${sw}: ${LO} has no ${LO_ADDR} in the kernel"

# 4. Deleting the objects deletes what they created.
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchportchannel "${P}-lag" >/dev/null
kubectl delete switchl3interface "${P}-lo" >/dev/null
wait_applied "${generation}" "the generation without ${LAG} and ${LO}"
gone() {
  local k
  for k in "PORTCHANNEL|${LAG}" "PORTCHANNEL_MEMBER|${LAG}|${port}" "LOOPBACK_INTERFACE|${LO}" "LOOPBACK_INTERFACE|${LO}|${LO_ADDR}"; do
    ! key_exists "${k}" || return 1
  done
}
vlab::wait_for 60 5 "the deletes" gone || { dump; vlab::die "${sw}: ${LAG} or ${LO} is still configured after its object was deleted"; }
created=0
vlab::log "${sw}: ${LAG} and ${LO} were applied without SONiC container access and deleted again"

# 5. A static route needs the bgp container for its checks. Without
# container access its generation is refused before anything is written.
route_key="STATIC_ROUTE|default|${ROUTE}"
! key_exists "${route_key}" || vlab::die "${sw}: ${route_key} exists before the scenario"
saved_before="$(vlab::ssh "${ip}" "sha256sum /etc/sonic/config_db.json" | tr -d '\r')"
generation="$(sc_field '{.metadata.generation}')"
route_created=1
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchStaticRoute
metadata:
  name: ${P}-route
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  prefix: ${ROUTE}
  nextHops:
    - address: ${ROUTE_VIA}
EOF
route_generation=""
route_failed() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "${generation}" ]] || return 1
  # Refused before the transaction. The switchlet writes attemptedGeneration only
  # for a generation it applied or rolled back, and names the one it refused in
  # the condition.
  [[ "$(sc_field '{.status.conditions[?(@.type=="Configured")].status}')" == "False" &&
    "$(sc_field '{.status.conditions[?(@.type=="Configured")].observedGeneration}')" == "${g}" ]] || return 1
  route_generation="${g}"
}
vlab::wait_for 300 5 "the static route's generation to fail" route_failed || { dump; vlab::die "${sw}: the generation with ${P}-route was not refused"; }
vlab::log "${sw}: generation ${route_generation}: $(sc_field '{.status.conditions[?(@.type=="Configured")].message}')"
[[ "$(sc_field '{.status.appliedGeneration}')" != "${route_generation}" ]] ||
  vlab::die "${sw}: the generation with the static route is reported applied"
! key_exists "${route_key}" || vlab::die "${sw}: ${route_key} was written without container access"
[[ "$(vlab::ssh "${ip}" "sha256sum /etc/sonic/config_db.json" | tr -d '\r')" == "${saved_before}" ]] ||
  vlab::die "${sw}: the saved configuration changed for the refused static route"
vlab::log "${sw}: generation ${route_generation} with ${ROUTE} was refused before anything was written and not saved"
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchstaticroute "${P}-route" >/dev/null
wait_applied "${generation}" "the generation without ${P}-route"
! key_exists "${route_key}" || vlab::die "${sw}: ${route_key} is configured after its object was deleted"
route_created=0
