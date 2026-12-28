#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: the first boot. SONiC's own ZTP runs the generated script while the
# switch has no /etc/sonic/config_db.json.
#
# 1. A run that fails leaves no saved configuration, so that ZTP tries again,
#    and no running switchlet.
# 2. The next run succeeds and saves the configuration as its last step,
#    without ZTP's own table.
# 3. The switchlet enrolls only once ZTP has finished, and applies a VRF.
#
# With sonic-ztp in the switch's image, its real service does all of this: it
# reads /host/ztp/ztp_data_local.json, whose provisioning-script section names
# the generated script, loads its own configuration, runs the script, starts
# over five minutes after the failure and cleans up at the end. The failure is
# a wrong serial number (decode-syseeprom is a stub in the lab). DHCP does not
# hand out the script's URL; everything after that is as on a real switch.
#
# SONiC images are built without sonic-ztp unless ENABLE_ZTP=y is set. Without
# it the state is emulated: the saved configuration is moved away and CONFIG_DB
# gets ZTP's table and ZTP's device type, but keeps the lab's configuration.
# The script is run by hand and its end of ZTP is the removal of the table. The
# last line of the scenario says which one ran.
#
# The leaf is not handed back to push delivery, and with sonic-ztp it loses its
# fabric configuration. Run this scenario alone, on a lab that is torn down
# afterwards. Needs VLAB_ENROLLMENT=1 and VLAB_ZTP_INSTALL=1 for up.sh; skipped
# otherwise.
#
# vlab-scenario-timeout: 2700

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

[[ "${VLAB_ZTP_INSTALL}" == 1 ]] ||
  vlab::skip "needs VLAB_ZTP_INSTALL=1 for up.sh and this scenario; it leaves a lab leaf without push delivery"
sl::require install
sl::pick
P="vlab-096"
VRF="Vrf096"
SAVED="/etc/sonic/config_db.json"
UNIT="sonic-operator-agent.service"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}" --ignore-not-found --wait=false >/dev/null 2>&1
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -u ${UNIT} -u sonic-operator-host-recovery.service -u ztp.service; sudo cat /var/log/ztp.log 2>/dev/null" \
    >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/first-boot.log" 2>&1
}
trap cleanup EXIT

on_switch() { vlab::ssh "${SL_IP}" "$@" 2>/dev/null | tr -d '\r'; }
saved() { on_switch "sudo test -e ${SAVED}"; }
serial_is() { on_switch "printf '#!/bin/sh\necho %s\n' '$1' | sudo tee /usr/local/bin/decode-syseeprom >/dev/null && sudo chmod 0755 /usr/local/bin/decode-syseeprom"; }
# not_started: the failed run left nothing that ends ZTP or uses the token.
not_started() {
  ! saved || vlab::die "${SL_SW}: a failed first boot wrote ${SAVED}; ZTP would not try again"
  [[ "$(on_switch "systemctl is-active ${UNIT} || true")" != active ]] || vlab::die "${SL_SW}: the switchlet runs after a failed first boot"
}

! sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} exists before the scenario"
if on_switch "test -x /usr/bin/ztp -a -x /usr/lib/ztp/ztp-engine.py"; then
  MODE="SONiC's ztp.service"
else
  MODE="an emulated first boot (the image has no sonic-ztp)"
fi
vlab::log "${SL_SW}: testing ${MODE}"

vlab::sync_saved_config "${SL_IP}"
gen="$(sl::open_window)"
vlab::log "${SL_SW}: removing what the lab installed, and the saved configuration (kept as ${SAVED}.vlab-096)"
vlab::ssh "${SL_IP}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${SL_CREDENTIALS_DIR}" "${SL_BOOTSTRAP}" "${SAVED}")" <<'EOF'
set -eu
container="$1" credentials="$2" bootstrap="$3" saved="$4"
docker rm -f "${container}" >/dev/null
sudo systemctl disable --now sonic-operator-host-recovery.timer 2>/dev/null || true
sudo rm -rf "${credentials:?}" "${bootstrap:?}" /host/sonic-operator-* \
  /var/lib/sonic-operator-network /var/lib/sonic-operator-txn /var/lib/sonic-operator-host-journal \
  /usr/local/sbin/sonic-operator-host-recovery /etc/sonic/sonic-operator-host-recovery.json \
  /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer
sudo systemctl daemon-reload
sudo mv "${saved:?}" "${saved}.vlab-096"
EOF
serial_is "WRONG-SERIAL"

if [[ "${MODE}" == SONiC* ]]; then
  # 1. and 2. by the real service. ztp erase leaves the local ZTP file alone.
  vlab::ssh "${SL_IP}" "sudo bash -s -- $(printf '%q' "${VLAB_PROVISIONING_URL}/ztp")" <<'EOF' || true
set -eu
ztp erase -y
ztp enable
mkdir -p /host/ztp
printf '{"ztp": {"provisioning-script": {"plugin": {"url": "%s"}}}}\n' "$1" >/host/ztp/ztp_data_local.json
: >/var/log/ztp.log
systemctl restart --no-block ztp.service
EOF
  ztp_log() { on_switch "sudo cat /var/log/ztp.log"; }
  # shellcheck disable=SC2329 # called by vlab::wait_for
  failed_once() { [[ "$(ztp_log)" == *"provisioning-script FAILED"* ]]; }
  vlab::wait_for 900 10 "${SL_SW}: ZTP to run the script with a wrong serial number" failed_once ||
    vlab::die "${SL_SW}: ZTP did not report a failed script: $(ztp_log | tail -n 30)"
  not_started
  vlab::log "${SL_SW}: the failed first boot saved nothing; ZTP starts over by itself"
  serial_is "$(sl::serial)"
  vlab::wait_for 900 10 "${SL_SW}: ZTP to run the script again and finish" saved ||
    vlab::die "${SL_SW}: the first boot was not completed: $(ztp_log | tail -n 30)"
else
  vlab::ssh "${SL_IP}" "bash -s" <<'EOF'
set -eu
sonic-db-cli CONFIG_DB HSET 'DEVICE_METADATA|localhost' type not-provisioned >/dev/null
EOF
  # Without ZTP's table the switch lost its configuration: refused.
  out="$(sl::run_ztp "${gen}" 2>&1)" && vlab::die "${SL_SW}: a missing saved configuration was accepted without ZTP: ${out}"
  [[ "${out}" == *"this is not the first boot of SONiC's ZTP"* ]] || vlab::die "${SL_SW}: unexpected refusal: ${out}"
  not_started
  sl::cdb "${SL_IP}" "HSET 'ZTP|mode' profile active inband false out-of-band true ipv4 true ipv6 true" >/dev/null
  # 1.
  out="$(sl::run_ztp "${gen}" 2>&1)" && vlab::die "${SL_SW}: a wrong serial number was accepted: ${out}"
  [[ "${out}" == *"the switch reports serial number WRONG-SERIAL"* ]] || vlab::die "${SL_SW}: unexpected failure: ${out}"
  not_started
  vlab::log "${SL_SW}: the failed first boot saved nothing"
  # 2.
  serial_is "$(sl::serial)"
  sl::run_ztp "${gen}" || vlab::die "${SL_SW}: the first boot failed"
  saved || vlab::die "${SL_SW}: the first boot did not write ${SAVED}"
  # 3. ZTP is still active: the switchlet runs and waits.
  sleep 20
  [[ "$(on_switch "systemctl is-active ${UNIT}")" == active ]] || vlab::die "${SL_SW}: the switchlet does not run"
  ! sl::enrolled || vlab::die "${SL_SW}: the switchlet enrolled while ZTP was active"
  [[ "$(on_switch "sudo journalctl --no-pager -u ${UNIT}")" == *"ZTP is active"* ]] || vlab::die "${SL_SW}: the switchlet does not say that it waits for ZTP"
  different="$(vlab::ssh "${SL_IP}" "sudo python3 - ${SAVED}" <<'EOF'
import json, subprocess, sys
live = json.loads(subprocess.check_output(["sonic-cfggen", "-d", "--print-data"]))
live.pop("ZTP", None)
saved = json.load(open(sys.argv[1]))
print(" ".join(sorted(t for t in live.keys() | saved.keys() if live.get(t) != saved.get(t))))
EOF
)" || vlab::die "${SL_SW}: ${SAVED} cannot be compared"
  [[ -z "$(tr -d '[:space:]' <<<"${different}")" ]] || vlab::die "${SL_SW}: ${SAVED} differs from the running configuration in ${different}"
  sl::cdb "${SL_IP}" "DEL 'ZTP|mode'" >/dev/null
fi
on_switch "sudo python3 -c 'import json, sys; sys.exit(\"ZTP\" in json.load(open(\"${SAVED}\")))'" ||
  vlab::die "${SL_SW}: ${SAVED} is not readable or holds ZTP's table"
vlab::log "${SL_SW}: the first boot is complete and ${SAVED} is written"

# 3.
sl::wait_enrolled
[[ "$(sl::cdb "${SL_IP}" "EXISTS 'ZTP|mode'")" == 0 ]] || vlab::die "${SL_SW}: the switchlet enrolled while ZTP was active"
before="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}" "${VRF}"
sl::wait_applied "${SL_SW}" "${before}" "${SL_SW}: generation with ${VRF} after the first boot"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB"

vlab::log "PASS: ${SL_SW} completed its first boot, enrolled as $(sl::identity) and applied ${VRF}; tested with ${MODE}"
