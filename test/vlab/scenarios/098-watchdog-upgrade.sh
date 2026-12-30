#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the cluster upgrades the rollback watchdog through a SwitchArtifact.
#
# A lab leaf loses what the lab installed on it, as in 095, and its generated
# ZTP script installs the watchdog, the artifact supervisor and the
# switchlet. Then:
#
# 1. a SwitchArtifact declares other builds of the watchdog and of the switchlet:
#    the switch rehearses, installs and confirms the watchdog, then the
#    switchlet, and applies a VRF;
# 2. a watchdog that passes its rehearsal and fails every pass
#    (test/vlab/badwatchdog) is installed and rolled back. The switchlet declared
#    with it is not installed, the watchdog of step 1 completes its passes again,
#    another VRF applies, and the release is not installed again;
# 3. ZTP runs again: the watchdog of step 1 stays.
#
# Not covered: a power loss during the upgrade, another SONiC image that boots
# meanwhile, a transaction in flight when the upgrade starts, a rollback of a real
# transaction by the upgraded watchdog, and SwitchArtifactRollout.
#
# The leaf stays on the builds of step 1. 099, the only scenario after it, takes
# them away again. Needs VLAB_SWITCHLET_UPGRADE=1 for up.sh and run.sh; skipped
# otherwise.
#
# vlab-scenario-timeout: 2700

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

[[ "${VLAB_SWITCHLET_UPGRADE}" == 1 ]] ||
  vlab::skip "needs VLAB_SWITCHLET_UPGRADE=1 for up.sh and this scenario"
sl::require
sl::pick
P="vlab-098"
SWITCHLET="/usr/local/sbin/sonic-operator-switchlet"
WATCHDOG="/usr/local/sbin/sonic-operator-host-recovery"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}-good" "${P}-back" --ignore-not-found --wait=false >/dev/null 2>&1
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  kubectl get switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" -o yaml >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/switchartifact-watchdog.yaml" 2>&1
  kubectl delete switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" --ignore-not-found --wait=false >/dev/null 2>&1
  vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -u sonic-operator-switchlet.service -u sonic-operator-host-recovery.service -u sonic-operator-artifact-supervisor.service" \
    >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/watchdog-upgrade.log" 2>&1
}
trap cleanup EXIT

digest() { sha256sum "${VLAB_WORK_DIR}/ztp-artifacts/$1" | cut -d ' ' -f 1; }
installed() { vlab::ssh "${SL_IP}" "sudo sha256sum $1" | cut -d ' ' -f 1; }
sa_field() { kubectl get switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" -o jsonpath="$1" 2>/dev/null || true; }

# declare_release SWITCHLET WATCHDOG declares two of the lab's builds.
declare_release() {
  kubectl apply -f - >/dev/null <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchArtifact
metadata:
  name: ${SL_SW}
  namespace: ${SL_NAMESPACE}
  labels:
    vlab.sonic.k8c.io/scenario: watchdog-upgrade
spec:
  switchName: ${SL_SW}
  managementPolicy: Manage
  switchlet:
    url: ${VLAB_ARTIFACT_URL}/$1
    sha256: "$(digest "$1")"
  watchdog:
    url: ${VLAB_ARTIFACT_URL}/$2
    sha256: "$(digest "$2")"
YAML
}

# reported PROGRAM PHASE [REASON] succeeds once the switch reports it for the
# current generation of the program, switchlet or watchdog.
# shellcheck disable=SC2329 # called by vlab::wait_for
reported() {
  [[ "$(sa_field "{.status.$1.generation}")" == "$(sa_field '{.metadata.generation}')" &&
    "$(sa_field "{.status.$1.phase}")" == "$2" &&
    (-z "${3:-}" || "$(sa_field "{.status.$1.reason}")" == "$3") ]]
}

wait_reported() { # SECONDS PROGRAM PHASE [REASON]
  vlab::wait_for "$1" 5 "the $2 of ${SL_SW} to be $3 ${4:-}" reported "${@:2}" ||
    vlab::die "${SL_SW}: status $(sa_field '{.status}')"
}

# shellcheck disable=SC2329 # called by vlab::wait_for
upgradable() { [[ "$(sl::sc_field "${SL_SW}" '{.status.driver.capabilities}')" == *'"watchdog-upgrade"'* ]]; }
# shellcheck disable=SC2329 # called by vlab::wait_for
ready() { [[ "$(sa_field '{.status.conditions[?(@.type=="Ready")].status}')" == True ]]; }

applies() { # NAME VRF
  local before
  before="$(sl::sc_generation "${SL_SW}")"
  sl::vrf "${SL_SW}" "$1" "$2"
  sl::wait_applied "${SL_SW}" "${before}" "${SL_SW}: generation with $2"
  sl::vrf_exists "${SL_IP}" "$2" || vlab::die "${SL_SW}: VRF|$2 is not in CONFIG_DB"
}

[[ -n "${VLAB_ARTIFACT_URL:-}" ]] || vlab::die "${VLAB_ENROLLMENT_ENV} has no VLAB_ARTIFACT_URL: run up.sh with VLAB_SWITCHLET_UPGRADE=1"
good="$(digest watchdog-next)" good_switchlet="$(digest switchlet-next)"
[[ "$(digest watchdog)" != "${good}" ]] || vlab::die "both builds of the watchdog are the same file"

vlab::sync_saved_config "${SL_IP}"
vlab::log "${SL_SW}: removing the switchlet, the artifact supervisor and the rollback watchdog, as a reinstallation does"
sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
gen="$(sl::open_window)"
sl::run_ztp "${gen}" || vlab::die "${SL_SW}: ZTP failed"
sl::wait_enrolled
[[ "$(installed "${WATCHDOG}")" == "$(digest watchdog)" ]] || vlab::die "${SL_SW}: ZTP did not install the configured watchdog"
vlab::wait_for 180 5 "${SL_SW} to accept a watchdog" upgradable ||
  vlab::die "${SL_SW}: the switchlet does not report the capability watchdog-upgrade"

# 1.
declare_release switchlet-next watchdog-next
wait_reported 900 watchdog Confirmed
wait_reported 600 switchlet Confirmed
[[ "$(installed "${WATCHDOG}")" == "${good}" && "$(installed "${SWITCHLET}")" == "${good_switchlet}" ]] ||
  vlab::die "${SL_SW}: the release is Confirmed, but not installed"
vlab::wait_for 60 5 "the SwitchArtifact to be Ready" ready || vlab::die "${SL_SW}: status $(sa_field '{.status}')"
applies "${P}-good" Vrf098a
vlab::log "${SL_SW}: the watchdog was upgraded to ${good}, then the switchlet"

# 2.
declare_release switchlet watchdog-bad
wait_reported 900 watchdog RolledBack ProofFailed
wait_reported 60 switchlet RolledBack WatchdogFailed
[[ "$(installed "${WATCHDOG}")" == "${good}" ]] || vlab::die "${SL_SW}: the previous watchdog was not restored"
[[ "$(installed "${SWITCHLET}")" == "${good_switchlet}" ]] || vlab::die "${SL_SW}: the switchlet of a failed watchdog was installed"
applies "${P}-back" Vrf098b
sleep 60
if [[ "$(installed "${WATCHDOG}")" != "${good}" ]] || ! reported watchdog RolledBack ProofFailed; then
  vlab::die "${SL_SW}: the bad watchdog was installed again: $(sa_field '{.status.watchdog}')"
fi
vlab::log "${SL_SW}: a watchdog that does not work was rolled back"

# 3.
sl::run_ztp "${gen}" || vlab::die "${SL_SW}: the second ZTP run failed"
[[ "$(installed "${WATCHDOG}")" == "${good}" ]] || vlab::die "${SL_SW}: the second ZTP run undid the upgrade of the watchdog"

vlab::log "PASS: the rollback watchdog of ${SL_SW} was upgraded from the cluster, and went back from one that does not work"
