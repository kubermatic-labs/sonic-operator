#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: VLAN members that the switchlet removes (#140).
#
# On the switchlet leaf from 050 (enrolled first if it is not), with two
# SwitchVLANs in reconcilePolicy Owned and deletionPolicy Delete:
#
# 1. One VLAN gets a port untagged and a port channel tagged, the other is
#    empty. Their objects are Ready for the current generation. A member
#    added by hand is foreign from the start.
# 2. The untagged port moves to the other VLAN by one change to both
#    SwitchVLANs. Nothing is rolled back.
# 3. The port channel leaves the VLAN and its SwitchPortChannel is deleted:
#    the row goes and nothing is reported as blocked.
# 4. status.vlans has the members that are in CONFIG_DB, for the applied
#    generation. The foreign member is still there.
# 5. Once the foreign member is removed by hand, deleting the SwitchVLANs
#    deletes both VLANs.
#
# At the end, also on failure, the objects are deleted, the lab's addresses of
# the three ports are put back and the configuration is saved. What cannot be
# cleaned up is named in LEFT ON lines of
# scenarios/switchlet-vlan-ownership-cleanup.log in the artifacts, and the
# scenario exits VLAB_UNCLEAN_CODE.
# vlab-scenario-kill-after: 900
#
# Needs VLAB_ENROLLMENT=1 (see 050), and the agent with
# -switchconfig-ownership-file; skipped otherwise.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

P="vlab-058"
V1=758
V2=759
LAG="PortChannel758"

sl::require
sl::pick
sl::ensure_switchlet

cdb() { sl::cdb "${SL_IP}" "$1"; }
sc() { sl::sc_field "${SL_SW}" "$1"; }
mode() { cdb "HGET 'VLAN_MEMBER|Vlan$1|$2' tagging_mode"; }
exists() { [[ "$(cdb "EXISTS '$1'")" == 1 ]]; }
gone() { [[ "$(cdb "EXISTS '$1'")" == 0 ]]; }
settled() { # the newest generation is applied
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" ]]
}
dump() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "${SL_SW}" -o yaml >&2 || true
  sl::agent_log "" | tail -n 60 >&2 || true
}
fail() {
  dump
  vlab::die "$*"
}
reach() { # WHAT COMMAND...: the state is reached, and applied
  local what="$1"
  shift
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${what}" "$@" || fail "${what}: not reached"
  vlab::log "${what}: generation $(sc '{.metadata.generation}') applied"
}
# reported VLAN prints the members in status.vlans, if it is of the applied
# generation.
reported() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "${SL_SW}" -o json | jq -r --argjson id "$1" '
    if .status.vlans.generation == .metadata.generation and .status.appliedGeneration == .metadata.generation then
      [.status.vlans.items[]? | select(.id == $id) | .members[]? | "\(.interfaceName)=\(.taggingMode)"] | sort | join(" ")
    else "not reported" end'
}
vlan() { # NAME ID MEMBERS (a JSON list body)
  cat <<YAML
---
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: ${P}-$1
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  vlanID: $2
  managementPolicy: Manage
  reconcilePolicy: Owned
  deletionPolicy: Delete
  members: [$3]
YAML
}
member() { printf '{"interfaceName": "%s", "taggingMode": "%s"}' "$1" "$2"; }

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-vlan-ownership-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
changed=0
foreign=""
unclean=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $*"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$*" >>"${REPORT}"
}
objects_gone() {
  local names
  names="$(kubectl get switchvlan/"${P}-1" switchvlan/"${P}-2" switchportchannel/"${P}-lag" --ignore-not-found -o name 2>/dev/null)" && [[ -z "${names}" ]]
}
rows_gone() { gone "VLAN|Vlan${V1}" && gone "VLAN|Vlan${V2}" && gone "PORTCHANNEL|${LAG}" && settled; }
all_gone() { objects_gone && rows_gone; }
cleanup() {
  local rc=$? key by_hand
  trap '' TERM INT HUP PIPE
  set +e
  if ((changed)); then
    [[ -z "${foreign}" ]] || cdb "DEL 'VLAN_MEMBER|Vlan${V1}|${foreign}'" >/dev/null
    # The members go before the port channel, so that no delete is blocked.
    {
      kubectl get switchvlan "${P}-1" >/dev/null 2>&1 && vlan 1 "${V1}" ""
      kubectl get switchvlan "${P}-2" >/dev/null 2>&1 && vlan 2 "${V2}" ""
    } | kubectl apply -f - >/dev/null 2>&1
    kubectl delete switchportchannel "${P}-lag" --ignore-not-found --timeout=60s >/dev/null 2>&1
    vlab::wait_for 120 5 "${SL_SW}: ${LAG} removed" gone "PORTCHANNEL|${LAG}"
    kubectl delete switchvlan "${P}-1" "${P}-2" --ignore-not-found --timeout=60s >/dev/null 2>&1
    by_hand="read the agent's log and the SwitchConfig's status, delete the objects ${P}-*, wait until their generation is applied and check that Vlan${V1}, Vlan${V2} and ${LAG} are gone from CONFIG_DB; then put back the lab's addresses with 'sonic-db-cli CONFIG_DB HSET KEY NULL NULL' for each of: $(paste -sd' ' "${work}/interfaces"), and 'sudo config save -y'"
    if vlab::wait_for 300 5 "${SL_SW}: the scenario's VLANs and port channel removed" all_gone; then
      while read -r key; do
        cdb "HSET '${key}' NULL NULL" </dev/null >/dev/null
      done <"${work}/interfaces"
      vlab::sync_saved_config "${SL_IP}" || left "the running configuration is not saved. Manual step: once no transaction is in flight, 'sudo config save -y'"
    else
      dump
      left "the VLANs or the port channel of the scenario. Manual step: ${by_hand}"
    fi
  fi
  rm -rf "${work}"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
trap cleanup EXIT

capabilities="$(sc '{.status.driver.capabilities}')"
[[ "${capabilities}" == *'"vlan-ownership"'* ]] || fail "${SL_SW}: its switchlet does not report the capability vlan-ownership: ${capabilities}"
[[ "${capabilities}" == *'"vlan-deletion"'* ]] ||
  vlab::skip "the agent on ${SL_SW} runs without -switchconfig-ownership-file (set AGENT_ARGS for redeploy_agent.sh)"

# The last three front-panel ports have no lab link. The lab's addresses on
# them make them routed ports, which cannot be VLAN or port channel members.
mapfile -t ports < <(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -3)
((${#ports[@]} == 3)) || vlab::die "${SL_SW}: fewer than three front-panel ports"
port="${ports[1]}" lag_port="${ports[2]}"
mtu="$(cdb "HGET 'PORT|${lag_port}' mtu")"
[[ "${mtu}" =~ ^[0-9]+$ ]] || vlab::die "${SL_SW}: ${lag_port} has no configured MTU"
for key in "VLAN|Vlan${V1}" "VLAN|Vlan${V2}" "PORTCHANNEL|${LAG}"; do
  gone "${key}" || vlab::die "${SL_SW}: ${key} exists before the scenario"
done
for p in "${ports[@]}"; do
  cdb "KEYS 'INTERFACE|${p}'"
  cdb "KEYS 'INTERFACE|${p}|*'"
done | sed '/^$/d' >"${work}/interfaces"
while read -r key; do
  fields="$(cdb "HGETALL '${key}'" </dev/null)"
  [[ "${fields}" == *NULL* ]] || vlab::skip "${SL_SW}: ${key} has fields the scenario cannot restore: ${fields}"
done <"${work}/interfaces"
changed=1
# Addresses first, then the interfaces.
while read -r key; do
  cdb "DEL '${key}'" </dev/null >/dev/null
done < <(sort -r "${work}/interfaces")
vlab::sync_saved_config "${SL_IP}"
vlab::log "${SL_SW}: ports ${port} and ${lag_port} are free, ${ports[0]} is the foreign member"
failed_before="$(sc '{.status.failedGeneration}')"

# 1. A port untagged and a port channel tagged in the first VLAN.
{
  cat <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchPortChannel
metadata:
  name: ${P}-lag
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  name: ${LAG}
  members: ["${lag_port}"]
  minLinks: 1
  mtu: ${mtu}
YAML
  vlan 1 "${V1}" "$(member "${port}" untagged), $(member "${LAG}" tagged)"
  vlan 2 "${V2}" ""
} | kubectl apply -f - >/dev/null
created() { [[ "$(mode "${V1}" "${port}")" == untagged && "$(mode "${V1}" "${LAG}")" == tagged ]] && exists "VLAN|Vlan${V2}" && settled; }
reach "${SL_SW}: Vlan${V1} with ${port} and ${LAG}" created
for n in 1 2; do
  downgraded="$(kubectl get switchvlan "${P}-${n}" -o jsonpath='{.status.conditions[?(@.type=="Downgraded")].message}')"
  [[ -z "${downgraded}" ]] || fail "SwitchVLAN ${P}-${n} is downgraded: ${downgraded}"
done
ready() { # both VLANs and the port channel are Ready, reason Applied, for their current generation
  kubectl get "switchvlan/${P}-1" "switchvlan/${P}-2" "switchportchannel/${P}-lag" -o json | jq -e '
    [.items[] | .metadata.generation as $g | .status.conditions[]?
      | select(.type == "Ready" and .status == "True" and .reason == "Applied" and .observedGeneration == $g)] | length == 3' >/dev/null
}
reach "the SwitchVLANs and the SwitchPortChannel are Ready" ready
foreign="${ports[0]}"
cdb "HSET 'VLAN_MEMBER|Vlan${V1}|${foreign}' tagging_mode tagged" >/dev/null

# 2. The untagged VLAN of the port, by one change.
{
  vlan 1 "${V1}" "$(member "${LAG}" tagged)"
  vlan 2 "${V2}" "$(member "${port}" untagged)"
} | kubectl apply -f - >/dev/null
moved() { gone "VLAN_MEMBER|Vlan${V1}|${port}" && [[ "$(mode "${V2}" "${port}")" == untagged ]] && settled; }
reach "${SL_SW}: ${port} moved untagged from Vlan${V1} to Vlan${V2}" moved
[[ "$(mode "${V1}" "${LAG}")" == tagged ]] || fail "${LAG} left Vlan${V1}"

# 3. The port channel, which is a member of the VLAN.
vlan 1 "${V1}" "" | kubectl apply -f - >/dev/null
kubectl delete switchportchannel "${P}-lag" --timeout=120s >/dev/null
lag_gone() { gone "PORTCHANNEL|${LAG}" && gone "VLAN_MEMBER|Vlan${V1}|${LAG}" && settled; }
reach "${SL_SW}: ${LAG} deleted, a member of Vlan${V1} until then" lag_gone
reason="$(sc '{.status.conditions[?(@.type=="Configured")].reason}')"
[[ "${reason}" != DeleteBlocked ]] || fail "deleting ${LAG}: $(sc '{.status.conditions[?(@.type=="Configured")].message}')"
[[ "$(sc '{.status.failedGeneration}')" == "${failed_before}" ]] || fail "a generation was rolled back"

# 4. What the switchlet reports.
exact() { [[ "$(reported "${V1}")" == "${foreign}=tagged" && "$(reported "${V2}")" == "${port}=untagged" ]]; }
vlab::wait_for 60 3 "the members in status.vlans" exact || fail "status.vlans: Vlan${V1} '$(reported "${V1}")', Vlan${V2} '$(reported "${V2}")'"
[[ "$(mode "${V1}" "${foreign}")" == tagged ]] || fail "the foreign member ${foreign} was removed"

# 5. The VLANs, once nothing foreign is in them.
cdb "DEL 'VLAN_MEMBER|Vlan${V1}|${foreign}'" >/dev/null
foreign=""
kubectl delete switchvlan "${P}-1" "${P}-2" --timeout=120s >/dev/null
reach "${SL_SW}: Vlan${V1} and Vlan${V2} deleted with their SwitchVLANs" all_gone

vlab::log "PASS: ${SL_SW}: the switchlet moves a port's untagged VLAN, deletes a port channel that is a VLAN member, keeps a foreign member and reports the members in status.vlans"
