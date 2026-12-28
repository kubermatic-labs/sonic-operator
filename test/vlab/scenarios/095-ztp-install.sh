#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: the generated ZTP script installs the switchlet.
#
# A lab leaf loses what the lab installed on it (the agent container and the
# lab's rollback watchdog), as after a reinstallation, and runs its generated
# ZTP script:
#
# 1. with the digest of the switchlet artifact changed in the script: the
#    script fails, and no binary, unit or bootstrap is on the switch;
# 2. unchanged: the script installs the rollback watchdog and the switchlet
#    as systemd services. Without another step the switch enrolls and applies
#    a SwitchConfig generation with a VRF;
# 3. again: nothing is replaced and the switchlet is not restarted.
#
# The leaf is not reinstalled: it keeps its configuration, and a stub prints
# the lab serial number SONiC-VS does not have (decode-syseeprom). The base
# configuration (spec.baseConfiguration) is not covered: the lab's switches
# carry the image's preset routing, which it refuses.
#
# With VLAB_DELIVERY=switchlet the leaf runs an installed switchlet before and
# after the scenario. With push it is not handed back to push delivery: run the
# scenario alone then, on a lab that is torn down afterwards. Needs
# VLAB_DELIVERY=switchlet, or VLAB_ENROLLMENT=1 and VLAB_ZTP_INSTALL=1 for
# up.sh; skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

[[ "${VLAB_ZTP_INSTALL}" == 1 ]] ||
  vlab::skip "needs VLAB_ZTP_INSTALL=1 for up.sh and this scenario; it leaves a lab leaf without push delivery"
sl::require install
sl::pick
P="vlab-095"
VRF="Vrf095"
FILES="/usr/local/sbin/sonic-operator-agent /usr/local/sbin/sonic-operator-host-recovery /etc/systemd/system/sonic-operator-agent.service /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer /etc/sonic/sonic-operator-host-recovery.json ${SL_BOOTSTRAP}"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}" --ignore-not-found --wait=false >/dev/null 2>&1
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -u sonic-operator-agent.service -u sonic-operator-host-recovery.service" \
    >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/ztp-install.log" 2>&1
}
trap cleanup EXIT

! sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} exists before the scenario"
vlab::sync_saved_config "${SL_IP}"
if vlab::switchlet_lab; then
  vlab::log "${SL_SW}: removing the switchlet and the rollback watchdog, as a reinstallation does"
  sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
else
  vlab::log "${SL_SW}: removing the lab's agent container and rollback watchdog"
  vlab::ssh "${SL_IP}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${SL_CREDENTIALS_DIR}" "$(sl::serial)")${FILES}" <<'EOF'
set -eu
container="$1" credentials="$2" serial="$3"
shift 3
docker rm -f "${container}" >/dev/null
sudo systemctl disable --now sonic-operator-host-recovery.timer 2>/dev/null || true
sudo rm -rf "${credentials}" "$@"
sudo systemctl daemon-reload
printf '#!/bin/sh\necho %s\n' "${serial}" | sudo tee /usr/local/bin/decode-syseeprom >/dev/null
sudo chmod 0755 /usr/local/bin/decode-syseeprom
EOF
fi

gen="$(sl::open_window)"

# 1. The script holds the join token: it stays private on the switch.
digest="$(sha256sum "${VLAB_WORK_DIR}/ztp-artifacts/switchlet" | cut -d ' ' -f 1)"
out="$(vlab::ssh "${SL_IP}" "bash -s -- $(printf '%q ' "${VLAB_PROVISIONING_URL}/ztp" "${digest}")${FILES}" <<'EOF' 2>&1
set -eu
umask 077
url="$1" digest="$2"
shift 2
f="$(mktemp)"
trap 'rm -f "$f"' EXIT
curl -fsS -m 30 -o "$f" "$url"
grep -q "$digest" "$f" || { echo "the script does not carry the digest"; exit 0; }
sed -i "s/$digest/$(printf '0%.0s' $(seq 64))/" "$f"
if sudo bash "$f"; then echo "the script succeeded"; fi
for p in "$@"; do
  if sudo test -e "$p"; then echo "FOUND $p"; fi
done
EOF
)" || vlab::die "${SL_SW}: the run with a wrong digest could not be checked: ${out}"
if [[ "${out}" != *"it is not installed and was not run"* || "${out}" == *"FOUND "* || "${out}" == *"the script succeeded"* ]]; then
  vlab::die "${SL_SW}: an artifact with a wrong digest was not refused: ${out}"
fi
vlab::log "${SL_SW}: an artifact with a wrong digest is refused and nothing is installed"

# 2.
sl::run_ztp "${gen}" || vlab::die "${SL_SW}: ZTP failed"
sl::wait_enrolled
before="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}" "${VRF}"
sl::wait_applied "${SL_SW}" "${before}" "${SL_SW}: generation with ${VRF} from the installed switchlet"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB"

# 3. The window is spent, so this script carries no token.
main_pid() { vlab::ssh "${SL_IP}" "systemctl show --property=MainPID --value sonic-operator-agent.service" | tr -d '\r'; }
pid="$(main_pid)"
sl::run_ztp "${gen}" || vlab::die "${SL_SW}: the second ZTP run failed"
[[ -n "${pid}" && "${pid}" != 0 && "$(main_pid)" == "${pid}" ]] || vlab::die "${SL_SW}: the second ZTP run restarted the switchlet"

vlab::log "PASS: ${SL_SW} enrolled as $(sl::identity) and applied ${VRF} with the switchlet its ZTP script installed"
