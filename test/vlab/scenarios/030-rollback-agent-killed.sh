#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: rollback with the agent killed.
#
# Apply a generation that cuts the management route, then kill the agent
# process after it applied and verified the generation and before it is
# confirmed. The independent watchdog (sonic-operator-host-recovery, a
# separate systemd timer and binary) rolls the switch back within the
# deadline without the agent. When the agent comes back, the generation is
# latched as failed and reported in status.failedGeneration.
#
# The cut is the one of 020-mgmt-route-cut-rollback. The management path is
# cut while the agent is killed, so the kill is armed on the switch itself
# before the generation is sent: a small local loop that kills the agent as
# soon as the transaction journal reaches phase Verified. With
# VLAB_DELIVERY=switchlet that is the process of the installed service, with
# Restart=no in a drop-in under /run; with push it is the agent container.
#
# Needs VLAB_DELIVERY=switchlet. With VLAB_DELIVERY=push it needs
# the agent with -switchconfig-transactions, the watchdog installed
# with test/emulation/clos/install_watchdog.sh, and the manager with
# SwitchConfig delivery and network writes:
#
#   AGENT_ARGS="-read-only=false -allow-network-config \
#     -network-journal-dir /var/lib/sonic-operator-network \
#     -switchconfig-transactions -transaction-journal-dir /var/lib/sonic-operator-txn \
#     -host-journal-dir /var/lib/sonic-operator-host-journal"
#   VLAB_MANAGER_ARGS="--observe-only=false --allow-network-config \
#     --enable-switchconfig-compiler --deliver-switchconfig"

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

# Commit-confirm deadline of the agent (-transaction-deadline). The watchdog
# acts WatchdogGrace (3s) after the deadline, on its next timer run (every
# 5s); the slack covers that, the restore and this script's polling.
: "${VLAB_TXN_DEADLINE:=60}"
: "${VLAB_TXN_SLACK:=25}"
SC_NAMESPACE="sonic-switches"
OBJECT="vlab-030-agent-killed"
NO_RESTART="/run/systemd/system/${SL_UNIT}.d"
KILL_LOG="/tmp/vlab-030-kill.log"

sl::require_delivery
sw="${SL_SW}" ip="${SL_IP}"
TXN_DIR="$(sl::flag_value transaction-journal-dir)" || true
[[ -n "${TXN_DIR}" ]] || vlab::skip "the agent on ${sw} runs without -transaction-journal-dir (set AGENT_ARGS for redeploy_agent.sh)"
[[ "$(vlab::ssh "${ip}" "systemctl is-active sonic-operator-host-recovery.timer" | tr -d '\r')" == "active" ]] ||
  vlab::skip "the rollback watchdog is not installed on ${sw} (test/emulation/clos/install_watchdog.sh)"

agent_restart() {
  if vlab::switchlet_lab; then
    vlab::ssh "${ip}" "sudo rm -rf ${NO_RESTART}; sudo systemctl daemon-reload; sudo systemctl reset-failed ${SL_UNIT} 2>/dev/null; sudo systemctl start ${SL_UNIT}" || true
    return
  fi
  vlab::ssh "${ip}" "docker update --restart unless-stopped ${VLAB_AGENT_CONTAINER} >/dev/null && docker start ${VLAB_AGENT_CONTAINER} >/dev/null" || true
}
agent_running() {
  if vlab::switchlet_lab; then
    vlab::ssh "${ip}" "systemctl show -p ActiveState --value ${SL_UNIT} | sed 's/^active\$/true/; t; s/.*/false/'" | tr -d '\r'
  else
    vlab::ssh "${ip}" "docker inspect -f '{{.State.Running}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r'
  fi
}
cleanup() {
  vlab::ssh "${ip}" "sudo pkill -f 'vlab-[0]30-kill' >/dev/null 2>&1 || true" || true
  agent_restart
  kubectl delete switchl3interface "${OBJECT}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null
# A previous run's object may still be finishing its deletion.
kubectl wait --for=delete "switchl3interface/${OBJECT}" --timeout=300s >/dev/null 2>&1 || true

target="$(sl::cut_target)" || vlab::die "${sw}: cannot tell the address the generation is confirmed through"
# A front-panel port that is up; the last one, because it has no lab link.
port="$(sl::up_port)" || vlab::skip "${sw}: no front-panel port that is up"
cut_addr="$(sl::cut_prefix "${target}")"
cut_key="INTERFACE|${port}|${cut_addr}"
vlab::log "${sw} (${ip}): cutting the management path to ${target} with ${cut_addr} on ${port}, then killing the agent"

cut_present() {
  [[ -n "$(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB KEYS '${cut_key}'" 2>/dev/null | tr -d '\r')" ]]
}
if cut_present; then
  vlab::die "${sw}: ${cut_key} exists before the scenario"
fi
# Start from a saved configuration that matches the running one.
vlab::sync_saved_config "${ip}"
saved_before="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved_before}" ]] || vlab::die "${sw}: cannot read the saved configuration"
watchdog_since="$(vlab::ssh "${ip}" "date '+%Y-%m-%d %H:%M:%S'" | tr -d '\r')"

# Arm the kill on the switch: once the journal reaches Verified (applied and
# verified, waiting for confirmation), stop the agent from restarting and
# kill it, and record whether the cut was in CONFIG_DB at that moment.
if vlab::switchlet_lab; then
  # The drop-in takes effect before the kill: a daemon-reload in the loop could
  # come after systemd started the switchlet again.
  vlab::ssh "${ip}" "sudo install -d -m 0755 ${NO_RESTART} && printf '[Service]\\nRestart=no\\n' | sudo tee ${NO_RESTART}/vlab-030.conf >/dev/null && sudo systemctl daemon-reload"
  [[ "$(vlab::ssh "${ip}" "systemctl show -p Restart --value ${SL_UNIT}" | tr -d '\r')" == no ]] ||
    vlab::die "${sw}: systemd would start the switchlet again"
  kill_agent="systemctl kill -s KILL ${SL_UNIT}"
else
  kill_agent="docker update --restart=no ${VLAB_AGENT_CONTAINER} >/dev/null; docker kill ${VLAB_AGENT_CONTAINER} >/dev/null"
fi
read -r -d '' killer <<EOF || true
for _ in \$(seq 1 3000); do
  if grep -q '"phase":"Verified"' ${TXN_DIR}/journal.json 2>/dev/null &&
    [ -n "\$(sonic-db-cli CONFIG_DB KEYS '${cut_key}')" ]; then
    ${kill_agent}
    echo "killed \$(cut -d' ' -f1 /proc/uptime)"
    echo "cut \$(sonic-db-cli CONFIG_DB KEYS '${cut_key}')"
    exit 0
  fi
  sleep 0.2
done
echo "timeout"
EOF
vlab::ssh "${ip}" "sudo rm -f ${KILL_LOG}; sudo setsid nohup bash -c $(printf '%q' "# vlab-030-kill
${killer}") >${KILL_LOG} 2>&1 </dev/null & disown; sleep 1; true"
# The command line contains the marker, so cleanup can find it.

switchconfig_field() {
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true
}
generation_before="$(switchconfig_field '{.metadata.generation}')"
vlab::log "${sw}: SwitchConfig generation ${generation_before:-none}, applied $(switchconfig_field '{.status.appliedGeneration}'), attempted $(switchconfig_field '{.status.attemptedGeneration}')"

kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${OBJECT}
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${port}
  addresses: ["${cut_addr}"]
EOF

compiled() {
  local g
  g="$(switchconfig_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "${generation_before}" ]] &&
    kubectl get switchl3interface "${OBJECT}" -o jsonpath='{.status.conditions[?(@.type=="Compiled")].status}' 2>/dev/null | grep -q True
}
vlab::wait_for 180 5 "the SwitchConfig generation with ${OBJECT}" compiled || vlab::die "${OBJECT} was not compiled"
cut_generation="$(switchconfig_field '{.metadata.generation}')"
vlab::log "generation ${cut_generation} cuts the management path"

# See 020 for the switchlet, which confirms with attemptedGeneration.
attempted() {
  if vlab::switchlet_lab; then
    cut_present
  else
    [[ "$(switchconfig_field '{.status.attemptedGeneration}')" == "${cut_generation}" ]]
  fi
}
if ! vlab::wait_for 300 2 "generation ${cut_generation} to be sent" attempted; then
  kubectl get switchl3interface "${OBJECT}" -o yaml >&2 || true
  vlab::die "generation ${cut_generation} was not sent"
fi
sent_at=${SECONDS}

# Applied: the management path is cut, and the agent is killed. With push
# neither the agent nor SSH answers, because SSH takes the path that is cut;
# from a switchlet's switch kube-apiserver does not answer.
path_ok() {
  if vlab::switchlet_lab; then sl::path_ok; else vlab::ssh "${ip}" true >/dev/null 2>&1; fi
}
cut_seen=0
until ((SECONDS - sent_at > VLAB_TXN_DEADLINE)); do
  if ! path_ok; then
    cut_seen=1
    vlab::log "${sw}: no path to ${target} $((SECONDS - sent_at))s after the send: the management path is cut"
    break
  fi
  sleep 2
done
((cut_seen)) || vlab::die "${sw} stayed reachable; the generation did not cut the management path"

# Rolled back: the path is back and the cut is gone, while the agent is
# still dead.
limit=$((VLAB_TXN_DEADLINE + VLAB_TXN_SLACK))
cut_absent() {
  [[ "$(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB EXISTS '${cut_key}'" 2>/dev/null | tr -d '\r')" == 0 ]]
}
# See 020 for the order.
rolled_back() {
  if vlab::switchlet_lab; then cut_absent && path_ok; else path_ok && ! cut_present; fi
}
until rolled_back; do
  ((SECONDS - sent_at <= limit)) ||
    vlab::die "${sw}: not reachable, or ${cut_key} still present, $((SECONDS - sent_at))s after the send (limit ${limit}s)"
  sleep 2
done
rolled_back_after=$((SECONDS - sent_at))
((rolled_back_after <= limit)) || vlab::die "${sw}: rolled back ${rolled_back_after}s after the send (limit ${limit}s)"

kill_log="$(vlab::ssh "${ip}" "cat ${KILL_LOG} 2>/dev/null" | tr -d '\r')"
grep -q '^killed ' <<<"${kill_log}" || vlab::die "${sw}: the agent was not killed: ${kill_log:-no kill log}"
grep -qF "cut ${cut_key}" <<<"${kill_log}" || vlab::die "${sw}: ${cut_key} was not in CONFIG_DB when the agent was killed: ${kill_log}"
[[ "$(agent_running)" == "false" ]] ||
  vlab::die "${sw}: the agent is running again; the rollback was not done without it"
vlab::log "${sw}: rolled back with the agent killed, ${rolled_back_after}s after the send (deadline ${VLAB_TXN_DEADLINE}s, limit ${limit}s)"
vlab::ssh "${ip}" "sudo journalctl -u sonic-operator-host-recovery.service --since '${watchdog_since}' --no-pager | grep -q 'rolling back: deadline expired before confirmation (rollback watchdog)'" ||
  vlab::die "${sw}: the watchdog did not log the rollback"

vlab::check_saved_config "${ip}" "${saved_before}" ||
  vlab::die "${sw}: the saved configuration changed during the unconfirmed generation or its rollback"
if vlab::ssh "${ip}" "grep -qF '${cut_addr}' /etc/sonic/config_db.json"; then
  vlab::die "${sw}: ${cut_addr} is in the saved configuration"
fi

# The agent comes back: the generation is latched, reported and not retried.
agent_restart
vlab::wait_for 120 3 "the agent on ${sw}" sl::agent_ok || vlab::die "${sw}: the agent did not come back"
failed() { [[ "$(switchconfig_field '{.status.failedGeneration}')" == "${cut_generation}" ]]; }
if ! vlab::wait_for 300 5 "failedGeneration ${cut_generation}" failed; then
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  vlab::die "SwitchConfig does not report failedGeneration ${cut_generation}"
fi
[[ "$(switchconfig_field '{.status.appliedGeneration}')" != "${cut_generation}" ]] ||
  vlab::die "the rolled back generation is reported applied"
for _ in $(seq 1 6); do
  sleep 10
  if cut_present; then
    vlab::die "${sw}: the latched generation was applied again"
  fi
done

vlab::log "${sw}: generation ${cut_generation} rolled back by the watchdog with the agent killed, reported and not retried"
