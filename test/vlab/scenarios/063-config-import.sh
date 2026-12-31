#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: kubectl sonic import brings a switch that is configured by hand
# under the operator without changing its configuration (#353).
#
# On the switchlet leaf from 050 (enrolled first if it is not):
#
# 1. A VRF, a VLAN with a port and a port channel, a loopback, a VLAN
#    interface, a static route, an NTP server and a syslog server are
#    configured on the switch with SONiC's own tools, next to what the lab has.
# 2. kubectl sonic import prints manifests for it. Neither the switch nor the
#    cluster changes. The syslog server, for which there is no kind, is listed
#    on standard error with its table, key and field.
# 3. The output is applied as it is: every object observes. The SwitchConfig
#    names them as observed and otherwise declares what it did before; once it
#    is applied, the running and the saved configuration are unchanged.
# 4. Every object is set to Manage. All of them become Ready, no generation
#    fails, and neither the running nor the saved configuration changes.
# 5. A second import prints nothing and names the objects.
#
# A SwitchManagement stays in Observe: the scenario must not risk the lab's own
# access to the switch.
#
# At the end, also on failure, the objects are deleted, the configuration is
# removed by hand, the lab's addresses are put back, and the switchlet runs as
# its ZTP script installed it. What cannot be cleaned up is named in LEFT ON
# lines of scenarios/config-import-cleanup.log in the artifacts, and the
# scenario exits VLAB_UNCLEAN_CODE.
# vlab-scenario-kill-after: 1200

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"
# shellcheck source=test/vlab/hostconfig.sh
source "${VLAB_DIR}/hostconfig.sh"

VLAN=763
VRF="Vrf063"
LAG="PortChannel763"
LOOPBACK="Loopback763"
ROUTE="203.0.113.0/24"
NTP_SERVER="192.0.2.127"
SYSLOG_SERVER="192.0.2.128"

vlab::require go
sl::require
sl::pick
# The helpers of hostconfig.sh use it.
ip="${SL_IP}"
sl::ensure_switchlet

plugin="${VLAB_WORK_DIR}/kubectl-sonic"
vlab::log "building kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)
sonic() {
  "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" "$@"
}

cdb() { sl::cdb "${SL_IP}" "$1"; }
sc() { sl::sc_field "${SL_SW}" "$1"; }
gone() { [[ "$(cdb "EXISTS '$1'")" == 0 ]]; }
settled() { # the newest generation is applied
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" ]]
}
by_hand() { vlab::ssh "${SL_IP}" "sudo $*" </dev/null >&2; }

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/config-import-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
work="$(mktemp -d)"
changed=0
applied=0
restarted=0
profile_installed=0
unclean=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $*"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$*" >>"${REPORT}"
}
dump() {
  # Conditions only: the objects say enough about what is wrong.
  kubectl get -f "${work}/import.yaml" -o json 2>/dev/null |
    jq -r '.items[] | "\(.kind) \(.metadata.name): \([(.status.conditions, .status.portConfiguration.conditions)[]? | "\(.type)=\(.status) \(.reason): \(.message)"] | join("; "))"' >&2 || true
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o jsonpath='{.status}' >&2 || true
  sl::switchlet_log "" | tail -n 60 >&2 || true
}
fail() {
  dump
  vlab::die "$*"
}

# The objects that the scenario created. A SwitchInterface belongs to the
# manager and is only put back.
imported() { jq -r '.items[]? // . | select(.kind != "SwitchInterface") | "\(.kind | ascii_downcase)/\(.metadata.name)"' "${work}/import.json"; }
interfaces() { jq -r '.items[]? // . | select(.kind == "SwitchInterface") | .metadata.name' "${work}/import.json"; }
nothing_configured() {
  settled && [[ "$(kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o json |
    jq '[.spec | .ports, .vlans, .vrfs, .portChannels, .l3Interfaces, .staticRoutes, .system.ntp | length] | add')" == 0 ]]
}
remove_by_hand() {
  local key
  for key in "STATIC_ROUTE|default|${ROUTE}" "SYSLOG_SERVER|${SYSLOG_SERVER}" "NTP_SERVER|${NTP_SERVER}" \
    "VLAN_INTERFACE|Vlan${VLAN}|198.51.100.1/24" "VLAN_INTERFACE|Vlan${VLAN}" \
    "LOOPBACK_INTERFACE|${LOOPBACK}|192.0.2.63/32" "LOOPBACK_INTERFACE|${LOOPBACK}|2001:db8:63::1/128" "LOOPBACK_INTERFACE|${LOOPBACK}" \
    "VLAN_MEMBER|Vlan${VLAN}|${port}" "VLAN_MEMBER|Vlan${VLAN}|${LAG}" "VLAN|Vlan${VLAN}" \
    "PORTCHANNEL_MEMBER|${LAG}|${lag_port}" "PORTCHANNEL|${LAG}" "VRF|${VRF}"; do
    cdb "DEL '${key}'" </dev/null >/dev/null
    sleep 1
  done
  by_hand systemctl restart chrony.service
}
cleanup() {
  local rc=$? key name manual objects
  trap '' TERM INT HUP PIPE
  set +e
  if ((applied)); then
    mapfile -t objects < <(imported)
    ((${#objects[@]} == 0)) || kubectl delete "${objects[@]}" --ignore-not-found --wait=false >/dev/null 2>&1
    while read -r name; do
      kubectl patch switchinterface "${name}" --type merge -p '{"spec":{"managementPolicy":"Observe","speed":null,"mtu":null,"fec":null}}' </dev/null >/dev/null 2>&1
    done < <(interfaces)
  fi
  manual="delete the objects of ${SL_SW} that are named ${SL_SW}-*, set its SwitchInterfaces to Observe, wait until the generation is applied"
  if ! vlab::wait_for 420 5 "${SL_SW}: an applied generation without the imported objects" nothing_configured; then
    dump
    left "imported objects in its SwitchConfig. Manual step: ${manual}"
  elif ((changed)); then
    remove_by_hand 2>/dev/null
    while read -r key; do
      cdb "HSET '${key}' NULL NULL" </dev/null >/dev/null
    done <"${work}/interfaces"
    for key in "VLAN|Vlan${VLAN}" "PORTCHANNEL|${LAG}" "VRF|${VRF}" "NTP_SERVER|${NTP_SERVER}"; do
      gone "${key}" || left "${key}. Manual step: remove it from CONFIG_DB and save"
    done
    vlab::sync_saved_config "${SL_IP}" || left "the running configuration is not saved. Manual step: once no transaction is in flight, 'sudo config save -y'"
  fi
  if ((restarted)); then
    sl::restore_switchlet ||
      left "a switchlet with the flags of this scenario, or none that is connected. Manual step on the switch: sudo rm -rf ${SL_DROPIN_DIR}; sudo systemctl daemon-reload; sudo systemctl restart ${SL_UNIT}"
  fi
  if ((profile_installed)); then
    by_hand rm -f /etc/sonic/sonic-operator-host-profile.json ||
      left "the host profile. Manual step: sudo rm /etc/sonic/sonic-operator-host-profile.json"
  fi
  rm -rf "${work}"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}

nothing_configured || vlab::die "${SL_SW}: its SwitchConfig is not applied or not empty before the scenario"
for key in "VLAN|Vlan${VLAN}" "VRF|${VRF}" "PORTCHANNEL|${LAG}" "NTP_SERVER|${NTP_SERVER}"; do
  gone "${key}" || vlab::die "${SL_SW}: ${key} exists before the scenario"
done
# The last ports have no lab link. The lab's addresses on them make them routed
# ports, which cannot be members.
mapfile -t ports < <(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -2)
((${#ports[@]} == 2)) || vlab::die "${SL_SW}: fewer than two front-panel ports"
port="${ports[0]}" lag_port="${ports[1]}"
for p in "${ports[@]}"; do
  cdb "KEYS 'INTERFACE|${p}'"
  cdb "KEYS 'INTERFACE|${p}|*'"
done | sed '/^$/d' >"${work}/interfaces"
while read -r key; do
  fields="$(cdb "HGETALL '${key}'" </dev/null)"
  [[ "${fields}" == *NULL* ]] || vlab::skip "${SL_SW}: ${key} has fields the scenario cannot restore: ${fields}"
done <"${work}/interfaces"
mapfile -t args < <(sl::switchlet_args)
mapfile -t args < <(sl::ceiling_args +host "${args[@]}")
((${#args[@]} > 1)) || vlab::die "${SL_SW}: the switchlet has no write ceiling to add host to"
trap cleanup EXIT

# Without --switchlet-commands the plugin says what is missing.
if out="$(sonic import "${SL_SW}" 2>&1)"; then
  vlab::die "${SL_SW}: the import ran on a switchlet without -switchlet-commands"
fi
[[ "${out}" == *"--switchlet-commands"* ]] || vlab::die "${SL_SW}: the refusal does not name --switchlet-commands: ${out}"

case "$(install_profile)" in
installed) profile_installed=1 ;;
present) vlab::log "${SL_SW}: keeps its own host profile" ;;
*) vlab::die "${SL_SW}: cannot install the host profile" ;;
esac
restarted=1
sl::run_own "${args[@]}" -switchlet-commands || fail "${SL_SW}: the switchlet did not reconnect"

# 1. The configuration by hand.
changed=1
while read -r key; do
  cdb "DEL '${key}'" </dev/null >/dev/null
done < <(sort -r "${work}/interfaces")
by_hand config vrf add "${VRF}"
by_hand config portchannel add "${LAG}" --min-links 1 --fast-rate false
by_hand config portchannel member add "${LAG}" "${lag_port}"
by_hand config vlan add "${VLAN}"
by_hand config vlan member add -u "${VLAN}" "${port}"
by_hand config vlan member add "${VLAN}" "${LAG}"
by_hand config interface ip add "Vlan${VLAN}" 198.51.100.1/24
by_hand config loopback add "${LOOPBACK}"
by_hand config interface ip add "${LOOPBACK}" 192.0.2.63/32
by_hand config interface ip add "${LOOPBACK}" 2001:db8:63::1/128
# "config route add" stores the distance 0, which the operator cannot express.
cdb "HSET 'STATIC_ROUTE|default|${ROUTE}' nexthop 198.51.100.2 ifname '' distance 1" >/dev/null
cdb "HSET 'NTP_SERVER|${NTP_SERVER}' NULL NULL" >/dev/null
# A SwitchSystem has no field for the VRF of a syslog server.
cdb "HSET 'SYSLOG_SERVER|${SYSLOG_SERVER}' severity info vrf default" >/dev/null
by_hand systemctl restart chrony.service
vlab::sync_saved_config "${SL_IP}"
sleep 10 # SONiC finishes what the tools started

keep_running_config
saved="$(vlab::keep_saved_config "${SL_IP}")"
[[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
# What the SwitchConfig declares: the spec without the list of what it observes,
# and without a VLAN that is on that list and has nothing but its owner's UID.
# The compiler names the owner of a VLAN in Observe, so that the switch can tell
# whose members it added; the switchlet writes no such VLAN.
declared() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o json | jq -S '.spec
    | ([.ownership.observed[]? | select(.table == "VLAN") | .keys[]?]) as $observed
    | if .vlans then .vlans |= map(select((keys == ["id", "ownerID"] and ("Vlan\(.id)" | IN($observed[]))) | not)) else . end
    | if .vlans == [] then del(.vlans) else . end
    | del(.ownership)'
}
declared >"${work}/declared-before"
[[ -s "${work}/declared-before" ]] || vlab::die "${SL_SW}: cannot read its SwitchConfig"
count() { # objects of the switch, by kind
  kubectl api-resources --api-group=sonic.k8c.io --namespaced=false -o name | sort | while read -r r; do
    printf '%s %s\n' "${r}" "$(kubectl get "${r}" -o json </dev/null | jq --arg sw "${SL_SW}" '[.items[] | select(.spec.switchRef.name? == $sw) | [.metadata.name, .metadata.generation]] | sort' | sha256sum)"
  done
}
count >"${work}/count-before"

# 2. The import.
sonic import "${SL_SW}" >"${work}/import.yaml" 2>"${work}/import.err" || {
  cat "${work}/import.err" >&2
  fail "${SL_SW}: kubectl sonic import failed"
}
vlab::log "kubectl sonic import ${SL_SW}:"
sed 's/^/  /' "${work}/import.err" >&2
count >"${work}/count-after"
diff "${work}/count-before" "${work}/count-after" >&2 || vlab::die "the import changed objects of the cluster"
check_running_config || vlab::die "${SL_SW}: the import changed the running configuration"
vlab::check_saved_config "${SL_IP}" "${saved}" || vlab::die "${SL_SW}: the import changed the saved configuration"
grep -F -A1 "SYSLOG_SERVER|${SYSLOG_SERVER}: severity" "${work}/import.err" | grep -qF "no SwitchSystem (syslog)" ||
  vlab::die "the syslog server is not listed"
! grep -q "manage-admin-state\|managementPolicy: Manage" "${work}/import.yaml" || vlab::die "the output manages something"
kubectl create --dry-run=client -o json -f "${work}/import.yaml" | jq -s . >"${work}/raw.json"
jq '{items: [.[] | if .items then .items[] else . end]}' "${work}/raw.json" >"${work}/import.json"
total="$(jq '.items | length' "${work}/import.json")"
expect() { # KIND JQ-CONDITION-ON-SPEC
  jq -e --arg kind "$1" "[.items[] | select(.kind == \$kind) | .spec | select($2)] | length == 1" "${work}/import.json" >/dev/null ||
    vlab::die "the output has no $1 with $2: $(jq -c --arg kind "$1" '[.items[] | select(.kind == $kind) | .spec]' "${work}/import.json")"
}
expect SwitchVRF ".name == \"${VRF}\""
expect SwitchPortChannel ".name == \"${LAG}\" and .members == [\"${lag_port}\"]"
expect SwitchVLAN ".vlanID == ${VLAN} and (.members | length) == 2"
expect SwitchL3Interface ".name == \"Vlan${VLAN}\""
expect SwitchL3Interface ".name == \"${LOOPBACK}\" and (.addresses | length) == 2"
expect SwitchSystem ".ntp.servers | index(\"${NTP_SERVER}\")"
vlab::log "SwitchSystem: $(jq -c '.items[] | select(.kind == "SwitchSystem") | .spec' "${work}/import.json")"
if ((profile_installed)); then
  # This profile does not cover SNMP: the switch would refuse it, and roll back
  # the generation with everything else.
  expect SwitchSystem "has(\"snmp\") | not"
  [[ "$(cdb "KEYS 'SNMP*'")" != *SNMP* ]] || grep -qF "the switch would refuse it: its host profile" "${work}/import.err" ||
    vlab::die "SNMP, which the host profile does not cover, is not listed with that reason"
fi
((total == $(grep -c '^kind: ' "${work}/import.yaml"))) || vlab::die "the output was not read as a whole"
vlab::log "$(jq -r '[.items[].kind] | group_by(.) | map("\(length) \(.[0])") | join(", ")' "${work}/import.json")"

# 3. Applied as it is, it configures nothing.
applied=1
kubectl apply -f "${work}/import.yaml" >/dev/null 2>"${work}/apply.err" || {
  cat "${work}/apply.err" >&2
  fail "kubectl apply refused the output"
}
not_observed() {
  kubectl get -f "${work}/import.yaml" -o json | jq -r '.items[] | .metadata.generation as $g
    | select([.status.conditions[]? | select(.type == "Compiled" and .status == "True" and .reason == "Observed" and .observedGeneration == $g)] | length == 0)
    | "\(.kind) \(.metadata.name)"'
}
all_observed() { local n && n="$(not_observed)" && [[ -z "${n}" ]] && settled; }
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${total} imported objects to be observed by an applied generation" all_observed ||
  fail "not observed: $(not_observed | paste -sd, -)"
declared >"${work}/declared-observed"
diff "${work}/declared-before" "${work}/declared-observed" >&2 || fail "${SL_SW}: objects in Observe changed what its SwitchConfig declares"
check_running_config || fail "${SL_SW}: applying the output changed the running configuration"
vlab::check_saved_config "${SL_IP}" "${saved}" || fail "${SL_SW}: applying the output changed the saved configuration"

# 4. Everything is managed.
failed_before="$(sc '{.status.failedGeneration}')"
jq -r '.items[] | select(.kind != "SwitchManagement") | "\(.kind | ascii_downcase) \(.metadata.name)"' "${work}/import.json" >"${work}/managed"
while read -r kind name; do
  kubectl patch "${kind}" "${name}" --type merge -p '{"spec":{"managementPolicy":"Manage"}}' </dev/null >/dev/null
done <"${work}/managed"
not_ready() { # a SwitchInterface has Ready in status.portConfiguration
  kubectl get -f "${work}/import.yaml" -o json | jq -r '.items[] | select(.kind != "SwitchManagement") | .metadata.generation as $g
    | select([(if .kind == "SwitchInterface" then .status.portConfiguration else .status end).conditions[]? | select(.type == "Ready" and .status == "True" and .observedGeneration == $g)] | length == 0)
    | "\(.kind) \(.metadata.name)"'
}
all_ready() { settled && local n && n="$(not_ready)" && [[ -z "${n}" ]]; }
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "$(wc -l <"${work}/managed") imported objects to be Ready" all_ready ||
  fail "not Ready: $(not_ready | paste -sd, -)"
[[ "$(sc '{.status.failedGeneration}')" == "${failed_before}" ]] || fail "a generation was rolled back"
check_running_config || fail "${SL_SW}: managing the imported objects changed the running configuration"
vlab::check_saved_config "${SL_IP}" "${saved}" || fail "${SL_SW}: managing the imported objects changed the saved configuration"

# 5. What is managed is not printed again.
again="$(sonic import "${SL_SW}" 2>"${work}/again.err")" || fail "${SL_SW}: the second import failed: $(cat "${work}/again.err")"
[[ -z "${again}" ]] || fail "the second import printed: ${again}"
named="$(grep -c '(managementPolicy ' "${work}/again.err")"
((named == total)) || fail "the second import names ${named} objects, want ${total}"
same="$(grep -c '^    no difference$' "${work}/again.err" || true)"
((same == total)) || fail "the second import finds a difference: $(cat "${work}/again.err")"

vlab::log "PASS: ${SL_SW}: ${total} objects imported and managed without a change of its configuration"
