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
# With VLAB_DELIVERY=switchlet the switchlet, its journals and its credentials
# are taken away first, and the leaf is delivered by its switchlet again at the
# end, with the device type it had. If the scenario fails, the cleanup puts back
# the saved configuration and the serial number and enrolls the leaf again; what
# it cannot put back is named in LEFT ON lines of
# scenarios/first-boot-cleanup.log in the artifacts, and the scenario exits
# VLAB_UNCLEAN_CODE. With sonic-ztp the leaf loses its fabric configuration, also
# when the scenario passes: run it alone, or last, on such an image.
#
# With VLAB_DELIVERY=push the leaf is not handed back to push delivery. Run this
# scenario alone then, on a lab that is torn down afterwards. Needs
# VLAB_DELIVERY=switchlet, or VLAB_ENROLLMENT=1 and VLAB_ZTP_INSTALL=1 for
# up.sh; skipped otherwise.
#
# vlab-scenario-timeout: 2700
# vlab-scenario-kill-after: 1200

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

[[ "${VLAB_ZTP_INSTALL}" == 1 ]] ||
  vlab::skip "needs VLAB_DELIVERY=switchlet, or VLAB_ZTP_INSTALL=1 for up.sh and this scenario, which leaves a lab leaf without push delivery"
sl::require install
sl::pick
! vlab::switchlet_lab || sl::ensure_switchlet
P="vlab-096"
VRF="Vrf096"
SAVED="/etc/sonic/config_db.json"
UNIT="sonic-operator-agent.service"

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/first-boot-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
taken=""
passed=""
unclean=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $1"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$1" >>"${REPORT}"
}
# restore_device ends the emulated ZTP: it puts back the device type of the kept
# configuration and removes ZTP's table.
restore_device() {
  vlab::ssh "${SL_IP}" "sudo bash -s -- ${SAVED}.vlab-096" <<'EOF'
set -eu
kept="$1"
# Without the copy the scenario changed nothing yet.
[ -e "${kept}" ] || exit 0
type="$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["DEVICE_METADATA"]["localhost"].get("type", ""))' "${kept}")"
if [ -n "${type}" ]; then
  sonic-db-cli CONFIG_DB HSET 'DEVICE_METADATA|localhost' type "${type}" >/dev/null
else
  sonic-db-cli CONFIG_DB HDEL 'DEVICE_METADATA|localhost' type >/dev/null
fi
sonic-db-cli CONFIG_DB DEL 'ZTP|mode' >/dev/null
EOF
}
# put_back brings a leaf of a switchlet lab back from a first boot that did not
# complete: its configuration, and the switchlet installed and enrolled.
put_back() {
  vlab::wait_for 300 15 "the switchlet of ${SL_SW} to be removed" sl::uninstall || return 1
  restore_device || return 1
  vlab::ssh "${SL_IP}" "sudo bash -c 'test ! -e ${SAVED}.vlab-096 || mv ${SAVED}.vlab-096 ${SAVED}'" || return 1
  # It exits on failure.
  (sl::first_boot)
}
# finish does the rest after a first boot that is complete.
finish() {
  restore_device && vlab::sync_saved_config "${SL_IP}" && vlab::ssh "${SL_IP}" "sudo rm -f ${SAVED}.vlab-096"
}
cleanup() {
  local rc=$?
  trap '' TERM INT HUP PIPE
  set +e
  kubectl delete switchvrf "${P}" --ignore-not-found --wait=false >/dev/null 2>&1
  mkdir -p "${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}"
  vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -u ${UNIT} -u sonic-operator-host-recovery.service -u ztp.service; sudo cat /var/log/ztp.log 2>/dev/null" \
    >"${VLAB_ARTIFACTS_DIR}/switches/${SL_SW}/first-boot.log" 2>&1
  if [[ -n "${taken}" ]] && vlab::switchlet_lab; then
    if [[ "${MODE}" == SONiC* ]]; then
      if [[ -n "${passed}" ]]; then
        vlab::log "${SL_SW}: it has no fabric configuration any more, SONiC's ZTP replaced it"
      else
        left "an incomplete first boot, and no fabric configuration. Manual step: recreate the lab"
      fi
    elif [[ -n "${passed}" ]]; then
      finish || left "the device type not-provisioned in DEVICE_METADATA|localhost. Manual step: set it to the one in ${SAVED}.vlab-096, run 'sudo config save -y' and remove that file"
    else
      put_back || left "an incomplete first boot. Manual step: recreate the lab, or put ${SAVED}.vlab-096 back as ${SAVED}, run 'sudo config reload -y' and enroll the leaf again with 050"
    fi
  fi
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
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
taken=yes
vlab::log "${SL_SW}: removing what the lab installed, and the saved configuration (kept as ${SAVED}.vlab-096)"
if vlab::switchlet_lab; then
  # Before the window opens: the device type below must be the last change, and
  # a switchlet that runs would enroll again with a new window.
  sl::uninstall || vlab::die "${SL_SW}: the switchlet was not removed"
  gen="$(sl::open_window)"
  vlab::ssh "${SL_IP}" "sudo mv ${SAVED} ${SAVED}.vlab-096"
else
  gen="$(sl::open_window)"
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
fi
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
passed=yes

vlab::log "PASS: ${SL_SW} completed its first boot, enrolled as $(sl::identity) and applied ${VRF}; tested with ${MODE}"
