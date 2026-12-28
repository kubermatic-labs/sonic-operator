#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the cluster upgrades a switchlet through its SwitchArtifact.
#
# A lab leaf loses what the lab installed on it, as in 095, and its generated
# ZTP script installs the watchdog, the artifact supervisor and the
# switchlet. Then:
#
# 1. a SwitchArtifact declares another build of the switchlet: the switch
#    installs it, it confirms itself, and it applies a VRF;
# 2. a release with a digest that the file does not have is not installed;
# 3. a release that always exits (test/vlab/badswitchlet) is installed and
#    rolled back at its deadline, five minutes later. The version of step 1
#    runs again, applies another VRF, and the release is not installed again;
# 4. ZTP runs again: the version of step 1 stays;
# 5. the SwitchArtifact is deleted, and its finalizer does not hold it.
#
# Not covered: a restart of the switch during an upgrade, a kube-apiserver
# outage during the proof (SwitchletUnproven), SwitchArtifactRollout, and the
# spine and MLAG gate.
#
# With VLAB_DELIVERY=switchlet what the ZTP script installed is taken away
# first, and the leaf stays delivered by its switchlet, upgraded to the build of
# step 1. With VLAB_DELIVERY=push the leaf is not handed back to push delivery:
# run this scenario alone then, on a lab that is torn down afterwards. Needs
# VLAB_SWITCHLET_UPGRADE=1, and VLAB_DELIVERY=switchlet or VLAB_ENROLLMENT=1 and
# VLAB_ZTP_INSTALL=1, for up.sh; skipped otherwise.
#
# vlab-scenario-timeout: 2700

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

[[ "${VLAB_ZTP_INSTALL}" == 1 && "${VLAB_SWITCHLET_UPGRADE}" == 1 ]] ||
  vlab::skip "needs VLAB_SWITCHLET_UPGRADE=1, and VLAB_DELIVERY=switchlet or VLAB_ZTP_INSTALL=1, for up.sh and this scenario; with VLAB_DELIVERY=push it leaves a lab leaf without push delivery"
sl::require install
sl::pick
P="vlab-099"
AGENT="/usr/local/sbin/sonic-operator-agent"
FILES="${AGENT} /usr/local/sbin/sonic-operator-host-recovery /usr/local/sbin/sonic-operator-artifact-supervisor /etc/systemd/system/sonic-operator-agent.service /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer /etc/systemd/system/sonic-operator-artifact-supervisor.service /etc/sonic/sonic-operator-host-recovery.json ${SL_BOOTSTRAP}"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}-good" "${P}-back" --ignore-not-found --wait=false >/dev/null 2>&1
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  kubectl get switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" -o yaml >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/switchartifact.yaml" 2>&1
  kubectl delete switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" --ignore-not-found --wait=false >/dev/null 2>&1
  vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -u sonic-operator-agent.service -u sonic-operator-host-recovery.service -u sonic-operator-artifact-supervisor.service" \
    >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/switchlet-upgrade.log" 2>&1
}
trap cleanup EXIT

digest() { sha256sum "${VLAB_WORK_DIR}/ztp-artifacts/$1" | cut -d ' ' -f 1; }
installed() { vlab::ssh "${SL_IP}" "sudo sha256sum ${AGENT}" | cut -d ' ' -f 1; }
sa_field() { kubectl get switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" -o jsonpath="$1" 2>/dev/null || true; }

# declare_release FILE SHA256 declares the lab's build FILE.
declare_release() {
  kubectl apply -f - >/dev/null <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchArtifact
metadata:
  name: ${SL_SW}
  namespace: ${SL_NAMESPACE}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet-upgrade
spec:
  switchName: ${SL_SW}
  managementPolicy: Manage
  switchlet:
    url: ${VLAB_ARTIFACT_URL}/$1
    sha256: "$2"
YAML
}

# reported PHASE [REASON] succeeds once the switch reports it for the current
# generation.
# shellcheck disable=SC2329 # called by vlab::wait_for
reported() {
  [[ "$(sa_field '{.status.switchlet.generation}')" == "$(sa_field '{.metadata.generation}')" &&
    "$(sa_field '{.status.switchlet.phase}')" == "$1" &&
    (-z "${2:-}" || "$(sa_field '{.status.switchlet.reason}')" == "$2") ]]
}

wait_reported() { # SECONDS PHASE [REASON]
  vlab::wait_for "$1" 5 "the release of ${SL_SW} to be $2 ${3:-}" reported "${@:2}" ||
    vlab::die "${SL_SW}: status $(sa_field '{.status}')"
}

# shellcheck disable=SC2329 # called by vlab::wait_for
upgradable() { [[ "$(sl::sc_field "${SL_SW}" '{.status.driver.capabilities}')" == *'"switchlet-upgrade"'* ]]; }
# shellcheck disable=SC2329 # called by vlab::wait_for
ready() { [[ "$(sa_field '{.status.conditions[?(@.type=="Ready")].status}')" == True ]]; }
# shellcheck disable=SC2329 # called by vlab::wait_for
deleted() { [[ -z "$(kubectl get switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" --ignore-not-found -o name)" ]]; }

applies() { # NAME VRF
  local before
  before="$(sl::sc_generation "${SL_SW}")"
  sl::vrf "${SL_SW}" "$1" "$2"
  sl::wait_applied "${SL_SW}" "${before}" "${SL_SW}: generation with $2"
  sl::vrf_exists "${SL_IP}" "$2" || vlab::die "${SL_SW}: VRF|$2 is not in CONFIG_DB"
}

[[ -n "${VLAB_ARTIFACT_URL:-}" ]] || vlab::die "${VLAB_ENROLLMENT_ENV} has no VLAB_ARTIFACT_URL: run up.sh with VLAB_SWITCHLET_UPGRADE=1"
first="$(digest switchlet)" good="$(digest switchlet-next)" bad="$(digest switchlet-bad)"
[[ "${first}" != "${good}" ]] || vlab::die "both builds of the switchlet are the same file"

vlab::sync_saved_config "${SL_IP}"
if vlab::switchlet_lab; then
  vlab::log "${SL_SW}: removing the switchlet, the artifact supervisor and the rollback watchdog, as a reinstallation does"
  sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
else
  vlab::log "${SL_SW}: removing the lab's agent container and rollback watchdog"
  vlab::ssh "${SL_IP}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${SL_CREDENTIALS_DIR}" "$(sl::serial)")${FILES}" <<'REMOTE'
set -eu
container="$1" credentials="$2" serial="$3"
shift 3
docker rm -f "${container}" >/dev/null
sudo systemctl disable --now sonic-operator-host-recovery.timer 2>/dev/null || true
sudo rm -rf "${credentials}" "$@"
sudo systemctl daemon-reload
printf '#!/bin/sh\necho %s\n' "${serial}" | sudo tee /usr/local/bin/decode-syseeprom >/dev/null
sudo chmod 0755 /usr/local/bin/decode-syseeprom
REMOTE
fi
gen="$(sl::open_window)"
sl::run_ztp "${gen}" || vlab::die "${SL_SW}: ZTP failed"
sl::wait_enrolled
[[ "$(installed)" == "${first}" ]] || vlab::die "${SL_SW}: ZTP did not install the configured switchlet"
vlab::wait_for 180 5 "${SL_SW} to accept releases" upgradable ||
  vlab::die "${SL_SW}: the switchlet does not report the capability switchlet-upgrade"

# 1.
declare_release switchlet-next "${good}"
wait_reported 600 Confirmed
[[ "$(installed)" == "${good}" ]] || vlab::die "${SL_SW}: the release is Confirmed, but not installed"
vlab::wait_for 60 5 "the SwitchArtifact to be Ready" ready || vlab::die "${SL_SW}: status $(sa_field '{.status}')"
applies "${P}-good" Vrf099a
vlab::log "${SL_SW}: upgraded to ${good}"

# 2.
declare_release switchlet-bad "$(printf '0%.0s' {1..64})"
wait_reported 180 Preparing DigestMismatch
[[ "$(installed)" == "${good}" ]] || vlab::die "${SL_SW}: a release with a wrong digest was installed"
vlab::log "${SL_SW}: a release with a wrong digest is refused"

# 3.
declare_release switchlet-bad "${bad}"
wait_reported 900 RolledBack HealthUnverified
[[ "$(installed)" == "${good}" ]] || vlab::die "${SL_SW}: the previous switchlet was not restored"
[[ "$(sa_field '{.status.switchlet.final}')" == true ]] || vlab::die "${SL_SW}: the bad release would be installed again"
applies "${P}-back" Vrf099b
sleep 60
if [[ "$(installed)" != "${good}" ]] || ! reported RolledBack HealthUnverified; then
  vlab::die "${SL_SW}: the bad release was installed again: $(sa_field '{.status.switchlet}')"
fi
vlab::log "${SL_SW}: a release that does not work was rolled back"

# 4.
sl::run_ztp "${gen}" || vlab::die "${SL_SW}: the second ZTP run failed"
[[ "$(installed)" == "${good}" ]] || vlab::die "${SL_SW}: the second ZTP run undid the upgrade"

# 5.
kubectl delete switchartifact -n "${SL_NAMESPACE}" "${SL_SW}" --wait=false >/dev/null
vlab::wait_for 120 5 "the SwitchArtifact to be gone" deleted || vlab::die "${SL_SW}: the finalizer holds the SwitchArtifact"

vlab::log "PASS: ${SL_SW} was upgraded from the cluster, and went back from a release that does not work"
