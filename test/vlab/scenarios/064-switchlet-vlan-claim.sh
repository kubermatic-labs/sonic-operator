#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: full ownership of an adopted VLAN (#354).
#
# On the switchlet leaf from 050 (enrolled first if it is not), restarted with
# --switchlet-commands, with two VLANs that were configured by hand, saved, and
# then adopted by SwitchVLANs in reconcilePolicy Owned and deletionPolicy
# Delete:
#
# 1. `kubectl sonic claim` without --yes issues nothing. With a member that was
#    added by hand and is in no SwitchVLAN, the switch refuses the claim
#    (NotClaimable) and names the row.
# 2. Without that member, the first VLAN is claimed. CONFIG_DB does not change.
#    After a restart of the switchlet, a repeated claim finds it owned already.
# 3. Both SwitchVLANs drop the same port. It leaves the claimed VLAN. It stays
#    in the VLAN that was not claimed, and a member added by hand after the
#    claim stays too.
# 4. Both SwitchVLANs are deleted. The claimed VLAN is gone, also from
#    config_db.json. The other one stays with its member.
#
# At the end, also on failure, the switchlet runs as its ZTP script installed
# it, the VLANs are removed, the lab's addresses of the three ports are put
# back and the configuration is saved. What cannot be cleaned up is named in
# LEFT ON lines of scenarios/switchlet-vlan-claim-cleanup.log in the artifacts,
# and the scenario exits VLAB_UNCLEAN_CODE.
# vlab-scenario-kill-after: 900

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

P="vlab-064"
CLAIMED=764
KEPT=765

vlab::require go
sl::require
sl::pick

plugin="${VLAB_WORK_DIR}/kubectl-sonic"
vlab::log "building kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)
claim() { # ARGS...: prints everything the plugin prints
  "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" claim "${SL_SW}" "${CLAIMED}" "$@" 2>&1
}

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
# rows prints both VLANs and their members as CONFIG_DB has them.
rows() {
  local id key
  for id in "${CLAIMED}" "${KEPT}"; do
    for key in "VLAN|Vlan${id}" $(cdb "KEYS 'VLAN_MEMBER|Vlan${id}|*'" | sort); do
      printf '%s %s\n' "${key}" "$(cdb "HGETALL '${key}'" </dev/null)"
    done
  done
}
saved_vlan() { # ID: is it in config_db.json (yes or no)
  vlab::ssh "${SL_IP}" "sudo python3 -c 'import json; print(\"yes\" if \"Vlan$1\" in json.load(open(\"/etc/sonic/config_db.json\")).get(\"VLAN\", {}) else \"no\")'" | tr -d '\r'
}
dump() {
  kubectl get switchconfig,switchcommand -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o yaml >&2 || true
  rows >&2 || true
  sl::switchlet_log "" | tail -n 60 >&2 || true
}
fail() {
  dump
  vlab::die "$*"
}
reach() { # WHAT COMMAND...: the state is reached
  local what="$1"
  shift
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${what}" "$@" || fail "${what}: not reached"
  vlab::log "${what}: generation $(sc '{.metadata.generation}') applied"
}
vlan() { # ID MEMBERS (a JSON list body)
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
  vlanID: $1
  managementPolicy: Manage
  reconcilePolicy: Owned
  deletionPolicy: Delete
  members: [$2]
YAML
}
member() { printf '{"interfaceName": "%s", "taggingMode": "%s"}' "$1" "$2"; }

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-vlan-claim-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
changed=0
restarted=0
unclean=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $*"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$*" >>"${REPORT}"
}
dropped() { # neither VLAN is in the SwitchConfig, and that is applied
  local names
  names="$(kubectl get switchvlan "${P}-${CLAIMED}" "${P}-${KEPT}" --ignore-not-found -o name 2>/dev/null)" && [[ -z "${names}" ]] &&
    settled && [[ -z "$(sc "{.spec.vlans[?(@.id==${CLAIMED})].id}{.spec.vlans[?(@.id==${KEPT})].id}")" ]]
}
members_left() { # SONiC took every member out of both VLANs
  local id keys
  for id in "${CLAIMED}" "${KEPT}"; do
    keys="$(vlab::ssh "${SL_IP}" "sonic-db-cli APPL_DB KEYS 'VLAN_MEMBER_TABLE:Vlan${id}:*' && echo end" </dev/null | tr -d '\r')"
    [[ "$(sed '/^$/d' <<<"${keys}")" == end ]] || return 1
  done
}
vlans_gone() { gone "VLAN|Vlan${CLAIMED}" && gone "VLAN|Vlan${KEPT}"; }
remove_by_hand() { # what the operator did not remove
  local id key
  for id in "${CLAIMED}" "${KEPT}"; do
    for key in $(cdb "KEYS 'VLAN_MEMBER|Vlan${id}|*'"); do
      cdb "DEL '${key}'" </dev/null >/dev/null
    done
  done
  vlab::wait_for 60 3 "the members to leave the VLANs in APPL_DB" members_left || return 1
  for id in "${CLAIMED}" "${KEPT}"; do
    cdb "DEL 'VLAN|Vlan${id}'" >/dev/null
  done
  vlans_gone
}
cleanup() {
  local rc=$? key by_hand
  trap '' TERM INT HUP PIPE
  set +e
  if ((restarted)) && ! sl::restore_switchlet; then
    left "the switchlet runs with --switchlet-commands, or does not run. Manual step: remove ${SL_DROPIN_DIR}, 'sudo systemctl daemon-reload' and 'sudo systemctl restart ${SL_UNIT}'"
  fi
  if ((changed)); then
    by_hand="read the switchlet's log and the SwitchConfig's status, delete the SwitchVLANs ${P}-* and wait until a generation without them is applied; then delete the VLAN_MEMBER rows of Vlan${CLAIMED} and Vlan${KEPT} and then their VLAN rows from CONFIG_DB, put back the lab's addresses with 'sonic-db-cli CONFIG_DB HSET KEY NULL NULL' for each of: $(paste -sd' ' "${work}/interfaces"), and 'sudo config save -y'"
    kubectl delete switchvlan "${P}-${CLAIMED}" "${P}-${KEPT}" --ignore-not-found --timeout=60s >/dev/null 2>&1
    # Nothing is removed by hand while the switchlet may still hold the VLANs.
    if vlab::wait_for 300 5 "${SL_SW}: an applied generation without the scenario's VLANs" dropped && remove_by_hand; then
      while read -r key; do
        cdb "HSET '${key}' NULL NULL" </dev/null >/dev/null
      done <"${work}/interfaces"
      vlab::sync_saved_config "${SL_IP}" || left "the running configuration is not saved. Manual step: once no transaction is in flight, 'sudo config save -y'"
    else
      dump
      left "the VLANs of the scenario. Manual step: ${by_hand}"
    fi
  fi
  rm -rf "${work}"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
trap cleanup EXIT

# The last three front-panel ports have no lab link. The lab's addresses on
# them make them routed ports, which cannot be VLAN members.
mapfile -t ports < <(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -3)
((${#ports[@]} == 3)) || vlab::die "${SL_SW}: fewer than three front-panel ports"
foreign="${ports[0]}" stays="${ports[1]}" drops="${ports[2]}"
for id in "${CLAIMED}" "${KEPT}"; do
  gone "VLAN|Vlan${id}" || vlab::die "${SL_SW}: VLAN|Vlan${id} exists before the scenario"
done
for p in "${ports[@]}"; do
  cdb "KEYS 'INTERFACE|${p}'"
  cdb "KEYS 'INTERFACE|${p}|*'"
done | sed '/^$/d' >"${work}/interfaces"
while read -r key; do
  fields="$(cdb "HGETALL '${key}'" </dev/null)"
  [[ "${fields}" == *NULL* ]] || vlab::skip "${SL_SW}: ${key} has fields the scenario cannot restore: ${fields}"
done <"${work}/interfaces"

mapfile -t args < <(sl::switchlet_args)
vlab::log "${SL_SW}: restarting the switchlet with --switchlet-commands"
restarted=1
sl::run_own "${args[@]}" -switchlet-commands || vlab::die "${SL_SW}: the switchlet did not reconnect with --switchlet-commands"
capable() { [[ "$(sc '{.status.driver.capabilities}')" == *'"vlan-claim"'* ]]; }
vlab::wait_for 60 3 "${SL_SW}: the capability vlan-claim" capable || fail "its switchlet does not report it: $(sc '{.status.driver.capabilities}')"

# The VLANs somebody configured by hand, in the saved configuration too.
changed=1
# Addresses first, then the interfaces.
while read -r key; do
  cdb "DEL '${key}'" </dev/null >/dev/null
done < <(sort -r "${work}/interfaces")
for id in "${CLAIMED}" "${KEPT}"; do
  cdb "HSET 'VLAN|Vlan${id}' vlanid ${id}" >/dev/null
  cdb "HSET 'VLAN_MEMBER|Vlan${id}|${drops}' tagging_mode tagged" >/dev/null
done
cdb "HSET 'VLAN_MEMBER|Vlan${CLAIMED}|${stays}' tagging_mode untagged" >/dev/null
vlab::sync_saved_config "${SL_IP}"
before="$(rows)"

# Adoption writes nothing.
{
  vlan "${CLAIMED}" "$(member "${stays}" untagged), $(member "${drops}" tagged)"
  vlan "${KEPT}" "$(member "${drops}" tagged)"
} | kubectl apply -f - >/dev/null
ready() { # both VLANs are Ready, reason Applied, for their current generation
  settled && kubectl get "switchvlan/${P}-${CLAIMED}" "switchvlan/${P}-${KEPT}" -o json | jq -e '
    [.items[] | .metadata.generation as $g | .status.conditions[]?
      | select(.type == "Ready" and .status == "True" and .reason == "Applied" and .observedGeneration == $g)] | length == 2' >/dev/null
}
reach "${SL_SW}: Vlan${CLAIMED} and Vlan${KEPT} are adopted" ready
[[ "$(rows)" == "${before}" ]] || fail "the adoption changed the VLANs, before: ${before}"

# 1. No claim without --yes, and none that would take a member over that
# nobody declared.
if out="$(claim)"; then
  fail "a claim without --yes succeeded: ${out}"
fi
[[ "${out}" == *"${drops} tagged"* && "${out}" == *"nothing was claimed"* ]] || fail "a claim without --yes: ${out}"
cdb "HSET 'VLAN_MEMBER|Vlan${CLAIMED}|${foreign}' tagging_mode tagged" >/dev/null
if out="$(claim --yes --wait 120s)"; then
  fail "a claim with a foreign member succeeded: ${out}"
fi
[[ "${out}" == *NotClaimable* && "${out}" == *"VLAN_MEMBER|Vlan${CLAIMED}|${foreign} is on the switch and not in the SwitchVLAN"* ]] ||
  fail "a claim with a foreign member: ${out}"
vlab::log "refused: ${out##*$'\n'}"
cdb "DEL 'VLAN_MEMBER|Vlan${CLAIMED}|${foreign}'" >/dev/null

# 2. The claim, and again after a restart.
out="$(claim --yes --wait 120s)" || fail "the claim: ${out}"
[[ "${out}" == *"recorded 3 CONFIG_DB rows"* ]] || fail "the claim: ${out}"
[[ "$(rows)" == "${before}" ]] || fail "the claim changed the VLANs, before: ${before}"
vlab::log "${SL_SW}: Vlan${CLAIMED} is claimed"
sl::run_own "${args[@]}" -switchlet-commands || vlab::die "${SL_SW}: the switchlet did not reconnect after the claim"
out="$(claim --yes --wait 120s)" || fail "the repeated claim: ${out}"
[[ "${out}" == *"already owned"* ]] || fail "the repeated claim after a restart: ${out}"

# 3. The port leaves the claimed VLAN only.
cdb "HSET 'VLAN_MEMBER|Vlan${CLAIMED}|${foreign}' tagging_mode tagged" >/dev/null
{
  vlan "${CLAIMED}" "$(member "${stays}" untagged)"
  vlan "${KEPT}" ""
} | kubectl apply -f - >/dev/null
removed() { gone "VLAN_MEMBER|Vlan${CLAIMED}|${drops}" && ready; }
reach "${SL_SW}: ${drops} left Vlan${CLAIMED}" removed
[[ "$(mode "${KEPT}" "${drops}")" == tagged ]] || fail "${drops} left Vlan${KEPT}, which was not claimed"
[[ "$(mode "${CLAIMED}" "${stays}")" == untagged ]] || fail "${stays} left Vlan${CLAIMED}"
[[ "$(mode "${CLAIMED}" "${foreign}")" == tagged ]] || fail "${foreign}, added by hand after the claim, left Vlan${CLAIMED}"
cdb "DEL 'VLAN_MEMBER|Vlan${CLAIMED}|${foreign}'" >/dev/null
# Until SONiC took it out, the delete of the VLAN is blocked.
foreign_left() { [[ "$(vlab::ssh "${SL_IP}" "sonic-db-cli APPL_DB EXISTS 'VLAN_MEMBER_TABLE:Vlan${CLAIMED}:${foreign}'" </dev/null | tr -d '\r')" == 0 ]]; }
vlab::wait_for 60 3 "${foreign} to leave Vlan${CLAIMED} in APPL_DB" foreign_left || fail "${foreign} did not leave Vlan${CLAIMED} in APPL_DB"

# 4. The claimed VLAN goes with its SwitchVLAN, the other one stays.
kubectl delete switchvlan "${P}-${CLAIMED}" "${P}-${KEPT}" --timeout=120s >/dev/null
reach "${SL_SW}: both SwitchVLANs are deleted" dropped
gone "VLAN|Vlan${CLAIMED}" && gone "VLAN_MEMBER|Vlan${CLAIMED}|${stays}" || fail "the claimed Vlan${CLAIMED} is still there"
exists "VLAN|Vlan${KEPT}" && [[ "$(mode "${KEPT}" "${drops}")" == tagged ]] || fail "Vlan${KEPT}, which was not claimed, is gone or lost ${drops}"
[[ "$(saved_vlan "${CLAIMED}")" == no && "$(saved_vlan "${KEPT}")" == yes ]] ||
  fail "config_db.json: Vlan${CLAIMED} $(saved_vlan "${CLAIMED}"), Vlan${KEPT} $(saved_vlan "${KEPT}")"

vlab::log "PASS: ${SL_SW}: a claimed VLAN and its members are removed through Kubernetes, one that was only adopted stays, and a member nobody declared is neither claimed nor removed"
