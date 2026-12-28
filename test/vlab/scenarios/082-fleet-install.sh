#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: the production install path, end to end, on one switch (a spine).
#
# The lab otherwise runs the agent in Docker with the lab's own rollback
# watchdog (test/emulation/clos/install_watchdog.sh, journals under /var/lib).
# Here the agent and the watchdog are installed only through a SwitchArtifact,
# as on a production switch (docs/site-artifacts.md, docs/usage/agent.md "The
# fleet layouts"), and SwitchConfig generations then run through them:
#
# 1. Install. The docker agent and the lab watchdog are stopped, and the lab
#    watchdog's files are kept aside (the fleet suite installs to the same
#    paths). A host profile for the lab's SONiC image is measured on the
#    switch, read-only, the way the published profiles in
#    config/agent/profiles were measured (docs/usage/host-resources.md, "Host
#    profile"), and checked with host.ValidateNativeProfile. The seed agent
#    (the documented manual first install, as in 080) runs natively from the
#    generated unit without transactions. A SwitchArtifact (Manage,
#    AgentRestart) declares the bootstrap: the supervisor, a baseline policy
#    for the lab's image, and hostRecovery with journalLayout FleetHostV2 (the
#    watchdog built from this checkout and the measured profile). Once it is
#    confirmed: the installation receipt is Confirmed; the watchdog binary,
#    service, timer and recovery configuration are the declared ones, the
#    configuration names /host/sonic-operator-transaction-journal, which the
#    bootstrap created 0700 root; the timer is enabled and active and writes
#    its heartbeat there; the watchdog's own --check-installation agrees. A
#    second generation turns on switchConfigTransactions,
#    switchConfigOwnership and a writeCeiling: the supervisor restarts the
#    agent from the new generated unit and the manager confirms it; the
#    running agent has --switchconfig-transactions=true
#    --transaction-journal-dir=/host/sonic-operator-transaction-journal.
# 2. Fail-closed checks (server-side dry runs, nothing is written): the API
#    server refuses switchConfigTransactions with journalLayout FleetHostV1
#    (the message names FleetHostV2), without hostGuard, and with a
#    writeCeiling without network.
# 3. A generation applies: a SwitchVRF is delivered by push, applied in a
#    transaction of the fleet journal, confirmed and saved (CONFIG_DB,
#    config_db.json, Configured/Running/Persisted True, the journal's applied
#    generation). Deleting it deletes the VRF (ownership record on /host).
# 4. Rollback by the agent (the essence of 020): a generation that cuts the
#    management path is rolled back at the deadline, never saved, latched as
#    failed (status.failedGeneration, the fleet journal) and not retried.
# 5. Rollback by the fleet watchdog alone (the essence of 030): the same cut,
#    and the native agent is killed (SIGKILL, then stopped so that systemd
#    does not restart it) as soon as the journal reaches Verified. The
#    fleet-installed watchdog restores the switch within the deadline while
#    the agent stays stopped; config_db.json is unchanged; once the agent is
#    started again the generation is latched as failed.
#
# Cleanup, also on failure (each step is written to
# scenarios/fleet-install-cleanup.log in the artifacts as it goes): the
# scenario's network objects are deleted while the native agent still runs
# (it deletes what it created), the SwitchArtifact is deleted, the native
# agent, the supervisor and the fleet watchdog are stopped once no
# transaction is in flight in the fleet journal, every file and /host
# directory the scenario created is removed, the lab watchdog's files are put
# back and its timer started as before, and the docker agent is started. The
# lab is then checked: no fleet or native file is left, the lab watchdog's
# files are the ones from before, the docker agent answers, the SwitchConfig
# is applied, and CONFIG_DB and the saved configuration are the ones from
# before the scenario. Whatever is not is named in one "LEFT ON <switch>: ..."
# line with the manual step, and the scenario exits 78 (VLAB_UNCLEAN_CODE).
# The backups of the lab watchdog (/root/vlab-082-*) are kept until then.
#
# Needs the manager with --observe-only=false --allow-artifacts
# --deliver-switchconfig --switchconfig-ownership; skipped otherwise.
#
# A pass takes about 25 minutes; the waits add up to more than run.sh's
# default 30 minutes.
# vlab-scenario-timeout: 3000
# vlab-scenario-kill-after: 900

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
vlab::push_only "a SwitchArtifact is delivered by push only; the generated ZTP script installs the switchlet and the watchdog (095-ztp-install)"

NS="vlab-fleet-install"
NAME="vlab-fleet-install"
BASELINE="vlab-fleet-install"
SC_NAMESPACE="sonic-switches"
LABEL="vlab.sonic.k8c.io/scenario=082"
VRF="Vrf082"
VRF_OBJECT="vlab-082-vrf"
CUT_OBJECT="vlab-082-mgmt-cut"
KILL_OBJECT="vlab-082-agent-killed"
CHUNK_BYTES=$((512 * 1024))
# The agent's commit-confirm deadline (the generated unit keeps the default
# --transaction-deadline) and the slack of 020 and 030.
TXN_DEADLINE=60
TXN_SLACK_AGENT=15
TXN_SLACK_WATCHDOG=25
# Fixed paths of the fleet layout and the native agent (internal/agent/host,
# internal/artifact).
TXN_DIR="/host/sonic-operator-transaction-journal"
RECEIPT="/host/sonic-operator-host-bootstrap/owner.json"
RECOVERY_BINARY="/usr/local/sbin/sonic-operator-host-recovery"
RECOVERY_CONFIG="/etc/sonic/sonic-operator-host-recovery.json"
RECOVERY_SERVICE="/etc/systemd/system/sonic-operator-host-recovery.service"
RECOVERY_TIMER="/etc/systemd/system/sonic-operator-host-recovery.timer"
PROFILE="/etc/sonic/sonic-operator-host-profile.json"
# Everything the native install creates. None of it may exist before the
# scenario; the cleanup removes all of it.
FLEET_PATHS=(
  /host/sonic-operator-host-bootstrap "${TXN_DIR}" /host/sonic-operator-host-journal
  /host/sonic-operator-vlan-journal /host/sonic-operator-breakout-journal /host/sonic-operator-network-journal
  /host/sonic-operator-switchconfig-ownership /host/sonic-operator-artifacts
  /host/sonic-operator-artifact-bootstrap /host/sonic-operator-artifact-content
  "${PROFILE}" /etc/sonic-operator-agent /usr/local/sbin/sonic-operator-agent
  /usr/local/sbin/sonic-operator-artifact-supervisor
  /etc/systemd/system/sonic-operator-agent.service /etc/systemd/system/sonic-operator-artifact-supervisor.service
)
# The lab watchdog's files, kept here during the scenario.
LAB_BACKUP="/root/vlab-082-lab-watchdog"
CLEANUP_REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/fleet-install-cleanup.log"
KILL_LOG="/root/vlab-082-kill.log"

for flag in --observe-only=false --allow-artifacts --deliver-switchconfig --switchconfig-ownership; do
  [[ " ${VLAB_MANAGER_ARGS} " == *" ${flag} "* ]] ||
    vlab::skip "needs VLAB_MANAGER_ARGS with --observe-only=false --allow-artifacts --deliver-switchconfig --switchconfig-ownership (missing ${flag})"
done
vlab::require go openssl jq sha256sum split

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
sw="${switches[-1]}"
for s in "${switches[@]}"; do
  if [[ "${s}" == *spine* ]]; then
    sw="${s}"
    break
  fi
done
ip="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.host}')"
port="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.port}')"
[[ -n "${ip}" && "${port}" == "${VLAB_AGENT_PORT}" ]] || vlab::die "${sw}: management endpoint ${ip}:${port}, want port ${VLAB_AGENT_PORT}"
vlab::log "fleet install scenario on ${sw} (${ip})"

work="${VLAB_WORK_DIR}/fleet-install"
rm -rf "${work}"
mkdir -p "${work}" "${VLAB_ARTIFACTS_DIR}/scenarios"
chmod 0700 "${work}"
: >"${CLEANUP_REPORT}"

# ---- helpers ----------------------------------------------------------------

sha() { sha256sum "$1" | cut -d' ' -f1; }
# on_switch ARGS...: runs the script on stdin as root on the switch.
on_switch() { vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q ' "$@")"; }
switch_sha() { vlab::ssh "${ip}" "sudo sha256sum $1 2>/dev/null | cut -d' ' -f1" | tr -d '\r'; }
agent_pid() { vlab::ssh "${ip}" "systemctl show -p MainPID --value sonic-operator-agent" | tr -d '\r'; }
agent_cmdline() { vlab::ssh "${ip}" "sudo cat /proc/$(agent_pid)/cmdline 2>/dev/null | tr '\\0' ' '" | tr -d '\r'; }
unit_state() { vlab::ssh "${ip}" "systemctl is-active $1; systemctl is-enabled $1" 2>/dev/null | tr -d '\r' | paste -sd/ -; }
upload() { # FILE DEST MODE
  vlab::ssh "${ip}" "cat > /tmp/vlab-082-upload" <"$1"
  vlab::ssh "${ip}" "sudo install -D -o root -g root -m $3 /tmp/vlab-082-upload $2 && rm -f /tmp/vlab-082-upload"
}
# txn_journal prints the fleet transaction journal's state without its
# snapshot references: applied, failed, crashes and the entry's id,
# generation and phase.
txn_journal() {
  vlab::ssh "${ip}" "sudo cat ${TXN_DIR}/journal.json 2>/dev/null" |
    jq -c '{applied: .applied.number, failed: .failed.generation.number, failedReason: .failed.reason, crashes: .crashes, entry: (.entry | if . == null then null else {id, generation: .generation.number, phase, reason} end)}' 2>/dev/null || echo '{}'
}
sa() { kubectl get switchartifact -n "${NS}" "${NAME}" -o jsonpath="$1" 2>/dev/null || true; }
sa_confirmed() {
  [[ "$(sa '{.status.recoveryPhase}')" == Confirmed && "$(sa '{.status.confirmedGeneration}')" == "$1" &&
    "$(sa '{.status.conditions[?(@.type=="Ready")].status}')" == True ]]
}
sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true; }
sc_gen() { sc_field '{.metadata.generation}'; }
sc_conditions() { sc_field '{range .status.conditions[*]}{.type}={.status}/{.reason} {end}'; }
sc_state() {
  echo "generation $(sc_gen), applied $(sc_field '{.status.appliedGeneration}'), attempted $(sc_field '{.status.attemptedGeneration}'), failed $(sc_field '{.status.failedGeneration}'); $(sc_conditions)"
}
# sc_healthy BASE: a generation after BASE (or any, with BASE 0) is applied,
# and Configured, Running and Persisted are True for it.
sc_healthy() {
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o json 2>/dev/null | jq -e --argjson base "$1" '
    .metadata.generation as $g
    | $g > $base and (.status.appliedGeneration // 0) == $g
      and ([.status.conditions[]? | select(.type == "Configured" or .type == "Running" or .type == "Persisted")
            | select(.status == "True" and .observedGeneration == $g)] | length) == 3' >/dev/null
}
cdb_key() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB KEYS '$1'" 2>/dev/null | tr -d '\r'; }
saved_has() { # TABLE KEY
  vlab::ssh "${ip}" "sudo python3 -c 'import json,sys; sys.exit(0 if sys.argv[2] in json.load(open(\"/etc/sonic/config_db.json\")).get(sys.argv[1], {}) else 1)' '$1' '$2'"
}
ssh_ok() { vlab::ssh "${ip}" true >/dev/null 2>&1; }

# switch_diag: what the switch says about the native install, for the log.
switch_diag() {
  vlab::log "switch-side state of ${sw}"
  on_switch "${TXN_DIR}" "${RECEIPT}" "${RECOVERY_CONFIG}" >&2 <<'EOF' || true
txn="$1" receipt="$2" config="$3"
for u in sonic-operator-agent sonic-operator-artifact-supervisor sonic-operator-host-recovery.timer sonic-operator-host-recovery.service; do
  echo "== ${u}: $(systemctl is-active "${u}" 2>&1)/$(systemctl is-enabled "${u}" 2>&1) fragment $(systemctl show -p FragmentPath --value "${u}" 2>&1)"
done
echo "== agent command line: $(tr '\0' ' ' </proc/"$(systemctl show -p MainPID --value sonic-operator-agent)"/cmdline 2>/dev/null)"
echo "== receipt ${receipt} (phase, owner, files)"
python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print(r.get("phase"), r.get("owner"), r.get("target"), sorted(r.get("files", {})))' "${receipt}" 2>&1
echo "== recovery configuration ${config}"
cat "${config}" 2>&1; echo
echo "== fleet directories"
ls -ld /host/sonic-operator-* /etc/sonic-operator-agent 2>&1
ls -la "${txn}" 2>&1
echo "== the watchdog's installation check"
/usr/local/sbin/sonic-operator-host-recovery --check-installation 2>&1 | tail -n 5
echo "== journal of the agent, the supervisor and the watchdog"
journalctl --no-pager -n 120 -u sonic-operator-agent -u sonic-operator-artifact-supervisor -u sonic-operator-host-recovery.service 2>&1 | tail -n 160
EOF
}

# ---- cleanup ----------------------------------------------------------------

# clog MESSAGE: the cleanup report, to stderr and to CLEANUP_REPORT.
clog() {
  printf '[vlab %s] cleanup: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2 2>/dev/null
  printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*" >>"${CLEANUP_REPORT}" 2>/dev/null
}

docker_stopped=0
lab_moved=0
native_installed=0
objects_created=0
saved_kept=0
cleanup() {
  local rc=$? left=() out
  set +e
  trap '' TERM INT
  if ((rc != 0)); then
    vlab::log "scenario failed (exit ${rc}); state for the log"
    kubectl get switchartifact -n "${NS}" "${NAME}" -o yaml >&2
    kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2
    kubectl get switchvrf,switchl3interface -l "${LABEL}" -o yaml >&2
    ((native_installed)) && switch_diag
    grep -iE 'artifact|switchconfig' "${VLAB_MANAGER_LOG}" | grep -F "${sw}" | tail -n 60 >&2
  fi
  clog "start (scenario exit status ${rc})"
  vlab::ssh "${ip}" "sudo pkill -f 'vlab-[0]82-kill' >/dev/null 2>&1; true" >/dev/null 2>&1

  # 1. The scenario's network objects, while the native agent still runs: it
  # deletes what it created (its ownership record is on /host and goes with
  # the native install).
  if ((objects_created)); then
    if ((native_installed)) && [[ "$(vlab::ssh "${ip}" "systemctl is-active sonic-operator-agent" | tr -d '\r')" != active ]]; then
      clog "starting the native agent again to delete the scenario's objects"
      vlab::ssh "${ip}" "sudo systemctl start sonic-operator-agent" >/dev/null 2>&1
      vlab::wait_for 120 3 "the native agent" vlab::agent_tls_ok "${ip}" 2>/dev/null
    fi
    local g0
    g0="$(sc_gen)"
    kubectl delete switchvrf,switchl3interface -l "${LABEL}" --ignore-not-found --wait=true --timeout=300s >/dev/null 2>&1
    if vlab::wait_for 300 5 "the SwitchConfig without the scenario's objects applied" sc_healthy "$((g0 - 1))" 2>/dev/null; then
      clog "the scenario's objects are deleted; SwitchConfig: $(sc_state)"
    else
      clog "the SwitchConfig without the scenario's objects was not applied: $(sc_state)"
    fi
  fi

  # 2. The SwitchArtifact first, or its controller bootstraps the switch again.
  kubectl delete switchartifact -n "${NS}" "${NAME}" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1 ||
    clog "SwitchArtifact ${NS}/${NAME} is not gone"

  # 3. The native install, once no transaction is in flight. The agent stops
  # first; a transaction it leaves is rolled back by the fleet watchdog,
  # which still runs.
  if ((native_installed)); then
    out="$(on_switch "${TXN_DIR}" <<'EOF' 2>&1
txn="$1"
systemctl stop sonic-operator-agent.service sonic-operator-artifact-supervisor.service 2>/dev/null
# An unreadable journal counts as a transaction in flight.
pending() {
  [ -e "${txn}/journal.json" ] || return 1
  python3 -c 'import json, sys
try:
    entry = json.load(open(sys.argv[1])).get("entry")
except Exception:
    sys.exit(0)
sys.exit(0 if entry else 1)' "${txn}/journal.json"
}
i=0
while pending && [ "${i}" -lt 40 ]; do sleep 5; i=$((i + 1)); done
if pending; then echo "PENDING"; exit 0; fi
echo "CLEAR"
EOF
)"
    clog "fleet transaction journal: ${out}"
    if [[ "${out}" == *CLEAR* ]]; then
      out="$(on_switch "${LAB_BACKUP}" "${FLEET_PATHS[@]}" <<'EOF' 2>&1
backup="$1"
shift
systemctl disable --now sonic-operator-agent.service sonic-operator-artifact-supervisor.service sonic-operator-host-recovery.timer 2>/dev/null
systemctl stop sonic-operator-host-recovery.service 2>/dev/null
rm -rf -- "$@" /run/sonic-operator-agent /run/sonic-operator-artifacts
rm -f /usr/local/sbin/sonic-operator-host-recovery /etc/sonic/sonic-operator-host-recovery.json \
  /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer
systemctl daemon-reload
echo "removed"
EOF
)"
      clog "native install: ${out}"
      native_installed=0
    else
      clog "a SwitchConfig transaction is still in flight in ${TXN_DIR}, its journal is unreadable, or the switch does not answer; the native install stays"
      left+=("${sw} (${ip}): the native agent (stopped), the supervisor and the fleet watchdog with a SwitchConfig transaction in flight in ${TXN_DIR} (or the journal or the switch could not be read: ${out//$'\n'/ }). Manual step: start sonic-operator-host-recovery.timer if it is stopped and wait until 'sudo cat ${TXN_DIR}/journal.json' has no entry, then remove ${FLEET_PATHS[*]} and the watchdog files, put back the lab watchdog from ${LAB_BACKUP} (binary, config, units) and run test/emulation/clos/redeploy_agent.sh")
    fi
  fi

  # 4. The lab watchdog's files and timer as before.
  if ((lab_moved)) && ((native_installed == 0)); then
    out="$(on_switch "${LAB_BACKUP}" "${RECOVERY_BINARY}" "${RECOVERY_CONFIG}" "${RECOVERY_SERVICE}" "${RECOVERY_TIMER}" <<'EOF' 2>&1
backup="$1"
set -e
for pair in "binary:$2" "config:$3" "service:$4" "timer:$5"; do
  name="${pair%%:*}" dest="${pair#*:}"
  if [ -e "${backup}/${name}" ]; then cp -p "${backup}/${name}" "${dest}"; fi
done
systemctl daemon-reload
if [ -e "${backup}/enabled" ]; then systemctl enable sonic-operator-host-recovery.timer 2>/dev/null; fi
if [ -e "${backup}/active" ]; then systemctl start sonic-operator-host-recovery.timer; fi
echo "restored"
EOF
)"
    clog "lab watchdog: ${out}"
    if [[ "${out}" == *restored* ]]; then
      lab_moved=2
    else
      left+=("${sw} (${ip}): the lab watchdog is not restored (${out//$'\n'/ }). Manual step: copy the files in ${LAB_BACKUP} back to ${RECOVERY_BINARY}, ${RECOVERY_CONFIG}, ${RECOVERY_SERVICE} and ${RECOVERY_TIMER}, then 'systemctl daemon-reload' and enable and start sonic-operator-host-recovery.timer (or run test/emulation/clos/install_watchdog.sh)")
    fi
  fi

  # 5. The docker agent.
  if ((docker_stopped)) && ((native_installed == 0)); then
    vlab::ssh "${ip}" "docker start ${VLAB_AGENT_CONTAINER} >/dev/null" >/dev/null 2>&1
    if vlab::wait_for 120 3 "the docker agent on ${sw}" vlab::agent_tls_ok "${ip}" 2>/dev/null; then
      docker_stopped=0
      clog "the docker agent runs again"
    else
      left+=("${sw} (${ip}): the docker agent ${VLAB_AGENT_CONTAINER} does not answer. Manual step: 'docker logs ${VLAB_AGENT_CONTAINER}' on the switch, then test/emulation/clos/redeploy_agent.sh")
    fi
  elif ((docker_stopped)); then
    left+=("${sw} (${ip}): the docker agent ${VLAB_AGENT_CONTAINER} is stopped while the native install stays. Manual step: after the native install is removed, 'docker start ${VLAB_AGENT_CONTAINER}'")
  fi

  # 6. Checks: the lab is as before.
  if ((lab_moved == 2)); then
    local name want got
    for name in binary config service timer; do
      want="${lab_sha[${name}]:-}"
      got="$(switch_sha "${lab_path[${name}]}")"
      if [[ "${want}" != "${got}" ]]; then
        left+=("${sw} (${ip}): ${lab_path[${name}]} is not the lab watchdog's file from before the scenario (sha256 ${got:-missing}, want ${want:-absent}). Manual step: copy ${LAB_BACKUP}/${name} back or run test/emulation/clos/install_watchdog.sh")
      fi
    done
    got="$(vlab::ssh "${ip}" "systemctl is-active sonic-operator-host-recovery.timer" | tr -d '\r')"
    if [[ "${lab_timer_active}" == active && "${got}" != active ]]; then
      left+=("${sw} (${ip}): the lab watchdog's timer is ${got}, it was active. Manual step: sudo systemctl start sonic-operator-host-recovery.timer")
    fi
  fi
  if ((lab_moved)); then
    out="$(on_switch "${FLEET_PATHS[@]}" <<'EOF' 2>&1
for p in "$@"; do [ -e "${p}" ] && echo "${p}"; done
for u in sonic-operator-agent sonic-operator-artifact-supervisor; do
  systemctl is-active --quiet "${u}" && echo "unit ${u} active"
done
true
EOF
)"
    if [[ -n "${out}" ]]; then
      left+=("${sw} (${ip}): native install files or units left: $(paste -sd' ' - <<<"${out}"). Manual step: stop and disable them (systemctl disable --now sonic-operator-agent sonic-operator-artifact-supervisor) and remove the files, once '${TXN_DIR}/journal.json' has no entry")
    fi
  fi
  if ((docker_stopped == 0 && native_installed == 0)) && [[ -n "${sc_gen_start:-}" ]]; then
    if vlab::wait_for 300 5 "the SwitchConfig of ${sw} applied by the docker agent" sc_healthy 0 2>/dev/null; then
      clog "SwitchConfig: $(sc_state)"
    else
      left+=("${sw} (${ip}): the SwitchConfig of ${sw} is not applied: $(sc_state). Manual step: read the docker agent's log ('docker logs ${VLAB_AGENT_CONTAINER}') and the manager log")
    fi
  fi
  if ((saved_kept)); then
    out="$(vlab::ssh "${ip}" "sudo python3 - /root/vlab-082-running.json /root/vlab-082-saved-before.json" 2>&1 <<'EOF'
import json, subprocess, sys, time
def flat(d):
    return {(t, k, n): v for t, rows in d.items() for k, r in (rows.items() if isinstance(rows, dict) else [("", rows)])
            for n, v in (list(r.items()) if isinstance(r, dict) else [("", r)]) + [("<row>", "")]}
def diff(a, b):
    a, b = flat(a), flat(b)
    return sorted(("added" if k not in a else "removed" if k not in b else "changed") + " " + "|".join(map(str, k))
                  for k in a.keys() | b.keys() if a.get(k) != b.get(k))
running = json.loads(subprocess.run(["sonic-cfggen", "-d", "--print-data"], capture_output=True, check=True).stdout)
d = diff(json.load(open(sys.argv[1])), running)
print("CONFIG_DB:", "same" if not d else "%d fields differ: %s" % (len(d), "; ".join(d[:20])))
for _ in range(12):
    try:
        saved = json.load(open("/etc/sonic/config_db.json"))
        break
    except ValueError:
        time.sleep(5)
d = diff(json.load(open(sys.argv[2])), saved)
print("config_db.json:", "same" if not d else "%d fields differ: %s" % (len(d), "; ".join(d[:20])))
EOF
)"
    clog "${out}"
    if [[ "${out}" != *"CONFIG_DB: same"* ]]; then
      left+=("${sw} (${ip}): CONFIG_DB differs from before the scenario (${out%%$'\n'*}). Manual step: compare with /root/vlab-082-running.json on the switch and remove the scenario's keys (VRF|${VRF}, INTERFACE|<port>|<cut address>) with sonic-db-cli")
    fi
    if [[ "${out}" != *"config_db.json: same"* ]]; then
      left+=("${sw} (${ip}): /etc/sonic/config_db.json differs from before the scenario. Manual step: compare with /root/vlab-082-saved-before.json on the switch and run 'sudo config save -y' once CONFIG_DB is right")
    fi
  fi

  kubectl delete namespace "${NS}" --ignore-not-found --wait=false >/dev/null 2>&1
  if ((${#left[@]} > 0)); then
    local item
    for item in "${left[@]}"; do
      clog "LEFT ON ${item}"
    done
    clog "the backups stay on ${ip}: ${LAB_BACKUP}, /root/vlab-082-running.json, /root/vlab-082-saved-before.json"
    clog "the lab is not clean; scenario exit status ${rc} becomes ${VLAB_UNCLEAN_CODE}"
    rc="${VLAB_UNCLEAN_CODE}"
  else
    vlab::ssh "${ip}" "sudo rm -rf ${LAB_BACKUP} /root/vlab-082-running.json /root/vlab-082-saved-before.json ${KILL_LOG}" >/dev/null 2>&1
    clog "${sw} is back on the docker agent and the lab watchdog; CONFIG_DB and the saved configuration are as before"
  fi
  rm -rf "${work}"
  clog "done, exit status ${rc}"
  exit "${rc}"
}
declare -A lab_sha=() lab_path=([binary]="${RECOVERY_BINARY}" [config]="${RECOVERY_CONFIG}" [service]="${RECOVERY_SERVICE}" [timer]="${RECOVERY_TIMER}")
lab_timer_active=""
sc_gen_start=""
trap cleanup EXIT

# ---- preflight (read-only) ----------------------------------------------------

[[ "$(vlab::ssh "${ip}" "docker inspect -f '{{.State.Running}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')" == true ]] ||
  vlab::die "${sw}: the docker agent ${VLAB_AGENT_CONTAINER} does not run"
others="$(kubectl get switchartifacts -A -o json | jq -r --arg s "${sw}" '.items[] | select(.spec.switchName == $s) | "\(.metadata.namespace)/\(.metadata.name)"')"
[[ -z "${others}" ]] || vlab::die "${sw} already has a SwitchArtifact: ${others}"
left_over="$(on_switch "${LAB_BACKUP}" /var/lib/sonic-operator/host "${FLEET_PATHS[@]}" <<'EOF' | tr -d '\r'
for p in "$@"; do [ -e "${p}" ] && echo "${p}"; done
true
EOF
)"
[[ -z "${left_over}" ]] ||
  vlab::die "${sw}: left over from an earlier run (080 or 082), the scenario does not start: $(paste -sd' ' - <<<"${left_over}")"

# The lab watchdog: which of its files exist, their digests, and the timer.
for name in binary config service timer; do
  s="$(switch_sha "${lab_path[${name}]}")"
  [[ -n "${s}" ]] && lab_sha[${name}]="${s}"
done
lab_timer_active="$(vlab::ssh "${ip}" "systemctl is-active sonic-operator-host-recovery.timer" | tr -d '\r')"
vlab::log "${sw}: lab watchdog timer ${lab_timer_active}; files: ${!lab_sha[*]}"

# The host profile of the lab's image, measured read-only on the switch, and
# the checks the host bootstrap makes on the switch besides the digests
# (internal/agent/host/native.go profile, native_container.go snmpContainer).
vlab::log "${sw}: measuring the host profile of the lab's SONiC image"
measure_out="$(vlab::ssh "${ip}" "sudo python3 -" 2>&1 <<'EOF'
import hashlib, io, json, os, subprocess, sys, tarfile
problems = []
h = lambda b: hashlib.sha256(b).hexdigest()
def host(path):
    try:
        with open(path, "rb") as f:
            return h(f.read())
    except OSError as e:
        problems.append("missing on the host: %s (%s)" % (path, e.strerror))
        return ""
def container(path):
    r = subprocess.run(["docker", "cp", "-L", "snmp:" + path, "-"], capture_output=True)
    if r.returncode != 0:
        problems.append("missing in the snmp container: %s (%s)" % (path, r.stderr.decode().strip()))
        return ""
    t = tarfile.open(fileobj=io.BytesIO(r.stdout))
    m = t.next()
    return h(t.extractfile(m).read())
r = subprocess.run(["docker", "inspect", "--format", "{{json .}}", "snmp"], capture_output=True, text=True)
if r.returncode != 0:
    problems.append("no snmp container: " + r.stderr.strip())
else:
    c = json.loads(r.stdout)
    if c["Config"].get("Entrypoint") != ["/usr/bin/docker-snmp-init.sh"] or c["Config"].get("Cmd"):
        problems.append("the snmp container's entrypoint/cmd is %s/%s, the host profile qualifies only entrypoint [/usr/bin/docker-snmp-init.sh] without cmd (internal/agent/host/native_container.go)" % (c["Config"].get("Entrypoint"), c["Config"].get("Cmd")))
if os.path.exists("/etc/network/ifupdown2/policy.d/ztp_dhcp.json"):
    problems.append("/etc/network/ifupdown2/policy.d/ztp_dhcp.json exists (ZTP DHCP policy); the Management qualification refuses it (internal/agent/host/native.go profile)")
if os.path.exists("/usr/share/sonic/templates/chrony.conf.j2"):
    backend, template = "chrony", "/usr/share/sonic/templates/chrony.conf.j2"
    ntp = {"ntp-generator": "/usr/bin/chrony-config.sh", "ntp-startup": "/usr/local/sbin/chronyd-starter.sh", "ntp-daemon": "/usr/sbin/chronyd"}
else:
    backend, template = "ntpsec", "/usr/share/sonic/templates/ntp.conf.j2"
    ntp = {"ntp-generator": "/usr/bin/ntp-config.sh", "ntp-startup": "/usr/libexec/ntpsec/ntp-systemd-wrapper", "ntp-daemon": "/usr/sbin/ntpd"}
consumers = {"interfaces-generator": host("/usr/bin/interfaces-config.sh")}
for k, p in ntp.items():
    consumers[k] = host(p)
for k, p in {"snmp-init": "/usr/bin/docker-snmp-init.sh", "snmp-startup": "/usr/bin/start.sh",
             "snmp-importer": "/usr/bin/snmp_yml_to_configdb.py",
             "snmp-supervisor-template": "/usr/share/sonic/templates/supervisord.conf.j2",
             "snmp-daemon": "/usr/sbin/snmpd", "snmp-library": "/usr/lib/x86_64-linux-gnu/libnetsnmp.so.40"}.items():
    consumers[k] = container(p)
profile = {"imageSHA256": host("/etc/sonic/sonic_version.yml"),
           "interfacesSHA256": host("/usr/share/sonic/templates/interfaces.j2"),
           "ntpBackend": backend,
           ("chronySHA256" if backend == "chrony" else "ntpsecSHA256"): host(template),
           "snmpSHA256": container("/usr/share/sonic/templates/snmpd.conf.j2"),
           "consumerSHA256": consumers}
for p in problems:
    print("PROBLEM " + p)
print("PROFILE " + json.dumps(profile, sort_keys=True, separators=(",", ":")))
EOF
)" || true
if grep -q '^PROBLEM ' <<<"${measure_out}" || ! grep -q '^PROFILE ' <<<"${measure_out}"; then
  vlab::log "the lab's SONiC image cannot carry the FleetHostV2 host bootstrap as it is:"
  printf '%s\n' "${measure_out}" | grep -v '^PROFILE ' >&2
  vlab::die "${sw}: the host profile of the lab's image cannot be qualified (see the PROBLEM lines; product checks, not weakened by the scenario)"
fi
sed -n 's/^PROFILE //p' <<<"${measure_out}" | tr -d '\r\n' >"${work}/profile.json"
vlab::log "${sw}: host profile $(jq -c '{imageSHA256, ntpBackend}' "${work}/profile.json")"
(cd "${REPO_ROOT}" && go run ./test/vlab/artifactunit profile <"${work}/profile.json") ||
  vlab::die "the measured host profile is refused: $(cat "${work}/profile.json")"

# ---- build ------------------------------------------------------------------

vlab::log "building the agent, the supervisor and the watchdog"
(
  cd "${REPO_ROOT}"
  for b in agent:./cmd/agent supervisor:./cmd/artifact-supervisor watchdog:./cmd/host-recovery; do
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -ldflags='-s -w' -o "${work}/${b%%:*}" "${b#*:}"
  done
)
"${work}/agent" --release-info | jq -e '.sourceCommit | test("^[0-9a-f]{40}$")' >/dev/null ||
  vlab::die "the agent carries no source commit"

# The typed agent options: the seed (generation 1) without transactions, the
# switch's journal directory does not exist yet; generation 2 with them.
opts_seed='{"bindAddress":"0.0.0.0","port":57400,"artifacts":true,"hostGuard":true,"network":true}'
opts_txn="$(jq -c '. + {switchConfigTransactions: true, switchConfigOwnership: true, writeCeiling: ["base", "network", "artifacts"]}' <<<"${opts_seed}")"
(cd "${REPO_ROOT}" && go run ./test/vlab/artifactunit agent <<<"${opts_seed}") >"${work}/agent-seed.service"
(cd "${REPO_ROOT}" && go run ./test/vlab/artifactunit agent <<<"${opts_txn}") >"${work}/agent-txn.service"
(cd "${REPO_ROOT}" && go run ./test/vlab/artifactunit supervisor) >"${work}/supervisor.service"
(cd "${REPO_ROOT}" && go run ./test/vlab/artifactunit host-recovery FleetHostV2) >"${work}/host-recovery.json"
grep -q -- "--switchconfig-transactions=true --transaction-journal-dir=${TXN_DIR}" "${work}/agent-txn.service" ||
  vlab::die "the generated unit for ${opts_txn} has no transaction flags: $(grep ExecStart= "${work}/agent-txn.service")"
for f in ca.crt server.crt server.key; do
  [[ -s "${VLAB_TLS_DIR}/${f}" ]] || vlab::die "missing lab TLS file ${VLAB_TLS_DIR}/${f}"
done

# ---- seed: the docker agent and the lab watchdog step aside -------------------

vlab::sync_saved_config "${ip}"
vlab::saved_config_sum "${ip}" /root/vlab-082-saved-before.json >/dev/null || vlab::die "${sw}: cannot read the saved configuration"
vlab::ssh "${ip}" "sudo sh -c 'sonic-cfggen -d --print-data > /root/vlab-082-running.json'"
saved_kept=1
sc_gen_start="$(sc_gen)"
vlab::log "${sw}: SwitchConfig before the scenario: $(sc_state); entries $(kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o json | jq -c '[.spec.entries[]? | .kind] | group_by(.) | map({(.[0]): length}) | add // {}')"

vlab::log "${sw}: stopping the docker agent and the lab watchdog"
docker_stopped=1
vlab::ssh "${ip}" "docker stop ${VLAB_AGENT_CONTAINER} >/dev/null"
lab_txn="$(vlab::ssh "${ip}" "docker inspect -f '{{range .Args}}{{println .}}{{end}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r' | grep -A1 -x -- '-transaction-journal-dir' | tail -n 1)" || true
if [[ -n "${lab_txn}" ]]; then
  # The lab watchdog still runs: a transaction the docker agent left is
  # rolled back by it within the deadline.
  lab_clear() {
    vlab::ssh "${ip}" "sudo python3 -c 'import json,os,sys; p=sys.argv[1]; sys.exit(1 if os.path.exists(p) and json.load(open(p)).get(\"entry\") else 0)' ${lab_txn}/journal.json"
  }
  vlab::wait_for 120 5 "no transaction of the docker agent in flight in ${lab_txn}" lab_clear ||
    vlab::die "${sw}: a SwitchConfig transaction of the docker agent stays in flight in ${lab_txn}"
fi
lab_moved=1
on_switch "${LAB_BACKUP}" "${RECOVERY_BINARY}" "${RECOVERY_CONFIG}" "${RECOVERY_SERVICE}" "${RECOVERY_TIMER}" <<'EOF'
set -eu
backup="$1"
install -d -m 0700 "${backup}"
systemctl is-enabled --quiet sonic-operator-host-recovery.timer 2>/dev/null && touch "${backup}/enabled"
systemctl is-active --quiet sonic-operator-host-recovery.timer 2>/dev/null && touch "${backup}/active"
systemctl disable --now sonic-operator-host-recovery.timer 2>/dev/null || true
systemctl stop sonic-operator-host-recovery.service 2>/dev/null || true
for pair in "binary:$2" "config:$3" "service:$4" "timer:$5"; do
  name="${pair%%:*}" src="${pair#*:}"
  if [ -e "${src}" ]; then cp -p "${src}" "${backup}/${name}" && rm -f "${src}"; fi
done
systemctl daemon-reload
EOF

vlab::log "${sw}: starting the seed agent natively from the generated unit (no transactions)"
native_installed=1
# The host journal the generated unit names must exist and be private (as in
# 080); the transaction journal is left to the host bootstrap.
vlab::ssh "${ip}" "sudo install -d -m 0700 -o root -g root /etc/sonic-operator-agent /host/sonic-operator-host-journal"
upload "${work}/agent" /usr/local/sbin/sonic-operator-agent 0755
upload "${VLAB_TLS_DIR}/server.crt" /etc/sonic-operator-agent/tls.crt 0600
upload "${VLAB_TLS_DIR}/server.key" /etc/sonic-operator-agent/tls.key 0600
upload "${VLAB_TLS_DIR}/ca.crt" /etc/sonic-operator-agent/ca.crt 0600
upload "${work}/agent-seed.service" /etc/systemd/system/sonic-operator-agent.service 0644
vlab::ssh "${ip}" "sudo systemctl daemon-reload && sudo systemctl enable --now sonic-operator-agent.service" >/dev/null 2>&1
vlab::wait_for 120 3 "the seed agent on ${sw}" vlab::agent_tls_ok "${ip}" || vlab::die "the seed agent on ${sw} does not answer"
[[ "$(vlab::ssh "${ip}" "sudo test -e ${TXN_DIR} && echo exists" | tr -d '\r')" != exists ]] ||
  vlab::die "${TXN_DIR} exists before the host bootstrap"

# ---- sources ------------------------------------------------------------------

kubectl create namespace "${NS}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
# publish NAME FILE: FILE as immutable ConfigMap chunks; prints the references.
publish() {
  local name="$1" file="$2" dir="${work}/chunks-$1" i=0 c uid refs='[]'
  mkdir -p "${dir}"
  split -b "${CHUNK_BYTES}" -d -a 3 "${file}" "${dir}/c"
  for c in "${dir}"/c*; do
    uid="$(kubectl create configmap "${name}-$(printf '%03d' "${i}")" -n "${NS}" --from-file="data=${c}" --dry-run=client -o json |
      jq '.immutable = true' | kubectl create -f - -o jsonpath='{.metadata.uid}')"
    refs="$(jq -c --arg n "${name}-$(printf '%03d' "${i}")" --arg u "${uid}" '. + [{kind: "ConfigMap", name: $n, uid: $u, key: "data"}]' <<<"${refs}")"
    i=$((i + 1))
  done
  rm -rf "${dir}"
  printf '%s\n' "${refs}"
}
publish_secret() {
  local uid
  uid="$(kubectl create secret generic "$1" -n "${NS}" --from-file="data=$2" --dry-run=client -o json |
    jq '.immutable = true' | kubectl create -f - -o jsonpath='{.metadata.uid}')"
  jq -cn --arg n "$1" --arg u "${uid}" '[{kind: "Secret", name: $n, uid: $u, key: "data"}]'
}
file_json() { jq -cn --arg s "$1" --arg h "$(sha "$2")" --argjson c "$3" '{slot: $s, sha256: $h, chunks: $c}'; }

image_sha="$(jq -r .imageSHA256 "${work}/profile.json")"
jq -cn --arg b "${BASELINE}" --arg img "${image_sha}" --arg a "$(sha "${work}/agent")" --argjson ia "$("${work}/agent" --release-info)" \
  '{baseline: $b, imageSHA256: $img, agentBuilds: {($a): $ia}}' | tr -d '\n' >"${work}/policy.json"

vlab::log "publishing the supervisor, the policy, the watchdog, the host profile, the agent and the TLS material"
supervisor_refs="$(publish supervisor "${work}/supervisor")"
watchdog_refs="$(publish watchdog "${work}/watchdog")"
policy_ref="$(publish policy "${work}/policy.json" | jq -c '.[0]')"
profile_ref="$(publish profile "${work}/profile.json" | jq -c '.[0]')"
files="$(jq -cn \
  --argjson b "$(file_json AgentBinary "${work}/agent" "$(publish agent "${work}/agent")")" \
  --argjson c "$(file_json AgentCertificate "${VLAB_TLS_DIR}/server.crt" "$(publish_secret tls-crt "${VLAB_TLS_DIR}/server.crt")")" \
  --argjson k "$(file_json AgentKey "${VLAB_TLS_DIR}/server.key" "$(publish_secret tls-key "${VLAB_TLS_DIR}/server.key")")" \
  --argjson a "$(file_json AgentCA "${VLAB_TLS_DIR}/ca.crt" "$(publish_secret tls-ca "${VLAB_TLS_DIR}/ca.crt")")" \
  '[$b, $c, $k, $a]')"
host_recovery="$(jq -c --arg bsha "$(sha "${work}/watchdog")" --argjson bchunks "${watchdog_refs}" \
  --arg psha "$(sha "${work}/profile.json")" --argjson pref "${profile_ref}" \
  '{binarySHA256: $bsha, binaryChunks: $bchunks, profileSHA256: $psha, profileRef: $pref,
    serviceSHA256: .serviceSHA256, timerSHA256: .timerSHA256, configSHA256: .configSHA256, journalLayout: "FleetHostV2"}' \
  "${work}/host-recovery.json")"

# ---- 1. install ---------------------------------------------------------------

vlab::log "1. declaring the bootstrap with hostRecovery FleetHostV2 and the seed bundle"
jq -n --arg name "${NAME}" --arg ns "${NS}" --arg sw "${sw}" --arg b "${BASELINE}" \
  --arg ssha "$(sha "${work}/supervisor")" --argjson schunks "${supervisor_refs}" \
  --arg psha "$(sha "${work}/policy.json")" --argjson pref "${policy_ref}" \
  --arg usha "$(sha "${work}/supervisor.service")" --argjson host "${host_recovery}" \
  --argjson agent "${opts_seed}" --argjson files "${files}" \
  '{apiVersion: "sonic.k8c.io/v1alpha1", kind: "SwitchArtifact", metadata: {name: $name, namespace: $ns},
    spec: {switchName: $sw, baseline: $b, managementPolicy: "Manage", activation: "AgentRestart",
      bootstrap: {hostRecovery: $host, supervisorSHA256: $ssha, supervisorChunks: $schunks,
        policySHA256: $psha, policyRef: $pref, unitSHA256: $usha},
      agent: $agent, files: $files}}' >"${work}/artifact.json"
kubectl create -f "${work}/artifact.json" >/dev/null
gen1="$(sa '{.metadata.generation}')"
vlab::wait_for 900 10 "generation ${gen1} (bootstrap with FleetHostV2) confirmed" sa_confirmed "${gen1}" ||
  vlab::die "generation ${gen1} not confirmed: phase $(sa '{.status.recoveryPhase}'), Ready: $(sa '{.status.conditions[?(@.type=="Ready")].message}')"
vlab::log "1. generation ${gen1} confirmed; checking the fleet watchdog on ${sw}"

receipt_phase="$(vlab::ssh "${ip}" "sudo python3 -c 'import json; print(json.load(open(\"${RECEIPT}\"))[\"phase\"])'" | tr -d '\r')"
[[ "${receipt_phase}" == Confirmed ]] || vlab::die "the installation receipt ${RECEIPT} is in phase ${receipt_phase:-unreadable}, want Confirmed"
declared() { jq -r ".$1" <<<"${host_recovery}"; }
[[ "$(switch_sha "${RECOVERY_BINARY}")" == "$(declared binarySHA256)" ]] || vlab::die "${RECOVERY_BINARY} is not the declared watchdog"
[[ "$(switch_sha "${RECOVERY_SERVICE}")" == "$(declared serviceSHA256)" ]] || vlab::die "${RECOVERY_SERVICE} is not the fleet service unit"
[[ "$(switch_sha "${RECOVERY_TIMER}")" == "$(declared timerSHA256)" ]] || vlab::die "${RECOVERY_TIMER} is not the fleet timer unit"
[[ "$(switch_sha "${RECOVERY_CONFIG}")" == "$(declared configSHA256)" ]] || vlab::die "${RECOVERY_CONFIG} is not the FleetHostV2 configuration"
[[ "$(switch_sha "${PROFILE}")" == "$(declared profileSHA256)" ]] || vlab::die "${PROFILE} is not the declared host profile"
config_txn="$(vlab::ssh "${ip}" "sudo cat ${RECOVERY_CONFIG}" | jq -r .transactionJournalDir)"
[[ "${config_txn}" == "${TXN_DIR}" ]] || vlab::die "the recovery configuration names the transaction journal '${config_txn}', want ${TXN_DIR}"
for name in binary config service timer; do
  [[ "$(switch_sha "${lab_path[${name}]}")" != "${lab_sha[${name}]:-none}" ]] ||
    vlab::die "${lab_path[${name}]} is still the lab watchdog's file"
done
txn_mode="$(vlab::ssh "${ip}" "sudo stat -c '%a %U %F' ${TXN_DIR}" | tr -d '\r')"
[[ "${txn_mode}" == "700 root directory" ]] || vlab::die "${TXN_DIR} is '${txn_mode}', want '700 root directory'"
[[ "$(unit_state sonic-operator-host-recovery.timer)" == active/enabled ]] ||
  vlab::die "the fleet timer is $(unit_state sonic-operator-host-recovery.timer), want active/enabled"
heartbeat() { vlab::ssh "${ip}" "sudo test -s ${TXN_DIR}/watchdog.json"; }
vlab::wait_for 60 5 "the fleet watchdog's heartbeat in ${TXN_DIR}" heartbeat || vlab::die "the fleet watchdog writes no heartbeat in ${TXN_DIR}"
check="$(vlab::ssh "${ip}" "sudo ${RECOVERY_BINARY} --check-installation" 2>&1 | tr -d '\r')" ||
  vlab::die "the watchdog's --check-installation fails: ${check}"
jq -e --arg c "$(declared configSHA256)" --arg p "$(declared profileSHA256)" --arg b "$(declared binarySHA256)" \
  '.configSHA256 == $c and .profileSHA256 == $p and .binarySHA256 == $b' <<<"${check}" >/dev/null ||
  vlab::die "the watchdog's --check-installation reports another installation: ${check}"
vlab::log "1. fleet watchdog installed: receipt Confirmed, ${TXN_DIR} 700 root, timer active/enabled, check-installation $(jq -c '{configSHA256, profileSHA256}' <<<"${check}")"

pid_seed="$(agent_pid)"
gen2="$(kubectl patch switchartifact -n "${NS}" "${NAME}" --type=merge -p "$(jq -cn --argjson a "${opts_txn}" '{spec: {agent: $a}}')" >/dev/null && sa '{.metadata.generation}')"
vlab::log "1. turning on switchConfigTransactions, switchConfigOwnership and the write ceiling (generation ${gen2})"
vlab::wait_for 900 10 "generation ${gen2} (agent with transactions) confirmed" sa_confirmed "${gen2}" ||
  vlab::die "generation ${gen2} not confirmed: phase $(sa '{.status.recoveryPhase}'), Ready: $(sa '{.status.conditions[?(@.type=="Ready")].message}')"
pid_txn="$(agent_pid)"
[[ -n "${pid_txn}" && "${pid_txn}" != 0 && "${pid_txn}" != "${pid_seed}" ]] || vlab::die "the agent was not restarted for generation ${gen2} (PID ${pid_seed} -> ${pid_txn})"
cmdline="$(agent_cmdline)"
for want in "--switchconfig-transactions=true" "--transaction-journal-dir=${TXN_DIR}" "--write-ceiling=base,network,artifacts" \
  "--switchconfig-ownership-file=/host/sonic-operator-switchconfig-ownership/ownership.json" "--network-journal-dir=/host/sonic-operator-network-journal"; do
  [[ " ${cmdline} " == *" ${want} "* ]] || vlab::die "the native agent runs without ${want}: ${cmdline}"
done
[[ " ${cmdline} " != *"allow-transactions-without-watchdog"* ]] || vlab::die "the native agent runs without the watchdog check: ${cmdline}"
[[ "$(switch_sha /etc/systemd/system/sonic-operator-agent.service)" == "$(sha "${work}/agent-txn.service")" ]] ||
  vlab::die "the installed agent unit is not the generated unit with transactions"
[[ "$(switch_sha "${RECOVERY_CONFIG}")" == "$(declared configSHA256)" ]] || vlab::die "the recovery configuration changed"
vlab::log "1. the native agent runs with transactions from the generated unit (PID ${pid_seed} -> ${pid_txn})"

# ---- 2. fail-closed checks -------------------------------------------------------

# refused WHAT WANT COMMAND...: COMMAND (a server-side dry run) must fail
# with a message that contains WANT.
refused() {
  local what="$1" want="$2" out
  shift 2
  if out="$("$@" 2>&1)"; then
    vlab::die "the API server accepted ${what}"
  fi
  [[ "${out}" == *"${want}"* ]] || vlab::die "${what} was refused without '${want}': ${out}"
  vlab::log "2. refused: ${what}"
}
jq --arg name "${NAME}-v1" --argjson a "${opts_txn}" '.metadata.name = $name | .spec.agent = $a | .spec.bootstrap.hostRecovery.journalLayout = "FleetHostV1"' \
  "${work}/artifact.json" >"${work}/artifact-v1.json"
refused "switchConfigTransactions with journalLayout FleetHostV1" "journalLayout FleetHostV2" \
  kubectl create --dry-run=server -f "${work}/artifact-v1.json"
refused "switchConfigTransactions without hostGuard" "switchConfigTransactions requires network and hostGuard" \
  kubectl patch switchartifact -n "${NS}" "${NAME}" --dry-run=server --type=merge -p '{"spec":{"agent":{"hostGuard":false}}}'
refused "switchConfigTransactions with a write ceiling without network" "requires the groups base and network in writeCeiling" \
  kubectl patch switchartifact -n "${NS}" "${NAME}" --dry-run=server --type=merge -p '{"spec":{"agent":{"writeCeiling":["base","artifacts"]}}}'
[[ "$(sa '{.metadata.generation}')" == "${gen2}" ]] || vlab::die "a dry run changed the SwitchArtifact (generation $(sa '{.metadata.generation}'))"

# ---- 3. a generation applies through the fleet install -----------------------------

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null
vlab::wait_for 300 5 "the SwitchConfig of ${sw} applied by the native agent" sc_healthy 0 ||
  vlab::die "the SwitchConfig of ${sw} is not applied by the native agent: $(sc_state)"
[[ -z "$(cdb_key "VRF|${VRF}")" ]] || vlab::die "${sw}: VRF|${VRF} exists before the scenario"
base="$(sc_gen)"
objects_created=1
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVRF
metadata:
  name: ${VRF_OBJECT}
  labels:
    vlab.sonic.k8c.io/scenario: "082"
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${VRF}
EOF
vlab::wait_for 300 5 "the generation with ${VRF} applied" sc_healthy "${base}" ||
  vlab::die "the generation with ${VRF} was not applied: $(sc_state)"
vrf_gen="$(sc_gen)"
[[ -n "$(cdb_key "VRF|${VRF}")" ]] || vlab::die "${sw}: VRF|${VRF} is not in CONFIG_DB after generation ${vrf_gen}"
saved_has VRF "${VRF}" || vlab::die "${sw}: ${VRF} is not in config_db.json after generation ${vrf_gen}"
journal="$(txn_journal)"
[[ "$(jq -r .applied <<<"${journal}")" == "${vrf_gen}" && "$(jq -r .entry <<<"${journal}")" == null ]] ||
  vlab::die "the fleet journal does not record generation ${vrf_gen} as applied: ${journal}"
vlab::log "3. generation ${vrf_gen} applied in a transaction of ${TXN_DIR}, confirmed and saved: ${journal}"

kubectl delete switchvrf "${VRF_OBJECT}" --wait=true --timeout=300s >/dev/null
vlab::wait_for 300 5 "the generation without ${VRF} applied" sc_healthy "${vrf_gen}" ||
  vlab::die "the generation without ${VRF} was not applied: $(sc_state)"
[[ -z "$(cdb_key "VRF|${VRF}")" ]] || vlab::die "${sw}: VRF|${VRF} stays in CONFIG_DB after its object was deleted"
! saved_has VRF "${VRF}" || vlab::die "${sw}: ${VRF} stays in config_db.json after its object was deleted"
vlab::log "3. deleting the SwitchVRF deleted ${VRF} (generation $(sc_gen))"

# ---- 4. and 5. the management-path cut --------------------------------------------

# The address the switch sees the lab host as, expanded on the switch.
# shellcheck disable=SC2016
peer="$(vlab::ssh "${ip}" 'echo "${SSH_CLIENT%% *}"' | tr -d '\r')"
[[ "${peer}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || vlab::die "${sw}: cannot tell the lab host's address (${peer})"
cut_port=""
for p in $(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | tr -d '\r' | sort -rV); do
  if [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${p}' oper_status" | tr -d '\r')" == "up" ]]; then
    cut_port="${p}"
    break
  fi
done
[[ -n "${cut_port}" ]] || vlab::die "${sw}: no front-panel port that is up for the management-path cut"
last="${peer##*.}"
net=$((last & ~3))
host_part=$((net + 1))
((host_part != last)) || host_part=$((net + 2))
cut_addr="${peer%.*}.${host_part}/30"
cut_key="INTERFACE|${cut_port}|${cut_addr}"
cut_present() { [[ -n "$(cdb_key "${cut_key}")" ]]; }
! cut_present || vlab::die "${sw}: ${cut_key} exists before the scenario"
vlab::log "${sw}: the cut is ${cut_addr} on ${cut_port} (the lab host is ${peer})"

# cut OBJECT: applies the cut and prints its generation once it was sent.
cut() {
  local before g
  before="$(sc_gen)"
  kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: $1
  labels:
    vlab.sonic.k8c.io/scenario: "082"
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${cut_port}
  addresses: ["${cut_addr}"]
EOF
  # shellcheck disable=SC2329 # run by vlab::wait_for
  compiled() {
    g="$(sc_gen)"
    [[ -n "${g}" && "${g}" != "${before}" &&
      "$(kubectl get switchl3interface "$1" -o jsonpath='{.status.conditions[?(@.type=="Compiled")].status}' 2>/dev/null)" == True ]]
  }
  vlab::wait_for 180 5 "the generation with $1" compiled "$1" >&2 || vlab::die "$1 was not compiled: $(sc_state)"
  g="$(sc_gen)"
  # shellcheck disable=SC2329 # run by vlab::wait_for
  attempted() { [[ "$(sc_field '{.status.attemptedGeneration}')" == "${g}" ]]; }
  vlab::wait_for 300 2 "generation ${g} sent" attempted >&2 || vlab::die "generation ${g} was not sent: $(sc_state)"
  printf '%s\n' "${g}"
}
# latched GENERATION OBJECT: the generation is reported failed, not applied,
# latched in the fleet journal, and not applied again.
latched() {
  local g="$1" journal reason
  failed() { [[ "$(sc_field '{.status.failedGeneration}')" == "${g}" ]]; }
  vlab::wait_for 300 5 "failedGeneration ${g}" failed || vlab::die "SwitchConfig does not report failedGeneration ${g}: $(sc_state)"
  [[ "$(sc_field '{.status.appliedGeneration}')" != "${g}" ]] || vlab::die "the rolled back generation ${g} is reported applied"
  reason="$(kubectl get switchl3interface "$2" -o jsonpath='{.status.conditions[?(@.type=="Applied")].reason}')"
  [[ "${reason}" == RolledBack ]] || vlab::die "Applied reason of $2 is ${reason}, want RolledBack"
  journal="$(txn_journal)"
  [[ "$(jq -r .failed <<<"${journal}")" == "${g}" ]] || vlab::die "the fleet journal does not latch generation ${g}: ${journal}"
  for _ in $(seq 1 6); do
    sleep 10
    ! cut_present || vlab::die "${sw}: the latched generation ${g} was applied again"
  done
  failed || vlab::die "failedGeneration changed without a new generation: $(sc_state)"
  vlab::log "generation ${g} latched as failed and not retried: ${journal}"
}
# uncut OBJECT: deletes the cut object and waits for the generation without it.
uncut() {
  local g
  g="$(sc_gen)"
  kubectl delete switchl3interface "$1" --wait=true --timeout=300s >/dev/null
  vlab::wait_for 300 5 "the generation without $1 applied" sc_healthy "${g}" ||
    vlab::die "the generation without $1 was not applied: $(sc_state)"
}

# 4. Rollback by the agent at the deadline.
vlab::sync_saved_config "${ip}"
saved_cut="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved_cut}" ]] || vlab::die "${sw}: cannot read the saved configuration"
agent_since="$(vlab::ssh "${ip}" "date '+%Y-%m-%d %H:%M:%S'" | tr -d '\r')"
cut_gen="$(cut "${CUT_OBJECT}")"
sent_at=${SECONDS}
vlab::log "4. generation ${cut_gen} cuts the management path"
cut_seen=0
until ((SECONDS - sent_at > TXN_DEADLINE)); do
  if ! vlab::agent_tls_ok "${ip}"; then
    cut_seen=1
    vlab::log "4. the agent is unreachable $((SECONDS - sent_at))s after the send: the management path is cut"
    break
  fi
  sleep 2
done
((cut_seen)) || vlab::die "the agent stayed reachable; generation ${cut_gen} did not cut the management path"
limit=$((TXN_DEADLINE + TXN_SLACK_AGENT))
until vlab::agent_tls_ok "${ip}" && ! cut_present; do
  ((SECONDS - sent_at <= limit)) ||
    vlab::die "${sw}: ${cut_key} still present or the agent unreachable $((SECONDS - sent_at))s after the send (limit ${limit}s); journal $(txn_journal)"
  sleep 2
done
vlab::log "4. rolled back and reachable again $((SECONDS - sent_at))s after the send (deadline ${TXN_DEADLINE}s, limit ${limit}s)"
vlab::ssh "${ip}" "sudo journalctl -u sonic-operator-agent --since '${agent_since}' --no-pager | grep -q 'rolling back: deadline expired before confirmation'" ||
  vlab::die "${sw}: the native agent did not log a deadline rollback"
vlab::check_saved_config "${ip}" "${saved_cut}" || vlab::die "${sw}: the saved configuration changed during generation ${cut_gen} or its rollback"
! vlab::ssh "${ip}" "grep -qF '${cut_addr}' /etc/sonic/config_db.json" || vlab::die "${sw}: ${cut_addr} is in the saved configuration"
latched "${cut_gen}" "${CUT_OBJECT}"
uncut "${CUT_OBJECT}"

# 5. Rollback by the fleet watchdog alone: the agent is killed once the
# generation is applied and verified, and kept stopped.
vlab::sync_saved_config "${ip}"
saved_kill="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved_kill}" ]] || vlab::die "${sw}: cannot read the saved configuration"
watchdog_since="$(vlab::ssh "${ip}" "date '+%Y-%m-%d %H:%M:%S'" | tr -d '\r')"
# The loop writes its own log: its output is not the SSH session's, which
# ends before the generation is sent.
read -r -d '' killer <<EOF || true
exec >${KILL_LOG} 2>&1
for _ in \$(seq 1 3000); do
  if grep -q '"phase":"Verified"' ${TXN_DIR}/journal.json 2>/dev/null &&
    [ -n "\$(sonic-db-cli CONFIG_DB KEYS '${cut_key}')" ]; then
    systemctl kill --signal=SIGKILL sonic-operator-agent.service
    systemctl stop sonic-operator-agent.service
    echo "killed \$(cut -d' ' -f1 /proc/uptime)"
    echo "cut \$(sonic-db-cli CONFIG_DB KEYS '${cut_key}')"
    exit 0
  fi
  sleep 0.2
done
echo "timeout"
EOF
vlab::ssh "${ip}" "sudo rm -f ${KILL_LOG}; sudo setsid nohup bash -c $(printf '%q' "# vlab-082-kill
${killer}") >/dev/null 2>&1 </dev/null & disown; sleep 1; true"
vlab::ssh "${ip}" "pgrep -f 'vlab-[0]82-kill' >/dev/null" || vlab::die "${sw}: the kill loop does not run"
kill_gen="$(cut "${KILL_OBJECT}")"
sent_at=${SECONDS}
vlab::log "5. generation ${kill_gen} cuts the management path; the agent is killed once it is verified"
cut_seen=0
until ((SECONDS - sent_at > TXN_DEADLINE)); do
  if ! ssh_ok; then
    cut_seen=1
    vlab::log "5. ${sw} is unreachable $((SECONDS - sent_at))s after the send: the management path is cut"
    break
  fi
  sleep 2
done
((cut_seen)) || vlab::die "${sw} stayed reachable; generation ${kill_gen} did not cut the management path"
limit=$((TXN_DEADLINE + TXN_SLACK_WATCHDOG))
until ssh_ok && ! cut_present; do
  ((SECONDS - sent_at <= limit)) ||
    vlab::die "${sw}: not reachable, or ${cut_key} still present, $((SECONDS - sent_at))s after the send (limit ${limit}s)"
  sleep 2
done
rolled_back_after=$((SECONDS - sent_at))
kill_log="$(vlab::ssh "${ip}" "sudo cat ${KILL_LOG} 2>/dev/null" | tr -d '\r')" || true
grep -q '^killed ' <<<"${kill_log}" || vlab::die "${sw}: the agent was not killed: ${kill_log:-no kill log}"
grep -qF "cut ${cut_key}" <<<"${kill_log}" || vlab::die "${sw}: ${cut_key} was not in CONFIG_DB when the agent was killed: ${kill_log}"
# is-active exits non-zero for a stopped unit, which is the expected state.
agent_state="$(vlab::ssh "${ip}" "systemctl is-active sonic-operator-agent" | tr -d '\r')" || true
[[ "${agent_state}" != active && "${agent_state}" != activating ]] ||
  vlab::die "${sw}: the native agent is ${agent_state} again; the rollback was not done without it"
vlab::log "5. rolled back with the agent ${agent_state}, ${rolled_back_after}s after the send (deadline ${TXN_DEADLINE}s, limit ${limit}s)"
vlab::ssh "${ip}" "sudo journalctl -u sonic-operator-host-recovery.service --since '${watchdog_since}' --no-pager | grep -q 'rolling back: deadline expired before confirmation (rollback watchdog)'" ||
  vlab::die "${sw}: the fleet watchdog did not log the rollback"
vlab::check_saved_config "${ip}" "${saved_kill}" || vlab::die "${sw}: the saved configuration changed during generation ${kill_gen} or its rollback"
! vlab::ssh "${ip}" "grep -qF '${cut_addr}' /etc/sonic/config_db.json" || vlab::die "${sw}: ${cut_addr} is in the saved configuration"
vlab::ssh "${ip}" "sudo systemctl start sonic-operator-agent"
vlab::wait_for 120 3 "the native agent on ${sw}" vlab::agent_tls_ok "${ip}" || vlab::die "${sw}: the native agent did not come back"
latched "${kill_gen}" "${KILL_OBJECT}"
uncut "${KILL_OBJECT}"
vlab::wait_for 120 5 "the SwitchArtifact confirmed after the agent's restart" sa_confirmed "${gen2}" ||
  vlab::die "the SwitchArtifact is no longer confirmed: phase $(sa '{.status.recoveryPhase}'), Ready: $(sa '{.status.conditions[?(@.type=="Ready")].message}')"

vlab::log "fleet install passed on ${sw}: FleetHostV2 bootstrap, native agent with transactions, apply, agent rollback and watchdog-only rollback"
