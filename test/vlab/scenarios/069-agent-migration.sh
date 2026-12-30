#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: a switch moves from the agent of v0.2.0-beta.1 to the switchlet of
# this checkout, without a reinstallation (sonic-operator-switchlet migrate).
#
# The lab leaf loses its switchlet, as in a reinstallation, and gets the old
# agent from the real release: its manager and CSR approver run against a kind
# cluster of their own (vlab-beta1), so that they do not touch the lab's
# objects, and the release's generated ZTP script installs its agent, watchdog
# and artifact supervisor. The old agent enrolls there and applies and saves a
# VRF.
#
# 1. The migration is killed at every step (units stopping, archive being
#    written, files being removed), and restored each time. A restore is killed
#    at both of its steps and repeated. The old agent is connected again after
#    each. Afterwards it still applies a change.
# 2. The generated ZTP script of this checkout refuses the switch with the old
#    agent and changes nothing.
# 3. One migration is killed at every step and continued each time. In the
#    middle, once a file has been removed, the switch is reset (sysrq b)
#    instead: after the boot the phase is still Removing, no agent runs, and the
#    ZTP script refuses the switch again.
#    spec.baseConfiguration.breakouts of the Switch was changed before this
#    migration, for a port that the switch could break out. The ZTP script
#    refuses that on the migrated switch, because a switchlet ran on it, and the
#    ports and both configurations stay. SONiC-VS has no platform files for a
#    breakout, so the scenario installs them for this check, with the
#    BREAKOUT_CFG row they need, and takes them away afterwards.
# 4. Without the breakout the ZTP script installs the switchlet, which enrolls with manual approval:
#    the key of the approved request is the one on the switch. A restore is
#    refused now.
# 5. The VRFs are declared in the lab's cluster and adopted, and the switch
#    reboots: the switchlet is connected and the VRFs are Ready.
#
# After each of these the running and the saved configuration are the ones from
# before.
#
# What the scenario cannot put back is named in LEFT ON lines of
# scenarios/agent-migration-cleanup.log in the artifacts, and it exits
# VLAB_UNCLEAN_CODE.
#
# vlab-scenario-timeout: 5400
# vlab-scenario-kill-after: 1200

# A && B || fail is meant: fail exits. check_running_config takes tables to
# leave out, and none are.
# shellcheck disable=SC2015,SC2119

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"
# shellcheck source=test/vlab/hostconfig.sh
source "${VLAB_DIR}/hostconfig.sh"

: "${VLAB_REBOOT_WAIT:=600}"
# The old release: its commit and the digests of its binaries.
BETA_VERSION="v0.2.0-beta.1"
BETA_COMMIT="14addc780af21d721513f15b2ea68ea9142b6a32"
BETA_REPO="https://github.com/kubermatic-labs/sonic-operator"
declare -A BETA_SHA256=(
  [agent]=b47cf75b87ed43fe1ab61427b1fe5bbaead8a4a63ec5ad5ff4c9bc93aa6e5933
  [controller]=240e11565aae063fbbfd41544933358d679cbbd9c29cc058dfe84e85da2bc250
  [supervisor]=1cfdde54acbb5790d7073e6c5967f5ed6eab2cb2bb8fdb730cff978ae6bac067
  [watchdog]=5f3811352f5b81b564a99572dfb8f61db8b97767f0c065098125068a19554434
)
BETA_PROVISIONING_PORT=18092
BETA_DIR="${VLAB_WORK_DIR}/beta1"
BETA_UNIT="sonic-operator-agent.service"
# What the old release has on a switch and the new one does not.
OLD_FILES="/usr/local/sbin/sonic-operator-agent /etc/systemd/system/${BETA_UNIT} /etc/sonic-operator-agent /host/sonic-operator-vlan-journal /host/sonic-operator-breakout-journal /host/sonic-operator-artifact-content"
STATE="/host/sonic-operator-agent-migration"
MIGRATE="/root/vlab-069-switchlet"
P="vlab-069"
VRF_A="Vrf069a"
VRF_B="Vrf069b"
MARKER="/host/sonic-operator-agent-migrated"

sl::require_leaf
vlab::require git kind curl docker openssl
# shellcheck disable=SC2034 # hostconfig.sh uses it
ip="${SL_IP}"
gateway="$(vlab::kind_gateway)" || vlab::die "cannot find the kind network's gateway address"

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/agent-migration-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
unclean=""
installed=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $1"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$1" >>"${REPORT}"
}

# on_leaf COMMAND runs a command that only reads, or that may run twice: it is
# repeated if the ssh session broke off (255).
on_leaf() {
  local out rc try
  for try in 1 2 3 4; do
    rc=0
    out="$(vlab::ssh "${SL_IP}" "$@" </dev/null 2>&1)" || rc=$?
    ((rc == 255 && try < 4)) || break
    sleep 5
  done
  [[ -z "${out}" ]] || printf '%s\n' "${out//$'\r'/}"
  return "${rc}"
}

# old COMMAND... runs a helper of the lab against the old release.
# shellcheck disable=SC2034 # the helpers use them
old() {
  local VLAB_KUBE_CONTEXT="kind-${VLAB_BETA_CLUSTER}" SL_UNIT="${BETA_UNIT}" VLAB_MANAGER_LOG="${BETA_DIR}/manager.log"
  local VLAB_PROVISIONING_URL="http://${gateway}:${BETA_PROVISIONING_PORT}"
  "$@"
}

fail() {
  on_leaf "sudo journalctl --no-pager -o short -b -n 60 -u ${BETA_UNIT} -u ${SL_UNIT} -u sonic-operator-host-recovery.service -u sonic-operator-artifact-supervisor.service" >&2 || true
  on_leaf "sudo ls -la ${STATE} /host /var/lib/sonic-operator" >&2 || true
  vlab::die "$*"
}

stop_old_release() {
  vlab::stop_pid "${BETA_DIR}/manager.pid" "the manager of ${BETA_VERSION}"
  vlab::stop_pid "${BETA_DIR}/approver.pid" "the CSR approver of ${BETA_VERSION}"
  kind delete cluster --name "${VLAB_BETA_CLUSTER}" >/dev/null 2>&1
}

remove_vrfs() {
  local v
  for v in "${VRF_A}" "${VRF_B}"; do
    sl::vrf_absent "${SL_IP}" "${v}" || on_leaf "sudo config vrf del ${v}" >/dev/null || true
    sl::vrf_absent "${SL_IP}" "${v}" || return 1
  done
}

cdb() { on_leaf "sonic-db-cli CONFIG_DB $*"; }
# breakable makes the leaf one that could break out PORT; unbreakable takes
# that back.
breakable() {
  installed=yes
  vlab::ssh "${SL_IP}" "sudo python3 - $(printf '%q ' "${dev}" "${hwsku}" "${port}" "${lanes}" "${index}" "${mode}")" <<'EOF'
import json, os, sys
dev, hwsku, port, lanes, index, mode = sys.argv[1:]
os.makedirs(os.path.join(dev, hwsku), exist_ok=True)
with open(os.path.join(dev, "platform.json"), "w") as f:
    json.dump({"interfaces": {port: {"index": ",".join([index] * 4), "lanes": lanes, "breakout_modes": {
        mode: ["vlab1"], "4x25G": ["vlab1a", "vlab1b", "vlab1c", "vlab1d"]}}}}, f)
with open(os.path.join(dev, hwsku, "hwsku.json"), "w") as f:
    json.dump({"interfaces": {port: {"default_brkout_mode": mode}}}, f)
EOF
  cdb HSET "'BREAKOUT_CFG|${port}'" brkout_mode "'${mode}'" >/dev/null
  vlab::sync_saved_config "${SL_IP}"
}
unbreakable() {
  [[ -n "${installed}" ]] || return 0
  on_leaf "sudo rm -f '${dev:?}/platform.json' '${dev:?}/${hwsku:?}/hwsku.json'" &&
    cdb DEL "'BREAKOUT_CFG|${port}'" >/dev/null &&
    [[ -z "$(cdb KEYS "'BREAKOUT_CFG|*'")" ]] &&
    vlab::sync_saved_config "${SL_IP}" && installed=""
}
no_breakouts() {
  [[ -z "$(sl::switch_field "${SL_SW}" '{.spec.baseConfiguration}')" ]] ||
    kubectl patch switch "${SL_SW}" --type=json -p '[{"op": "remove", "path": "/spec/baseConfiguration"}]' >/dev/null
}

cleanup() {
  local rc=$?
  trap '' TERM INT HUP PIPE
  set +e
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  on_leaf "sudo journalctl --no-pager -u ${BETA_UNIT} -u ${SL_UNIT} -u sonic-operator-host-recovery.service -u sonic-operator-artifact-supervisor.service" \
    >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/agent-migration.log"
  stop_old_release
  no_breakouts || left "spec.baseConfiguration of its Switch. Manual step: kubectl edit switch ${SL_SW}"
  unbreakable || left "platform.json and hwsku.json in ${dev}, or BREAKOUT_CFG|${port}. Manual step on the switch: sudo rm ${dev}/platform.json ${dev}/${hwsku}/hwsku.json; sonic-db-cli CONFIG_DB DEL 'BREAKOUT_CFG|${port}'; sudo config save -y"
  kubectl delete switchvrf "${P}-a" "${P}-b" --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl patch switch "${SL_SW}" --type=merge -p '{"spec":{"enrollment":{"approval":"Automatic"}}}' >/dev/null
  if ! on_leaf "test ! -e /usr/local/sbin/sonic-operator-agent -a ! -e /etc/systemd/system/${BETA_UNIT}" >/dev/null ||
    ! vlab::wait_for 120 5 "the switchlet on ${SL_SW}" sl::switchlet_ok; then
    vlab::log "${SL_SW}: taking the old agent off and installing the switchlet again"
    on_leaf "if [ -e /etc/systemd/system/${BETA_UNIT} ]; then sudo systemctl disable --now ${BETA_UNIT}; fi"
    # In a subshell: a failure ends only that. With a transaction in flight
    # sl::uninstall removes nothing and fails.
    (
      set -e
      SL_INSTALLED_STATE="${SL_INSTALLED_STATE} ${OLD_FILES} ${STATE} ${MARKER}"
      sl::first_boot
    )
    # shellcheck disable=SC2181 # an if would switch off the set -e above
    [[ $? == 0 ]] ||
      left "files of the old agent, or no working switchlet. Manual step: recreate the lab"
  fi
  # The old agent created the VRFs, so the switchlet leaves them on the switch
  # when their objects go.
  if ! vlab::wait_for 180 5 "the scenario's VRFs to go from ${SL_SW}" remove_vrfs || ! vlab::sync_saved_config "${SL_IP}"; then
    left "VRF|${VRF_A} or VRF|${VRF_B}. Manual step on the switch: sudo config vrf del ${VRF_A}; sudo config vrf del ${VRF_B}; sudo config save -y"
  fi
  on_leaf "sudo rm -rf ${MIGRATE} ${STATE} ${MARKER} /var/lib/sonic-operator/agent-migration /root/vlab-running.json /root/vlab-saved-before.json"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}

# keep keeps the running and the saved configuration; unchanged WHAT fails if
# one of them is another now. config_db.json may have been written again with
# the same content.
keep() {
  keep_running_config
  saved="$(vlab::keep_saved_config "${SL_IP}")"
  [[ -n "${saved}" ]] || vlab::die "${SL_SW}: cannot read the saved configuration"
}
same_saved() {
  on_leaf "sudo python3 -c 'import json, sys
a, b = (json.load(open(f)) for f in sys.argv[1:])
sys.exit(a != b)' /root/vlab-saved-before.json /etc/sonic/config_db.json"
}
unchanged() {
  check_running_config || fail "$1: the running configuration changed"
  # A second look: a save writes the file more than once.
  if ! same_saved && ! { sleep 10 && same_saved; }; then
    vlab::check_saved_config "${SL_IP}" "${saved}" || true
    fail "$1: the saved configuration changed"
  fi
}

# migrate ARGS... runs the migration command and prints what it says.
migrate() { on_leaf "sudo ${MIGRATE} migrate $*"; }
phase() {
  on_leaf "if sudo test -e ${STATE}/state.json; then sudo python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))[\"phase\"])' ${STATE}/state.json; else echo none; fi"
}
# units prints the state of the old and of the new agent, and whether they start
# at boot.
units() {
  on_leaf "for u in ${BETA_UNIT} ${SL_UNIT}; do systemctl is-active \$u || true; if systemctl is-enabled --quiet \$u 2>/dev/null; then echo enabled; else echo off; fi; done" | paste -sd' '
}

# interrupt COMMAND POINT [reset] runs "migrate COMMAND" on the leaf and stops
# it at POINT, with SIGKILL or by resetting the switch. The command is fast, so
# a run that ended before it was stopped is undone and tried again.
interrupt() {
  local command="$1" point="$2" how="${3:-kill}" undo=run out try
  if [[ "${command}" == run ]]; then undo=restore; fi
  for try in 1 2 3 4 5 6; do
    out="$(vlab::ssh "${SL_IP}" "sudo python3 - '${MIGRATE}' '${command}' '${point}' '${how}' '${STATE}'" <<'EOF' 2>&1
import json, os, subprocess, sys
binary, command, point, how, state = sys.argv[1:]
def phase():
    try:
        with open(state + "/state.json") as f:
            return json.load(f)["phase"]
    except (OSError, ValueError, KeyError):
        return ""
timer = "/etc/systemd/system/sonic-operator-host-recovery.timer"
hit = {
    "stopping": lambda: phase() == "Stopping",
    "archiving": lambda: os.path.exists(state + "/archive/etc"),
    "removing": lambda: phase() == "Removing",
    "removed": lambda: not os.path.exists(timer) and phase() == "Removing",
    "restoring": lambda: phase() == "Restoring",
    "putback": lambda: os.path.exists(timer) and phase() == "Restoring",
}[point]
p = subprocess.Popen([binary, "migrate", command], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
while p.poll() is None and not hit():
    pass
if p.poll() is None:
    if how == "reset":
        with open("/proc/sysrq-trigger", "w") as f:
            f.write("b")
    p.kill()
text = p.communicate()[0].decode()
print("killed" if p.returncode == -9 else "ended %d: %s" % (p.returncode, text))
EOF
    )" || true
    out="${out//$'\r'/}"
    if [[ "${how}" == reset && "${out}" != *"ended "* ]]; then
      return 0 # The session ended with the switch.
    fi
    if [[ "${out}" == killed ]]; then
      vlab::log "${SL_SW}: migrate ${command} killed at ${point}, phase $(phase)"
      return 0
    fi
    [[ "${out}" == "ended 0:"* ]] || fail "migrate ${command} failed before ${point}: ${out}"
    vlab::log "${SL_SW}: migrate ${command} ended before it was stopped at ${point} (try ${try})"
    migrate "${undo}" >/dev/null || fail "migrate ${undo} after try ${try} failed"
  done
  fail "migrate ${command} was never stopped at ${point}"
}

# old_agent_back WHAT waits until the old agent runs as before and is connected.
old_agent_back() {
  local since
  since="$(date +%s)"
  [[ "$(units)" == "active enabled inactive off" ]] || fail "$1: units are $(units)"
  on_leaf "sudo test ! -e ${STATE}" || fail "$1: ${STATE} is left"
  # shellcheck disable=SC2329 # called by vlab::wait_for
  renewed() {
    local at
    at="$(old kubectl get lease -n "${SL_NAMESPACE}" "${SL_SW}" -o jsonpath='{.spec.renewTime}' 2>/dev/null)"
    [[ -n "${at}" ]] && (($(date -u -d "${at}" +%s) > since))
  }
  vlab::wait_for 120 3 "$1: the old agent to renew its Lease" renewed || fail "$1: the old agent is not connected"
  unchanged "$1"
  vlab::log "$1: the old agent is connected"
}

# ztp_refused WHAT runs the generated ZTP script of this checkout, which has to
# refuse the switch.
ztp_refused() {
  local out before
  before="$(units)"
  if out="$(sl::run_ztp "${gen}" 2>&1)"; then
    fail "$1: the ZTP script did not refuse the switch: ${out}"
  fi
  [[ "${out}" == *"sonic-operator-switchlet migrate check"* ]] || fail "$1: the ZTP script failed for another reason: ${out}"
  [[ "$(units)" == "${before}" ]] || fail "$1: the ZTP script changed the units from ${before} to $(units)"
  on_leaf "test ! -e ${SL_BINARY}" || fail "$1: the ZTP script installed the switchlet"
  unchanged "$1"
  vlab::log "$1: the ZTP script refuses the switch"
}

boot_id() { on_leaf "cat /proc/sys/kernel/random/boot_id"; }
# wait_booted OLD waits until the leaf runs another boot than OLD, SONiC has
# loaded its configuration, and it has configured the management interface, which
# cuts ssh sessions.
wait_booted() {
  # shellcheck disable=SC2329 # called by vlab::wait_for
  booted() {
    local state
    state="$(vlab::ssh "${SL_IP}" "bash -s" <<'EOF' 2>/dev/null
cat /proc/sys/kernel/random/boot_id
sonic-db-cli CONFIG_DB GET CONFIG_DB_INITIALIZED
u=interfaces-config.service
[ "$(systemctl show -p ExecMainExitTimestampMonotonic --value "$u")" != 0 ] && [ "$(systemctl show -p ActiveState --value "$u")" != activating ] && echo network
EOF
    )" || return 1
    [[ "$(tr -d '\r' <<<"${state}" | tr '\n' ' ')" =~ ^([0-9a-f-]{36})\ 1\ network\ $ && "${BASH_REMATCH[1]}" != "$1" ]]
  }
  vlab::wait_for "${VLAB_REBOOT_WAIT}" 5 "${SL_SW} to boot" booted "$1" || vlab::die "${SL_SW} did not come back"
}

for vrf in "${VRF_A}" "${VRF_B}"; do
  sl::vrf_absent "${SL_IP}" "${vrf}" || vlab::die "${SL_SW}: VRF|${vrf} exists before the scenario"
done

# The port whose breakout is declared: one with four lanes, and nothing
# happens to it.
platform="$(cdb HGET "'DEVICE_METADATA|localhost'" platform)"
hwsku="$(cdb HGET "'DEVICE_METADATA|localhost'" hwsku)"
dev="/usr/share/sonic/device/${platform}"
port="Ethernet0"
lanes="$(cdb HGET "'PORT|${port}'" lanes)"
index="$(cdb HGET "'PORT|${port}'" index)"
speed="$(cdb HGET "'PORT|${port}'" speed)"
mode="1x$((speed / 1000))G[10G]"
[[ -n "${platform}" && -n "${hwsku}" && "${lanes}" =~ ^[0-9]+(,[0-9]+){3}$ && -n "${index}" ]] || vlab::die "${SL_SW}: ${port} has lanes '${lanes}' and index '${index}', want four lanes"
on_leaf "test ! -e ${dev}/platform.json -a ! -e ${dev}/${hwsku}/hwsku.json" || vlab::die "${SL_SW}: ${platform} has platform files of its own"
[[ -z "$(cdb KEYS "'BREAKOUT_CFG|*'")" ]] || vlab::die "${SL_SW}: BREAKOUT_CFG exists before the scenario"

# The old release.
rm -rf "${BETA_DIR}"
mkdir -p "${BETA_DIR}/onie" "${VLAB_WORK_DIR}/ztp-artifacts/beta1"
for a in agent controller supervisor watchdog; do
  curl -fsSL --retry 3 -m 600 -o "${BETA_DIR}/${a}" "${BETA_REPO}/releases/download/${BETA_VERSION}/host-artifact-${a}-linux-amd64" ||
    vlab::die "cannot download the ${a} of ${BETA_VERSION}"
  sha256sum -c - >/dev/null <<<"${BETA_SHA256[${a}]}  ${BETA_DIR}/${a}" || vlab::die "the ${a} of ${BETA_VERSION} has another digest"
done
chmod 0755 "${BETA_DIR}/controller"
cp "${BETA_DIR}/agent" "${BETA_DIR}/supervisor" "${BETA_DIR}/watchdog" "${VLAB_WORK_DIR}/ztp-artifacts/beta1/"
# By commit: git checks what it gets.
git init -q "${BETA_DIR}/src"
{ git -C "${BETA_DIR}/src" fetch -q --depth 1 "${BETA_REPO}" "${BETA_COMMIT}" && git -C "${BETA_DIR}/src" checkout -q "${BETA_COMMIT}"; } ||
  vlab::die "cannot fetch the manifests of ${BETA_VERSION}"
trap cleanup EXIT

vlab::log "starting the manager and the CSR approver of ${BETA_VERSION} with the kind cluster ${VLAB_BETA_CLUSTER}"
stop_old_release || true
kind create cluster --name "${VLAB_BETA_CLUSTER}" --kubeconfig "${BETA_DIR}/kubeconfig" --wait 180s \
  --image "$(docker inspect -f '{{.Config.Image}}' "${VLAB_KIND_CLUSTER}-control-plane")" >"${BETA_DIR}/kind.log" 2>&1 ||
  { tail -n 20 "${BETA_DIR}/kind.log" >&2; vlab::die "the kind cluster ${VLAB_BETA_CLUSTER} does not start"; }
# kubectl() names its cluster by the context: both are in one private file.
(umask 077 && KUBECONFIG="${VLAB_KUBECONFIG}:${BETA_DIR}/kubeconfig" command kubectl config view --flatten --raw >"${BETA_DIR}/both.kubeconfig")
export KUBECONFIG="${BETA_DIR}/both.kubeconfig"
old kubectl create -k "${BETA_DIR}/src/config/crd" >/dev/null
old kubectl create namespace sonic-operator-system >/dev/null
# Its RBAC and admission policies, as up.sh applies those of this checkout.
for k in default switchconfig enrollment switch-access; do
  kubectl kustomize "${BETA_DIR}/src/config/${k}" | old kubectl create --dry-run=client -o json -f - |
    jq -s '{apiVersion: "v1", kind: "List", items: [.[] | if .kind == "List" then .items[] else . end |
      select(.kind != "Deployment" and .kind != "Service" and .kind != "CustomResourceDefinition")]}' |
    old kubectl apply -f - >/dev/null
done
for sa in controller-manager csr-approver; do
  token="$(old kubectl create token "sonic-operator-${sa}" -n sonic-operator-system --duration=12h)"
  (umask 077 && command kubectl --kubeconfig "${BETA_DIR}/kubeconfig" config view --raw --minify -o json |
    TOKEN="${token}" jq '.users[0].user = {token: env.TOKEN}' >"${BETA_DIR}/${sa}.kubeconfig")
done
KUBECONFIG="${BETA_DIR}/csr-approver.kubeconfig" nohup "${BETA_DIR}/controller" --enable-csr-approver \
  --csr-approver-enrollment-requester=system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager \
  --leader-elect=false --metrics-bind-address=0 --health-probe-bind-address=127.0.0.1:18085 \
  >"${BETA_DIR}/approver.log" 2>&1 </dev/null &
echo $! >"${BETA_DIR}/approver.pid"
echo '{"onieImages": []}' >"${BETA_DIR}/onie.json"
beta_api="$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "${VLAB_BETA_CLUSTER}-control-plane")"
beta_args=(
  --observe-only=false --enable-switchconfig-compiler --switchconfig-staged-rollout
  --enable-enrollment --ztp-mode=generated --allow-switchlet-upgrades
  --http-server-address="${gateway}:${BETA_PROVISIONING_PORT}"
  --onie-config-file="${BETA_DIR}/onie.json" --onie-images-dir="${BETA_DIR}/onie"
  --enrollment-apiserver-url="https://${beta_api}:6443" --enrollment-certificate-lifetime=6h
)
declare -A beta_file=([switchlet]=agent [supervisor]=supervisor [watchdog]=watchdog)
for a in "${!beta_file[@]}"; do
  beta_args+=(
    "--${a}-artifact-url=${VLAB_ARTIFACT_URL}/beta1/${beta_file[${a}]}"
    "--${a}-artifact-digest=sha256:${BETA_SHA256[${beta_file[${a}]}]}"
  )
done
KUBECONFIG="${BETA_DIR}/controller-manager.kubeconfig" nohup "${BETA_DIR}/controller" --leader-elect=false --metrics-bind-address=0 \
  --health-probe-bind-address=127.0.0.1:18084 "${beta_args[@]}" >"${BETA_DIR}/manager.log" 2>&1 </dev/null &
echo $! >"${BETA_DIR}/manager.pid"
beta_healthy() { curl -fsS http://127.0.0.1:18084/healthz >/dev/null 2>&1 && curl -fsS http://127.0.0.1:18085/healthz >/dev/null 2>&1; }
if ! vlab::wait_for 120 2 "the manager and the CSR approver of ${BETA_VERSION}" beta_healthy; then
  tail -n 30 "${BETA_DIR}/manager.log" "${BETA_DIR}/approver.log" >&2
  vlab::die "the old release does not start"
fi
kubectl get switch "${SL_SW}" -o json |
  jq '{apiVersion, kind, metadata: {name: .metadata.name, labels: .metadata.labels}, spec: {macAddress: .spec.macAddress, management: {host: .spec.management.host}}}' |
  old kubectl apply -f - >/dev/null

# The old agent on the leaf.
vlab::sync_saved_config "${SL_IP}"
vlab::log "${SL_SW}: removing the switchlet and installing the agent of ${BETA_VERSION}"
sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
vlab::ssh "${SL_IP}" "sudo tee ${MIGRATE} >/dev/null && sudo chmod 0700 ${MIGRATE}" <"${VLAB_WORK_DIR}/ztp-artifacts/switchlet"
gen="$(old sl::open_window)"
old sl::run_ztp "${gen}" || fail "${SL_SW}: the ZTP script of ${BETA_VERSION} failed"
old sl::wait_enrolled
before="$(old sl::sc_generation "${SL_SW}")"
old sl::vrf "${SL_SW}" "${P}-a" "${VRF_A}"
old sl::wait_applied "${SL_SW}" "${before}" "${SL_SW}: generation with ${VRF_A} from the old agent"
out="$(on_leaf "/usr/local/sbin/sonic-operator-agent --version")"
[[ "${out}" == "sonic-operator-agent ${BETA_VERSION} "* ]] || fail "${SL_SW} does not run ${BETA_VERSION}: ${out}"
keep
old_agent_back "before the migration"

# 1.
accepted() { out="$(migrate check)"; }
vlab::wait_for 60 5 "migrate check to accept ${SL_SW}" accepted || fail "migrate check refuses the switch: ${out}"
vlab::log "1. ${out}"
for point in stopping archiving removing removed; do
  interrupt run "${point}"
  if out="$(migrate check)"; then fail "1. check accepts an interrupted migration"; fi
  [[ "${out}" == *"a migration was interrupted"* ]] || fail "1. check says: ${out}"
  out="$(migrate restore)" || fail "1. restore after a stop at ${point}: ${out}"
  old_agent_back "1. restored after a stop at ${point}"
done
for point in restoring putback; do
  out="$(migrate run)" || fail "1. migrate run: ${out}"
  [[ "$(units)" == "inactive off inactive off" && "$(phase)" == Migrated ]] || fail "1. after the migration: units $(units), phase $(phase)"
  unchanged "1. migrated"
  interrupt restore "${point}"
  if out="$(migrate run)"; then fail "1. a migration ran into an interrupted restore"; fi
  out="$(migrate restore)" || fail "1. restore after a restore stopped at ${point}: ${out}"
  old_agent_back "1. restored after a restore stopped at ${point}"
done
before="$(old sl::sc_generation "${SL_SW}")"
old sl::vrf "${SL_SW}" "${P}-b" "${VRF_B}"
old sl::wait_applied "${SL_SW}" "${before}" "1. ${SL_SW}: generation with ${VRF_B} from the restored agent"
keep

# 2.
kubectl patch switch "${SL_SW}" --type=merge -p '{"spec":{"enrollment":{"approval":"Manual"}}}' >/dev/null
kubectl patch switch "${SL_SW}" --type=merge \
  -p "{\"spec\":{\"baseConfiguration\":{\"breakouts\":[{\"port\":\"${port}\",\"mode\":\"4x25G\"}]}}}" >/dev/null
gen="$(sl::open_window)"
ztp_refused "2. with the old agent"
old_agent_back "2. after the refused ZTP script"

# 3.
interrupt run stopping
interrupt run archiving
interrupt run removing
# Not at "removing": the phase is visible there before it is synced, and a reset
# may take it back to Stopping, with every file still in place. Once a file is
# gone, the phase must survive.
boot="$(boot_id)"
interrupt run removed reset
wait_booted "${boot}"
[[ "$(units)" == "inactive off inactive off" ]] || fail "3. after a reset in the middle: units $(units)"
[[ "$(phase)" == Removing ]] || fail "3. after a reset in the middle: phase $(phase)"
vlab::log "3. ${SL_SW}: reset in phase Removing, and no agent runs after the boot"
ztp_refused "3. after a reset in the middle of the migration"
unchanged "3. stopped in the middle of the removal"
out="$(migrate run)" || fail "3. the last run: ${out}"
vlab::log "3. ${out}"
[[ "$(units)" == "inactive off inactive off" && "$(phase)" == Migrated ]] || fail "3. after the migration: units $(units), phase $(phase)"
unchanged "3. migrated"
breakable
keep
if out="$(sl::run_ztp "${gen}" 2>&1)"; then fail "3. the ZTP script applied a changed baseConfiguration to the migrated switch: ${out}"; fi
[[ "${out}" == *"${port} is not in mode 4x25G"*"${MARKER} exists"*"This run changed nothing"* ]] || fail "3. the ZTP script failed for another reason: ${out}"
unchanged "3. after the refused breakout"
[[ "$(units)" == "inactive off inactive off" ]] || fail "3. after the refused breakout: units $(units)"
unbreakable || fail "3. the platform files of the scenario are left"
no_breakouts
keep
vlab::log "3. ${SL_SW}: a breakout declared before the migration is refused, and the ports are unchanged"
out="$(migrate check)" || fail "3. check after the migration: ${out}"
[[ "${out}" == *"a new provisioning generation"* ]] || fail "3. check after the migration says: ${out}"
# The manager serves the script from its cache.
sleep 5

# 4.
sl::run_ztp "${gen}" || fail "4. ZTP failed on the migrated switch"
# request prints the undecided request whose key is the one on the switch.
request() {
  local key name
  key="$(on_leaf "sudo openssl req -in ${SL_CREDENTIALS_DIR}/enrollment.csr -noout -pubkey")" || return 1
  [[ "${key}" == *"BEGIN PUBLIC KEY"* ]] || return 1
  while read -r name; do
    if [[ "$(kubectl get csr "${name}" -o jsonpath='{.spec.request}' | base64 -d | openssl req -noout -pubkey)" == "${key}" ]]; then
      printf '%s\n' "${name}"
      return 0
    fi
  done < <(kubectl get csr -o json | jq -r '.items[] | select((.status.conditions // []) == []) | .metadata.name')
  return 1
}
csr=""
pending() { csr="$(request)"; }
vlab::wait_for 120 3 "the enrollment request of ${SL_SW}" pending || fail "4. no undecided request has the key of the switch"
kubectl certificate approve "${csr}" >/dev/null
sl::wait_enrolled
unchanged "4. enrolled with the switchlet"
if out="$(migrate restore)"; then fail "4. an enrolled switch was restored"; fi
[[ "${out}" == *"the switch has enrolled since the migration"* ]] || fail "4. restore says: ${out}"
sl::switchlet_ok || fail "4. the refused restore stopped the switchlet"
out="$(migrate check)" || fail "4. check after the enrollment: ${out}"
[[ "${out}" == *"has enrolled with the switchlet"*"Do not raise the provisioning generation"* ]] || fail "4. check after the enrollment says: ${out}"
vlab::log "4. ${SL_SW}: enrolled as $(sl::identity) once ${csr} was approved, and a restore is refused"

# 5.
sl::vrf "${SL_SW}" "${P}-a" "${VRF_A}"
sl::vrf "${SL_SW}" "${P}-b" "${VRF_B}"
ready() {
  local v
  for v in a b; do
    [[ "$(kubectl get switchvrf "${P}-${v}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" == True ]] || return 1
  done
}
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "5. the VRFs to be Ready" ready ||
  fail "5. the VRFs were not adopted: $(kubectl get switchvrf "${P}-a" "${P}-b" -o jsonpath='{.items[*].status.conditions}')"
unchanged "5. adopted"
# A certificate that expires while the switch is down needs a new window.
cert_margin() {
  local end
  end="$(sl::cert_field -enddate | sed 's/^[^=]*=//')"
  [[ -n "${end}" ]] && (($(date -u -d "${end}" +%s) - $(date +%s) >= 480))
}
vlab::wait_for 400 5 "a client certificate that outlives the reboot" cert_margin || vlab::die "${SL_SW}: the client certificate ends too soon"
boot="$(boot_id)"
vlab::log "5. ${SL_SW}: rebooting"
vlab::ssh "${SL_IP}" "sudo sh -c 'nohup setsid reboot >/var/log/vlab-069-reboot.log 2>&1 </dev/null &'" || true
wait_booted "${boot}"
booted_at="$(date +%s)"
back() {
  local at
  at="$(kubectl get lease -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o jsonpath='{.spec.renewTime}' 2>/dev/null)"
  [[ -n "${at}" ]] && (($(date -u -d "${at}" +%s) > booted_at)) && sl::switchlet_ok && ready
}
vlab::wait_for 300 5 "the switchlet to connect after the reboot" back || fail "5. not connected or not Ready after the reboot"
sleep 30
ready || fail "5. a VRF is not Ready after the reboot"
unchanged "5. rebooted"

vlab::log "PASS: ${SL_SW} moved from ${BETA_VERSION} to the switchlet with its configuration, interrupted at every step, and is connected and Ready after a reboot"
