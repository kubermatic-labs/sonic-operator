#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: VLANs through the SwitchConfig delivery.
#
# A SwitchVLAN with reconcilePolicy Owned adopts a VLAN that already has a
# member, adds a member of its own, drops it again, and leaves the foreign
# member alone. The dropped port then becomes the untagged member of another
# VLAN. With vlanmgrd halted, a removal never takes effect: the generation is
# rolled back, reported in status.failedGeneration and not saved. The port
# then moves back, untagged, by one change to both SwitchVLANs: the removal
# takes effect before the addition and no generation is latched. Deleting a
# SwitchVLAN with deletionPolicy Orphan keeps its VLAN; with Delete (#138) the
# members the operator added go, and the VLAN too when the operator created it
# and nothing else is left in it.
#
# At the end, also when the scenario fails, the SwitchVLANs are deleted. Once
# the manager delivered a generation without their VLANs and the agent applied
# it, the scenario's VLANs are removed by hand, the lab's addresses are put
# back and the configuration is saved. The VLANs and routed ports in CONFIG_DB
# and config_db.json, and the agent's VLAN records (network journal and
# ownership record), must then be those from before the scenario: a VLAN
# record left behind makes 050 to 070 fail, because the switchlet refuses a
# switch that holds push-delivered records. If the generation is not applied,
# nothing is removed by hand. Whatever is left is named with the manual step
# in LEFT ON lines of scenarios/vlan-delivery-cleanup.log in the artifacts, and
# the scenario exits VLAB_UNCLEAN_CODE, so run.sh starts no further scenario.
#
# The cleanup can take about 15 minutes at most: deleting the SwitchVLANs
# 120 s, the generation 300 s, APPL_DB 60 s, a transaction in flight before
# the save 180 s, the comparison 60 s, and the commands themselves.
# vlab-scenario-kill-after: 1200
#
# Needs what 040-brownfield-adoption needs.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

SC_NAMESPACE="sonic-switches"
P="vlab-042"
V1=742
V2=743
V3=744

grep -q -- '--switchconfig-ownership' <<<"${VLAB_MANAGER_ARGS}" ||
  vlab::skip "needs VLAB_MANAGER_ARGS with --enable-switchconfig-compiler --deliver-switchconfig --switchconfig-ownership --observe-only=false --allow-network-config"

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
sw="${switches[0]}"
for s in "${switches[@]}"; do
  if [[ "${s}" == *leaf* ]]; then
    sw="${s}"
    break
  fi
done
ip="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.host}')"
[[ -n "${ip}" ]] || vlab::die "${sw}: no management host"
agent_args="$(vlab::ssh "${ip}" "docker inspect -f '{{.Args}}' ${VLAB_AGENT_CONTAINER}")"
grep -q -- '-switchconfig-transactions' <<<"${agent_args}" && grep -q -- '-switchconfig-ownership-file' <<<"${agent_args}" ||
  vlab::skip "the agent on ${sw} runs without -switchconfig-transactions and -switchconfig-ownership-file (set AGENT_ARGS for redeploy_agent.sh)"

cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
configured() { [[ "$(cdb HGET "'VLAN_MEMBER|Vlan$1|$2'" tagging_mode)" == "$3" ]]; }
absent() { [[ "$(cdb EXISTS "'VLAN_MEMBER|Vlan$1|$2'")" == "0" ]]; }
in_effect() { [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB EXISTS 'VLAN_MEMBER_TABLE:Vlan$1:$2'" | tr -d '\r')" == "1" ]]; }
saved() { # VLAN PORT: the membership is in config_db.json
  vlab::ssh "${ip}" "sudo python3 -c 'import json, sys; sys.exit(0 if \"Vlan$1|$2\" in json.load(open(\"/etc/sonic/config_db.json\")).get(\"VLAN_MEMBER\", {}) else 1)'"
}
sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true; }
applied_after() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$1" && "$(sc_field '{.status.appliedGeneration}')" == "${g}" ]]
}
wait_applied() { # GEN WHAT
  if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "$2" applied_after "$1"; then
    kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
    kubectl get switchvlan "${P}-1" "${P}-2" -o yaml >&2 || true
    vlab::die "$2: not applied"
  fi
  vlab::log "$2: generation $(sc_field '{.metadata.generation}') applied"
}
vlan() { # NAME ID MEMBERS (a JSON list body) [DELETION POLICY]
  kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: ${P}-$1
spec:
  switchRef:
    name: ${sw}
  vlanID: $2
  managementPolicy: Manage
  reconcilePolicy: Owned
  deletionPolicy: ${4:-Orphan}
  members: [$3]
EOF
}
member() { printf '{"interfaceName": "%s", "taggingMode": "%s"}' "$1" "$2"; }
ready() { [[ "$(kubectl get switchvlan "${P}-$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" == "True" ]]; }

# agent_path FLAG prints the path the agent's flag -FLAG has, or nothing.
agent_path() { sed -n "s#.*-$1[ =]\(/[A-Za-z0-9._/-]*\).*#\1#p" <<<"${agent_args}"; }
journal_dir="$(agent_path network-journal-dir)"
ownership_file="$(agent_path switchconfig-ownership-file)"
[[ -n "${journal_dir}" && -n "${ownership_file}" ]] ||
  vlab::skip "the agent on ${sw} runs without -network-journal-dir (set AGENT_ARGS for redeploy_agent.sh)"

# ---- cleanup -------------------------------------------------------------

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/vlan-delivery-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
seeded=0
# switch_state PART prints, one per line, what the scenario may change:
#   running  the VLANs, their members and the routed ports of CONFIG_DB
#   saved    the same of config_db.json
#   records  the VLANs the agent has on record: the network journal's VLAN
#            records and the ownership record's VLAN claims
# It fails if they cannot be read.
switch_state() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$1" "${journal_dir}" "${ownership_file}")" <<'EOF' | tr -d '\r'
import json, os, subprocess, sys
part, journal_dir, ownership = sys.argv[1:4]
def load(path):
    if not os.path.exists(path):
        return {}
    with open(path) as f:
        return json.load(f)
if part == "records":
    for key, r in sorted(load(os.path.join(journal_dir, "network.json")).get("records", {}).items()):
        if key.startswith("VLAN|"):
            print("network journal record", key, "owner", r.get("owner_id"), "pending" if r.get("pending") else "")
    for claim in sorted(load(ownership).get("claims", [])):
        if claim.startswith("VLAN/"):
            print("ownership claim", claim)
    sys.exit(0)
if part == "saved":
    with open("/etc/sonic/config_db.json") as f:
        db = json.load(f)
else:
    db = json.loads(subprocess.run(["sonic-cfggen", "-d", "--print-data"], stdout=subprocess.PIPE, check=True).stdout)
for table in ("INTERFACE", "VLAN", "VLAN_INTERFACE", "VLAN_MEMBER"):
    for key, row in sorted(db.get(table, {}).items()):
        print("%s|%s" % (table, key), json.dumps(row, sort_keys=True))
EOF
}
creport() {
  vlab::log "cleanup: $*" 2>/dev/null
  printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*" >>"${REPORT}" 2>/dev/null
}
unclean=""
left() { # MESSAGE: what is left on the switch, and the manual step
  unclean=yes
  creport "LEFT ON ${sw}: $*"
}
# released succeeds once the SwitchVLANs are gone and the SwitchConfig, which
# no longer declares their VLANs, is applied: the agent then holds no record
# of them. A kubectl that fails is not taken for "gone".
released() {
  local names sc
  names="$(kubectl get switchvlan "${P}-1" "${P}-2" "${P}-3" --ignore-not-found -o name 2>/dev/null)" && [[ -z "${names}" ]] || return 1
  sc="$(kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" --ignore-not-found -o json 2>/dev/null)" || return 1
  [[ -n "${sc}" ]] || return 0
  jq -e --argjson ids "[${V1}, ${V2}, ${V3}]" \
    '([.spec.vlans[]?.id] - ([.spec.vlans[]?.id] - $ids) == []) and .status.appliedGeneration == .metadata.generation' <<<"${sc}" >/dev/null
}
members_left() { # succeeds once no port of the scenario is a member in APPL_DB
  local v p
  for v in "${V1}" "${V2}" "${V3}"; do
    for p in "${ports[@]}"; do
      [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB EXISTS 'VLAN_MEMBER_TABLE:Vlan${v}:${p}'" | tr -d '\r')" == 0 ]] || return 1
    done
  done
}
# unchanged PART BEFORE succeeds if PART of the switch's state is what the
# file BEFORE holds. What differs is in ${changed}.
unchanged() {
  local now
  changed="it cannot be read"
  now="$(switch_state "$1" 2>/dev/null)" || return 1
  changed="$(diff "${work}/$2" <(printf '%s' "${now:+${now}$'\n'}") | sed -n 's/^< /missing or changed: /p; s/^> /new or changed: /p' | head -n 20 | paste -sd';')"
  [[ -z "${changed}" ]]
}
cleanup() {
  local rc=$? v p key members=()
  set +e
  # A further signal does not cut the cleanup short; run.sh kills it after
  # the grace of the header line.
  trap '' TERM INT HUP PIPE
  if ((seeded == 0)); then
    rm -rf "${work}"
    exit "${rc}"
  fi
  creport "started (scenario exit ${rc})"
  # The scenario halts vlanmgrd in step 4.
  if [[ "$(vlab::ssh "${ip}" "sudo pkill -CONT -x vlanmgrd; sleep 1; ps -C vlanmgrd -o stat= || echo none" | tr -d '\r')" =~ ^[^Tn] ]]; then
    creport "vlanmgrd: runs"
  else
    left "vlanmgrd does not run or is still halted. Manual step: sudo pkill -CONT -x vlanmgrd, and check that it runs"
  fi
  creport "deleting the SwitchVLANs ${P}-1 to ${P}-3: started"
  kubectl delete switchvlan "${P}-1" "${P}-2" "${P}-3" --ignore-not-found --timeout=120s >/dev/null
  # The compiler may still write a last generation from what it saw before
  # the delete.
  sleep 20
  local rows="VLAN and VLAN_MEMBER rows of Vlan${V1}, Vlan${V2} and Vlan${V3}"
  local by_hand
  by_hand="on the switch, remove the VLAN_MEMBER rows and then the VLAN rows of Vlan${V1}, Vlan${V2} and Vlan${V3} from CONFIG_DB (sonic-db-cli CONFIG_DB DEL), put back the routed ports with 'sonic-db-cli CONFIG_DB HSET KEY NULL NULL' for each of: $(paste -sd' ' "${work}/interfaces"); then, with no \"entry\" in the transaction journal, 'sudo config save -y'"
  if vlab::wait_for 300 5 "a generation without the scenario's VLANs applied" released; then
    creport "deleting the SwitchVLANs: done, the generation without their VLANs is applied"
    creport "removing the scenario's VLANs by hand: started"
    for v in "${V1}" "${V2}" "${V3}"; do
      for p in "${ports[@]}"; do members+=("'VLAN_MEMBER|Vlan${v}|${p}'"); done
    done
    cdb DEL "${members[@]}" >/dev/null
    if vlab::wait_for 60 2 "the ports to leave the scenario's VLANs in APPL_DB" members_left; then
      cdb DEL "'VLAN|Vlan${V1}'" "'VLAN|Vlan${V2}'" "'VLAN|Vlan${V3}'" >/dev/null
      sleep 5
      # The routed-port configuration of the lab that the scenario took away.
      while read -r key; do
        cdb HSET "'${key}'" NULL NULL </dev/null >/dev/null
      done <"${work}/interfaces"
      creport "removing the scenario's VLANs by hand: done"
      if vlab::sync_saved_config "${ip}"; then
        creport "saving the configuration: done"
      else
        left "the running configuration is not saved (reason in the scenario's log); config_db.json may hold the scenario's VLANs. Manual step: once the transaction journal has no \"entry\", 'sudo config save -y'"
      fi
    else
      left "ports of the scenario stay in its VLANs in APPL_DB, so the ${rows} are not all removed and the routed ports are not put back. Manual step: check vlanmgrd and orchagent, then ${by_hand}"
    fi
  else
    kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2
    left "no generation without the scenario's VLANs was applied (SwitchConfig generation $(sc_field '{.metadata.generation}'), applied $(sc_field '{.status.appliedGeneration}'), failed $(sc_field '{.status.failedGeneration}'); SwitchVLANs left: $(kubectl get switchvlan "${P}-1" "${P}-2" "${P}-3" --ignore-not-found -o name 2>&1 | paste -sd' ')), so the agent may still hold them and nothing was removed by hand. Manual step: find out why from the SwitchConfig's status and the agent's log, delete the SwitchVLANs and wait until the generation is applied; then ${by_hand}"
  fi
  # The switch is as before the scenario.
  if vlab::wait_for 60 5 "the VLAN records from before the scenario" unchanged records records; then
    creport "the agent's VLAN records: as before the scenario"
  else
    left "the agent's VLAN records in ${journal_dir}/network.json or ${ownership_file} are not those from before the scenario (${changed}); the switchlet scenarios refuse such a switch. Manual step: do not edit the files; make the manager deliver a generation without these VLANs, or bring the lab up again"
  fi
  if unchanged running running; then
    creport "VLANs and routed ports in CONFIG_DB: as before the scenario"
  else
    left "CONFIG_DB is not as before the scenario (${changed}). Manual step: ${by_hand}"
  fi
  if unchanged saved running; then
    creport "VLANs and routed ports in config_db.json: as before the scenario"
  else
    left "config_db.json is not as before the scenario (${changed}). Manual step: once CONFIG_DB is right and no transaction is in flight, 'sudo config save -y'"
  fi
  rm -rf "${work}"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  creport "finished (exit ${rc})"
  exit "${rc}"
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null

# The last three front-panel ports have no lab link. The lab's addresses on
# them make them routed ports, which cannot be VLAN members.
mapfile -t ports < <(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -3)
((${#ports[@]} == 3)) || vlab::die "${sw}: fewer than three front-panel ports"
foreign="${ports[0]}" a="${ports[1]}" b="${ports[2]}"
for v in "${V1}" "${V2}" "${V3}"; do
  [[ "$(cdb EXISTS "'VLAN|Vlan${v}'")" == "0" ]] || vlab::die "${sw}: Vlan${v} exists before the scenario"
done
for p in "${ports[@]}"; do
  cdb KEYS "'INTERFACE|${p}'"
  cdb KEYS "'INTERFACE|${p}|*'"
done | sed '/^$/d' >"${work}/interfaces"
while read -r key; do
  fields="$(cdb HGETALL "'${key}'" </dev/null)"
  [[ "${fields}" == *NULL* ]] || vlab::skip "${sw}: ${key} has fields the scenario cannot restore: ${fields}"
done <"${work}/interfaces"
# What the cleanup compares with.
switch_state running >"${work}/running" && switch_state records >"${work}/records" ||
  vlab::die "${sw}: cannot read its VLANs, routed ports and the agent's VLAN records"
seeded=1
# Addresses first, then the interfaces.
while read -r key; do
  cdb DEL "'${key}'" </dev/null >/dev/null
done < <(sort -r "${work}/interfaces")
cdb HSET "'VLAN|Vlan${V1}'" vlanid "${V1}" >/dev/null
cdb HSET "'VLAN_MEMBER|Vlan${V1}|${foreign}'" tagging_mode tagged >/dev/null
vlab::wait_for 60 2 "the foreign member in APPL_DB" in_effect "${V1}" "${foreign}" || vlab::die "${sw}: Vlan${V1} does not take effect"
vlab::sync_saved_config "${ip}"
vlab::log "${sw} (${ip}): Vlan${V1} with the foreign member ${foreign}; ports ${a} and ${b} are free"

# 1. Adopt the VLAN and add a member.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${a}" untagged)"
wait_applied "${generation}" "adopt Vlan${V1}, add ${a} untagged"
configured "${V1}" "${a}" untagged && in_effect "${V1}" "${a}" || vlab::die "${a} is not in Vlan${V1}"
saved "${V1}" "${a}" || vlab::die "${a} in Vlan${V1} is not saved"
configured "${V1}" "${foreign}" tagged || vlab::die "the foreign member ${foreign} changed"
vlab::wait_for 120 5 "SwitchVLAN Ready" ready 1 || vlab::die "${P}-1 is not Ready"

# 2. Replace the member: the operator's own goes, the foreign one stays.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${b}" tagged)"
wait_applied "${generation}" "replace ${a} by ${b} in Vlan${V1}"
absent "${V1}" "${a}" && ! in_effect "${V1}" "${a}" || vlab::die "${a} is still in Vlan${V1}"
! saved "${V1}" "${a}" || vlab::die "${a} is still in Vlan${V1} in the saved configuration"
configured "${V1}" "${b}" tagged && in_effect "${V1}" "${b}" || vlab::die "${b} is not in Vlan${V1}"
configured "${V1}" "${foreign}" tagged && in_effect "${V1}" "${foreign}" || vlab::die "the foreign member ${foreign} was removed"

# 3. The freed port becomes the untagged member of another VLAN.
generation="$(sc_field '{.metadata.generation}')"
vlan 2 "${V2}" "$(member "${a}" untagged)"
wait_applied "${generation}" "create Vlan${V2} with ${a} untagged"
configured "${V2}" "${a}" untagged && in_effect "${V2}" "${a}" || vlab::die "${a} is not in Vlan${V2}"

# 4. A removal that does not take effect is rolled back.
saved_before="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved_before}" ]] || vlab::die "${sw}: cannot read the saved configuration"
vlab::ssh "${ip}" "sudo pkill -STOP -x vlanmgrd" || vlab::die "${sw}: cannot halt vlanmgrd"
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" ""
failed() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ "${g}" != "${generation}" && "$(sc_field '{.status.failedGeneration}')" == "${g}" ]]
}
if ! vlab::wait_for 180 5 "the removal to be rolled back" failed; then
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  vlab::die "the removal without vlanmgrd was not rolled back"
fi
configured "${V1}" "${b}" tagged || vlab::die "the rollback did not restore ${b} in Vlan${V1}"
configured "${V1}" "${foreign}" tagged && configured "${V2}" "${a}" untagged || vlab::die "the rollback changed another member"
! ready 1 || vlab::die "${P}-1 is Ready although its removal was rolled back"
vlab::check_saved_config "${ip}" "${saved_before}" || vlab::die "the rolled-back generation changed the saved configuration"
vlab::ssh "${ip}" "sudo pkill -CONT -x vlanmgrd"
vlab::wait_for 60 2 "${b} in APPL_DB after the rollback" in_effect "${V1}" "${b}" || vlab::die "${b} is not in effect after the rollback"
vlab::log "the removal without vlanmgrd was rolled back: $(sc_field '{.status.conditions[?(@.type=="Configured")].message}')"

# 5. The next change goes through.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${b}" tagged)"
wait_applied "${generation}" "the next generation after the rollback"

# 6. Move the untagged port from one VLAN to the other by one change to both
# SwitchVLANs (#139). The removal takes effect before the addition, and no
# generation is latched as failed.
generation="$(sc_field '{.metadata.generation}')"
vlan 2 "${V2}" ""
vlan 1 "${V1}" "$(member "${b}" tagged), $(member "${a}" untagged)"
moved() { configured "${V1}" "${a}" untagged && absent "${V2}" "${a}" && applied_after "${generation}"; }
if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${a} to move from Vlan${V2} to Vlan${V1}" moved; then
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  kubectl get switchvlan "${P}-1" "${P}-2" -o yaml >&2 || true
  vlab::die "${a} did not move from Vlan${V2} to Vlan${V1}"
fi
latched="$(sc_field '{.status.failedGeneration}')"
((${latched:-0} <= generation)) || vlab::die "moving ${a} latched generation ${latched} as failed"
in_effect "${V1}" "${a}" && ! in_effect "${V2}" "${a}" || vlab::die "the move of ${a} is not in effect"
saved "${V1}" "${a}" && ! saved "${V2}" "${a}" || vlab::die "the move of ${a} is not saved"
vlab::log "${a} moved from Vlan${V2} to Vlan${V1} untagged; generation $(sc_field '{.metadata.generation}') applied"

# 7. Deleting the SwitchVLANs (#138). Vlan${V1} (adopted, with the foreign
# member) and Vlan${V3} (created by the operator) have deletionPolicy Delete,
# Vlan${V2} (created by the operator, now empty) keeps Orphan.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${b}" tagged), $(member "${a}" untagged)" Delete
vlan 3 "${V3}" "$(member "${b}" tagged)" Delete
wait_applied "${generation}" "Vlan${V3} with ${b} tagged, deletionPolicy Delete"
configured "${V3}" "${b}" tagged && in_effect "${V3}" "${b}" || vlab::die "${b} is not in Vlan${V3}"
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchvlan "${P}-1" "${P}-2" "${P}-3" >/dev/null
wait_applied "${generation}" "delete the SwitchVLANs"
vlan_absent() { [[ "$(cdb EXISTS "'VLAN|Vlan$1'")" == "0" ]]; }
vlan_gone() { [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB EXISTS 'VLAN_TABLE:Vlan$1'" | tr -d '\r')" == "0" ]]; }
vlan_saved() { # VLAN: the VLAN is in config_db.json
  vlab::ssh "${ip}" "sudo python3 -c 'import json, sys; sys.exit(0 if \"Vlan$1\" in json.load(open(\"/etc/sonic/config_db.json\")).get(\"VLAN\", {}) else 1)'"
}
absent "${V1}" "${a}" && absent "${V1}" "${b}" || vlab::die "the members the operator added to Vlan${V1} are still there"
configured "${V1}" "${foreign}" tagged && in_effect "${V1}" "${foreign}" || vlab::die "deleting ${P}-1 removed the foreign member ${foreign}"
! vlan_absent "${V1}" || vlab::die "deleting ${P}-1 removed Vlan${V1}, which was there before"
vlan_absent "${V3}" && absent "${V3}" "${b}" || vlab::die "deleting ${P}-3 left Vlan${V3}, which the operator created"
vlab::wait_for 60 2 "Vlan${V3} to leave APPL_DB" vlan_gone "${V3}" || vlab::die "Vlan${V3} is still in effect"
! vlan_saved "${V3}" && ! saved "${V1}" "${a}" || vlab::die "the deletes are not saved"
! vlan_absent "${V2}" || vlab::die "deleting ${P}-2 with deletionPolicy Orphan removed Vlan${V2}"
vlab::log "${sw}: owned members were added, removed and rolled back; deleting removed only what the operator added; the foreign member stayed"
