#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Shared settings and helpers for the virtual lab (VLAB). Every script in
# test/vlab sources this file. All settings can be overridden from the
# environment.
#
# The lab itself is the CLOS lab in test/emulation/clos: SONiC-VS switches on
# Clabernetes in the kind cluster clos-lab-kind. VLAB brings it up with that
# lab's scripts and adds the operator, the Switch objects and the scenarios.

VLAB_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${VLAB_DIR}/../.." && pwd)"

# The lab scripts and the TLS material redeploy_agent.sh creates there.
: "${VLAB_LAB_DIR:=${REPO_ROOT}/test/emulation/clos}"
VLAB_TLS_DIR="${VLAB_LAB_DIR}/.lab-tls"
# Topology file in VLAB_LAB_DIR, passed to deploy.sh as CLOS_TOPOLOGY.
# clos-small.clab.yml runs two switches instead of four.
: "${VLAB_TOPOLOGY:=clos.clab.yml}"
# Scratch directory for the manager binary, its kubeconfig and log, and the
# collected artifacts.
: "${VLAB_WORK_DIR:=${TMPDIR:-/tmp}/sonic-vlab}"
# How the lab's switches get their SwitchConfig. up.sh and run.sh need the same
# value.
#   push       the manager dials an agent container on every switch
#              (redeploy_agent.sh).
#   switchlet  every switch enrolls and gets the switchlet and the rollback
#              watchdog from its generated ZTP script. No agent container, no
#              lab TLS material, and no manager flag of push delivery.
# "push" goes away with push delivery.
: "${VLAB_DELIVERY:=push}"
case "${VLAB_DELIVERY}" in
push) ;;
switchlet)
  VLAB_ENROLLMENT=1
  VLAB_ZTP_INSTALL=1
  : "${VLAB_MANAGER_ARGS:=--observe-only=false --enable-switchconfig-compiler --switchconfig-staged-rollout}"
  ;;
*)
  printf 'VLAB_DELIVERY must be push or switchlet: %s\n' "${VLAB_DELIVERY}" >&2
  exit 1
  ;;
esac
# Extra flags for the manager. The default is the manager's own default,
# observe-only; with VLAB_DELIVERY=switchlet it is what the scenarios need.
: "${VLAB_MANAGER_ARGS:=}"
# The manager flags that only act on switches it dials.
VLAB_PUSH_FLAGS="--deliver-switchconfig --switchconfig-ownership --switchconfig-recovery-on-switch --allow-network-config --allow-host-config --allow-breakout --allow-frr-migration --allow-artifacts --allow-authoritative-vlans --allow-traffic-policy --allow-redundancy"
if [[ "${VLAB_DELIVERY}" == switchlet ]]; then
  for _vlab_flag in ${VLAB_PUSH_FLAGS}; do
    if [[ " ${VLAB_MANAGER_ARGS} " == *" ${_vlab_flag} "* || " ${VLAB_MANAGER_ARGS} " == *" ${_vlab_flag}="* ]]; then
      printf 'VLAB_DELIVERY=switchlet runs the manager without push delivery: remove %s from VLAB_MANAGER_ARGS\n' "${_vlab_flag}" >&2
      exit 1
    fi
  done
fi

: "${VLAB_SSH_USER:=admin}"
: "${VLAB_SSH_PASSWORD:=admin}"
: "${VLAB_CONVERGE_TIMEOUT:=600}"
# 1 runs switch enrollment for the switchlet scenarios (050, 060, 070):
# up.sh applies the manager's and the CSR approver's RBAC
# (config/default, config/switchconfig, config/enrollment,
# config/switch-access), runs the CSR approver as a second process under its
# own ServiceAccount, and runs the manager under its ServiceAccount with
# enrollment, generated ZTP and the provisioning server on the kind network's
# gateway address. The manager with --enable-enrollment refuses to run with
# the cluster-admin kubeconfig. Off by default.
: "${VLAB_ENROLLMENT:=}"
# Port of the provisioning server (ZTP and enrollment) with VLAB_ENROLLMENT=1.
: "${VLAB_PROVISIONING_PORT:=18090}"
# 1 makes the generated ZTP script install the switchlet and the rollback
# watchdog, built from this checkout. Needs VLAB_ENROLLMENT=1. Set by
# VLAB_DELIVERY=switchlet; with VLAB_DELIVERY=push only 095-ztp-install,
# 096-first-boot, 097-reprovision and 099-switchlet-upgrade use it, each run
# alone. up.sh serves the binaries on the kind network's gateway address at
# VLAB_ARTIFACT_PORT.
: "${VLAB_ZTP_INSTALL:=}"
: "${VLAB_ARTIFACT_PORT:=18091}"
# 1, with VLAB_ZTP_INSTALL=1, also installs the artifact supervisor and lets
# the cluster upgrade the switchlet (099-switchlet-upgrade).
: "${VLAB_SWITCHLET_UPGRADE:=}"
# Lifetime of enrolled switch certificates with VLAB_ENROLLMENT=1, so that
# the rotation scenario sees a renewal within minutes. The product default
# is 30 days; 10m is the shortest the signer accepts.
: "${VLAB_CERT_LIFETIME:=10m}"

# The transaction journal directories vlab::sync_saved_config checks and locks
# before it saves: the lab agents' (redeploy_agent.sh, install_watchdog.sh)
# and that of the switchlet its ZTP script installs, and of 082. One that does
# not exist on a switch is skipped; add the directory of an agent that keeps its
# journal elsewhere.
: "${VLAB_TXN_DIRS:=/var/lib/sonic-operator-txn /host/sonic-operator-transaction-journal}"
# Seconds it waits for a transaction in flight to be confirmed or rolled back.
# A transaction's deadline is 60 s by default.
: "${VLAB_TXN_SETTLE_WAIT:=180}"

# Fixed by the lab scripts.
VLAB_KIND_CLUSTER="clos-lab-kind"
VLAB_KUBE_CONTEXT="kind-${VLAB_KIND_CLUSTER}"
VLAB_NAMESPACE="c9s-clos"
VLAB_AGENT_PORT="57400"
VLAB_AGENT_CONTAINER="switch-operator-agent"
VLAB_TLS_SERVER_NAME="sonic-agent"
# up.sh puts this label on the Switch objects of the lab's switches.
VLAB_SWITCH_LABEL="vlab.sonic.k8c.io/lab=clos"

# The scripts that source this file use these.
# shellcheck disable=SC2034
{
  VLAB_ARTIFACTS_DIR="${VLAB_WORK_DIR}/artifacts"
  VLAB_KUBECONFIG="${VLAB_WORK_DIR}/kubeconfig"
  VLAB_MANAGER_BIN="${VLAB_WORK_DIR}/manager"
  VLAB_MANAGER_PID="${VLAB_WORK_DIR}/manager.pid"
  VLAB_MANAGER_LOG="${VLAB_WORK_DIR}/manager.log"
  VLAB_MANAGER_HEALTH_ADDR="127.0.0.1:18081"
  # With VLAB_ENROLLMENT=1: the ServiceAccount kubeconfigs of the manager and
  # the CSR approver (they hold bearer tokens; never copied to artifacts),
  # the approver's pid and log, and the addresses the scenarios need.
  VLAB_MANAGER_SA_KUBECONFIG="${VLAB_WORK_DIR}/manager-sa.kubeconfig"
  VLAB_APPROVER_KUBECONFIG="${VLAB_WORK_DIR}/approver-sa.kubeconfig"
  VLAB_APPROVER_PID="${VLAB_WORK_DIR}/approver.pid"
  VLAB_APPROVER_LOG="${VLAB_WORK_DIR}/approver.log"
  VLAB_APPROVER_HEALTH_ADDR="127.0.0.1:18083"
  VLAB_ENROLLMENT_ENV="${VLAB_WORK_DIR}/enrollment.env"
  VLAB_ARTIFACT_PID="${VLAB_WORK_DIR}/ztp-artifacts.pid"
  # The VLAB_DELIVERY the lab was brought up with; run.sh compares.
  VLAB_DELIVERY_FILE="${VLAB_WORK_DIR}/delivery"
}

# Exit code a scenario uses to report that it was skipped.
VLAB_SKIP_CODE=77
# Exit code a scenario uses when its cleanup left the lab unclean (backups
# kept, an agent stopped, objects left): run.sh then starts no further
# scenario. A line containing "LEFT ON " in the scenario's cleanup report,
# scenarios/NAME-cleanup.log in the artifacts, has the same effect, whatever
# the exit code. See "Scenarios" in README.md.
# shellcheck disable=SC2034 # used by run.sh and the scenarios
VLAB_UNCLEAN_CODE=78

# run.sh runs every scenario under timeout(1), which ends it with SIGTERM.
# Without a trap bash runs the scenario's EXIT trap with the status of the
# last command, often 0, and the cleanup would take the timeout for a pass
# and skip its diagnostics. With this trap the EXIT trap sees 143. bash runs
# the trap once the command in the foreground returns (vlab::ssh has a
# keepalive for that), and run.sh kills the scenario if it still runs
# VLAB_SCENARIO_KILL_AFTER seconds after the SIGTERM.
if [[ "$0" == */scenarios/*.sh ]]; then
  trap 'exit 143' TERM
fi

vlab::log() {
  printf '[vlab %s] %s\n' "$(date -u +%H:%M:%S)" "$*" >&2
}

vlab::die() {
  vlab::log "ERROR: $*"
  exit 1
}

# vlab::skip REASON marks the calling scenario as skipped.
vlab::skip() {
  vlab::log "SKIP: $*"
  exit "${VLAB_SKIP_CODE}"
}

# vlab::switchlet_lab succeeds if every switch of the lab runs the switchlet
# that its ZTP script installed.
vlab::switchlet_lab() { [[ "${VLAB_DELIVERY}" == switchlet ]]; }

# vlab::push_only REASON skips a scenario that only push delivery can run.
vlab::push_only() {
  ! vlab::switchlet_lab || vlab::skip "VLAB_DELIVERY=switchlet: $*"
}

vlab::require() {
  local missing=()
  local tool
  for tool in "$@"; do
    command -v "${tool}" >/dev/null 2>&1 || missing+=("${tool}")
  done
  if ((${#missing[@]} > 0)); then
    vlab::die "missing required tools: ${missing[*]}"
  fi
}

# kubectl always talks to the lab cluster, whatever the current context is.
kubectl() {
  command kubectl --context "${VLAB_KUBE_CONTEXT}" "$@"
}

vlab::cluster_exists() {
  grep -qx "${VLAB_KIND_CLUSTER}" <<<"$(kind get clusters 2>/dev/null)"
}

# vlab::wait_for TIMEOUT_SECONDS INTERVAL_SECONDS DESCRIPTION COMMAND...
# Runs COMMAND until it succeeds or TIMEOUT_SECONDS have passed.
vlab::wait_for() {
  local timeout="$1" interval="$2" what="$3"
  shift 3
  local deadline=$((SECONDS + timeout))
  until "$@"; do
    if ((SECONDS >= deadline)); then
      vlab::log "timed out after ${timeout}s waiting for ${what}"
      return 1
    fi
    sleep "${interval}"
  done
}

# vlab::switch_services prints the names of the lab's SONiC services, which
# are also the names of their Switch objects (sonic-leaf1, ...).
vlab::switch_services() {
  kubectl get -n "${VLAB_NAMESPACE}" svc -o jsonpath='{.items[*].metadata.name}' 2>/dev/null |
    tr ' ' '\n' | grep '^sonic-' | grep -v -- '-vx$' | sort
}

# vlab::switch_ip NAME prints the load-balancer address of a SONiC service.
vlab::switch_ip() {
  kubectl get -n "${VLAB_NAMESPACE}" svc "$1" -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null
}

# vlab::ssh IP COMMAND... runs COMMAND on the switch at IP. The keepalive ends
# the session about a minute after the switch stopped answering. Without it,
# ssh to a hung VM waits forever: run.sh's timeout ends the scenario with
# SIGTERM, but bash runs the scenario's TERM trap only once the ssh in the
# foreground has returned.
vlab::ssh() {
  local ip="$1"
  shift
  sshpass -p "${VLAB_SSH_PASSWORD}" ssh \
    -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null \
    -o LogLevel=ERROR \
    -o ConnectTimeout=10 \
    -o ServerAliveInterval=15 \
    -o ServerAliveCountMax=4 \
    "${VLAB_SSH_USER}@${ip}" "$@"
}

# vlab::sync_saved_config IP saves the running configuration of the switch at
# IP when it differs from /etc/sonic/config_db.json. A confirmed transaction
# saves the whole running configuration, and the manager can deliver one
# SwitchConfig generation in more than one transaction. A difference left
# behind by the lab deployment or an earlier scenario would then reach
# config_db.json through an earlier transaction of the generation under test,
# and a check that the saved configuration did not change could not tell the
# two apart.
#
# It never saves while a SwitchConfig transaction is in flight: the change is
# not confirmed yet, and a rollback would not take it out of config_db.json
# again. The check, the comparison and the save run on the switch under the
# locks (.lock) of the transaction journals in VLAB_TXN_DIRS, which the
# engine and the rollback watchdog hold around every journal write, so none
# can begin in between. A journal with an entry gets VLAB_TXN_SETTLE_WAIT
# seconds to be confirmed or rolled back. After that, or if a journal cannot
# be read, it names the reason, saves nothing and fails. A switch without any
# of the directories has no transactions and is only compared and saved. The
# script ignores SIGHUP and SIGPIPE: the end of its ssh session does not cut
# a save short or release the locks before it is finished.
vlab::sync_saved_config() {
  local ip="$1"
  # shellcheck disable=SC2086 # VLAB_TXN_DIRS is a list
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "${ip}" "${VLAB_TXN_SETTLE_WAIT}" ${VLAB_TXN_DIRS})" >&2 <<'EOF'
import fcntl, json, os, signal, subprocess, sys, time
signal.signal(signal.SIGHUP, signal.SIG_IGN)
signal.signal(signal.SIGPIPE, signal.SIG_IGN)
ip, wait, dirs = sys.argv[1], int(sys.argv[2]), sys.argv[3:]
saved_path = "/etc/sonic/config_db.json"

def say(text):
    # The session may be gone; the work goes on.
    try:
        print(text, flush=True)
    except OSError:
        pass

def refuse(why):
    say("ERROR: %s: %s; the running configuration was not saved" % (ip, why))
    os._exit(1)

def in_flight(d):
    """The phase of the transaction in d's journal, or None."""
    path = os.path.join(d, "journal.json")
    try:
        with open(path) as f:
            journal = json.load(f)
        # Only what the engine writes counts as "no transaction".
        if journal["version"] != 1:
            raise ValueError("unknown version %s" % journal["version"])
        entry = journal.get("entry")
        return str(entry.get("phase")) if entry else None
    except FileNotFoundError:
        return None
    except Exception as e:
        refuse("cannot read the transaction journal %s (%s: %s)" % (path, type(e).__name__, e))

def take_locks():
    """Every journal's lock, and why not all could be taken or are idle."""
    held = []
    for d in dirs:
        if not os.path.lexists(d):
            continue
        path = os.path.join(d, ".lock")
        try:
            fd = os.open(path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
        except OSError as e:
            refuse("cannot open the transaction journal lock %s (%s)" % (path, e.strerror))
        held.append(fd)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return held, "the transaction journal lock %s is held" % path
        phase = in_flight(d)
        if phase:
            return held, "a SwitchConfig transaction is in flight in %s/journal.json (%s)" % (d, phase)
    return held, None

end = time.monotonic() + wait
told = False
while True:
    held, busy = take_locks()
    if not busy:
        break
    for fd in held:
        os.close(fd)
    if time.monotonic() >= end:
        refuse("%s, still after %ds. Let it be confirmed or rolled back (sonic-operator-host-recovery.timer rolls it back after its deadline) before saving" % (busy, wait))
    if not told:
        say("%s: %s; waiting up to %ds before saving" % (ip, busy, wait))
        told = True
    time.sleep(1)

# The locks stay held until this process ends.
r = subprocess.run(["sonic-cfggen", "-d", "--print-data"], stdout=subprocess.PIPE)
if r.returncode != 0:
    refuse("sonic-cfggen failed (exit %d)" % r.returncode)
running = json.loads(r.stdout)
try:
    with open(saved_path) as f:
        saved = json.load(f)
except (OSError, ValueError) as e:
    say("%s: cannot read %s (%s)" % (ip, saved_path, type(e).__name__))
    saved = {}
if running == saved:
    sys.exit(0)
say("%s: the running configuration differs from config_db.json; saving it" % ip)
# Which keys differ, without their values, which can be secrets.
def keys(d):
    return {(t, k): v for t, rows in d.items() for k, v in (rows.items() if isinstance(rows, dict) else [("", rows)])}
a, b = keys(saved), keys(running)
diff = [k for k in sorted(set(a) | set(b), key=str) if a.get(k) != b.get(k)]
for k in diff[:30]:
    say("%s %s" % ("  only running:" if k not in a else "  only saved:" if k not in b else "  differs:", "|".join(k)))
say("  %d keys differ" % len(diff))
r = subprocess.run(["config", "save", "-y"], stdout=subprocess.DEVNULL)
if r.returncode != 0:
    say("ERROR: %s: config save failed (exit %d); config_db.json may be incomplete" % (ip, r.returncode))
    sys.exit(1)
EOF
}

# vlab::saved_config_sum IP [COPY] prints the checksum of config_db.json once
# no save is in progress, and keeps what it read in the file COPY on the
# switch. "config save" first empties the file, then writes the export, then
# writes it again sorted: a checksum taken meanwhile differs from the one of
# the finished file although the configuration did not change. The manager can
# deliver a generation more than once, so a save can still run after the
# scenario that caused it ended.
vlab::saved_config_sum() {
  vlab::ssh "$1" "sudo python3 - ${2:-}" <<'EOF'
import hashlib, json, os, sys, time
path = "/etc/sonic/config_db.json"
end = time.monotonic() + 60
while time.monotonic() < end:
    with open(path, "rb") as f:
        data = f.read()
        before = os.fstat(f.fileno()).st_mtime_ns
    time.sleep(5)
    if os.stat(path).st_mtime_ns != before:
        continue
    try:
        json.loads(data)
    except ValueError:
        continue
    if len(sys.argv) > 1:
        with open(os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "wb") as f:
            f.write(data)
    print(hashlib.sha256(data).hexdigest())
    sys.exit(0)
sys.exit(path + " is not a finished file after 60s")
EOF
}

# vlab::keep_saved_config IP keeps a copy of config_db.json on the switch and
# prints its checksum, for vlab::check_saved_config.
vlab::keep_saved_config() {
  vlab::saved_config_sum "$1" /root/vlab-saved-before.json | tr -d '\r'
}

# vlab::check_saved_config IP SUM fails if config_db.json is not the file that
# vlab::keep_saved_config kept. It logs when the file was written and which
# fields differ, without their values, because they can be secrets.
vlab::check_saved_config() {
  local ip="$1" before="$2" now
  now="$(vlab::saved_config_sum "${ip}" | tr -d '\r')" || true
  if [[ -z "${now}" ]]; then
    vlab::log "${ip}: cannot read config_db.json"
    return 1
  fi
  [[ "${now}" == "${before}" ]] && return 0
  vlab::ssh "${ip}" "sudo python3 -" <<'EOF' || true
import datetime, json, os
def flat(path):
    with open(path) as f:
        d = json.load(f)
    return {(t, k, n): v for t, rows in d.items() for k, r in rows.items()
            for n, v in (list(r.items()) if isinstance(r, dict) else [("", r)]) + [("<row>", "")]}
old, new = "/root/vlab-saved-before.json", "/etc/sonic/config_db.json"
for p in (old, new):
    st = os.stat(p)
    print(p, "written", datetime.datetime.fromtimestamp(st.st_mtime), "size", st.st_size)
print("now", datetime.datetime.now())
a, b = flat(old), flat(new)
diff = sorted(k for k in a.keys() | b.keys() if a.get(k) != b.get(k))
for k in diff[:40]:
    print("added" if k not in a else "removed" if k not in b else "changed", "|".join(map(str, k)))
print(len(diff), "fields differ" if diff else "fields differ: same content, other formatting or order")
EOF
  return 1
}

# vlab::agent_tls_ok IP checks that the agent at IP presents a certificate from
# the CA in VLAB_TLS_DIR for VLAB_TLS_SERVER_NAME.
vlab::agent_tls_ok() {
  local ip="$1"
  [[ -s "${VLAB_TLS_DIR}/ca.crt" && -s "${VLAB_TLS_DIR}/client.crt" ]] || return 1
  timeout 20 openssl s_client -connect "${ip}:${VLAB_AGENT_PORT}" \
    -CAfile "${VLAB_TLS_DIR}/ca.crt" \
    -cert "${VLAB_TLS_DIR}/client.crt" -key "${VLAB_TLS_DIR}/client.key" \
    -verify_hostname "${VLAB_TLS_SERVER_NAME}" -verify_return_error \
    -alpn h2 </dev/null >/dev/null 2>&1
}

# vlab::pid_running PIDFILE succeeds while the process in PIDFILE runs.
vlab::pid_running() {
  [[ -s "$1" ]] && kill -0 "$(cat "$1")" 2>/dev/null
}

# vlab::stop_pid PIDFILE WHAT stops the process in PIDFILE.
vlab::stop_pid() {
  local pidfile="$1" what="$2"
  if vlab::pid_running "${pidfile}"; then
    vlab::log "stopping ${what} (pid $(cat "${pidfile}"))"
    kill "$(cat "${pidfile}")" 2>/dev/null || true
    local _
    for _ in $(seq 1 20); do
      vlab::pid_running "${pidfile}" || break
      sleep 1
    done
  fi
  rm -f "${pidfile}"
}

vlab::manager_running() {
  vlab::pid_running "${VLAB_MANAGER_PID}"
}

vlab::stop_manager() {
  vlab::stop_pid "${VLAB_MANAGER_PID}" manager
}

vlab::stop_approver() {
  vlab::stop_pid "${VLAB_APPROVER_PID}" "CSR approver"
}

vlab::stop_artifact_server() {
  vlab::stop_pid "${VLAB_ARTIFACT_PID}" "ZTP artifact server"
}

# vlab::kind_gateway prints the IPv4 gateway of the kind Docker network: the
# host's address as the switches reach it.
vlab::kind_gateway() {
  local gw
  gw="$(docker network inspect kind 2>/dev/null |
    jq -r '[.[0].IPAM.Config[] | select((.Subnet // "") | test("^[0-9.]+/")) | .Gateway // empty][0] // empty')"
  if [[ -z "${gw}" ]]; then
    # Some Docker versions do not report the gateway: take the bridge's own
    # IPv4 address.
    local id
    id="$(docker network inspect kind -f '{{.Id}}' 2>/dev/null)"
    gw="$(ip -4 -o addr show dev "br-${id:0:12}" 2>/dev/null | awk '{sub(/\/.*/, "", $4); print $4; exit}')"
  fi
  [[ -n "${gw}" ]] || return 1
  printf '%s\n' "${gw}"
}

# vlab::apiserver_address prints the kind control plane's address on the kind
# network. Its kube-apiserver certificate names it (kubeadm adds the
# advertise address), so the switches can verify it.
vlab::apiserver_address() {
  docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "${VLAB_KIND_CLUSTER}-control-plane" 2>/dev/null
}
