#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Tests of the VLAB harness itself, without a lab: run.sh against stub
# scenarios, vlab::sync_saved_config, the helpers of switchlet.sh, the cleanup
# of 042, and the switch-side scripts of 085 (the restore and the IPv6 replay), against stubs of the
# switch's commands and kubectl in a temporary directory. Needs bash, python3,
# jq and timeout(1); runs in about two minutes.
#
#   test/vlab/selftest.sh

# The stub scenarios are written in single quotes on purpose: they expand
# when they run.
# shellcheck disable=SC2016

set -euo pipefail

VLAB_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
S085="${VLAB_DIR}/scenarios/085-frr-migration.sh"
T="$(mktemp -d)"
trap 'rm -rf -- "${T:?}"' EXIT

fails=0
ok() { printf 'ok   %s\n' "$1"; }
fail() {
  printf 'FAIL %s\n' "$1"
  fails=$((fails + 1))
}
# expect NAME COMMAND...: COMMAND must succeed.
expect() {
  local name="$1"
  shift
  if "$@"; then ok "${name}"; else fail "${name}"; fi
}

# ---- run.sh ----------------------------------------------------------------

# lab DIR: a copy of run.sh and lib.sh with the manager check stubbed, and
# an empty scenario directory.
lab() {
  mkdir -p "$1/vlab/scenarios"
  cp "${VLAB_DIR}/run.sh" "${VLAB_DIR}/lib.sh" "$1/vlab/"
  echo 'vlab::manager_running() { true; }' >>"$1/vlab/lib.sh"
}
# scenario DIR FILE HEADER BODY
scenario() {
  printf '#!/usr/bin/env bash\n%s\nsource "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"\n%s\n' "$3" "$4" >"$1/vlab/scenarios/$2.sh"
}
# runsh DIR [VAR=VALUE...]: runs run.sh, its output in DIR/out.
runsh() {
  local d="$1"
  shift
  (cd "${d}" && env VLAB_WORK_DIR="${d}/work" "$@" bash vlab/run.sh >"${d}/out" 2>&1)
}
row() { grep -qF -- "| $2 | $3 |" "$1/out"; }

d="${T}/kill"
lab "${d}"
scenario "${d}" 010-passes '' 'for i in $(seq 200); do echo "line $i"; done; sleep 777 &'
scenario "${d}" 020-killed '# vlab-scenario-kill-after: 2' 'REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/killed-cleanup.log"
trap '"'"'echo "step 1: done" >>"$REPORT"; echo "step 2: started" >>"$REPORT"; while :; do sleep 1; done'"'"' EXIT
sleep 1000 & wait $!'
scenario "${d}" 030-after '' 'echo should not run'
runsh "${d}" VLAB_SCENARIO_TIMEOUT=2 || true
expect "run.sh: a passing scenario passes" row "${d}" passes pass
expect "run.sh: its log is complete" test "$(grep -c '^line' "${d}/work/artifacts/scenarios/passes.log")" = 200
expect "run.sh: what it left running is killed" grep -q 'killing what the scenario left running: .*sleep 777' "${d}/out"
expect "run.sh: a scenario is killed after its kill-after header" row "${d}" killed 'fail (timeout, killed 2s after SIGTERM)'
expect "run.sh: the killed scenario's cleanup report is printed" grep -q '^    step 2: started' "${d}/out"
expect "run.sh: no scenario starts after a kill" row "${d}" after 'fail (not started: killed was killed, lab state unknown)'
expect "run.sh: the summary is printed" grep -q '^passed 1, failed 2, skipped 0' "${d}/out"

d="${T}/afterkill"
lab "${d}"
scenario "${d}" 010-killed '# vlab-scenario-kill-after: 1
# vlab-scenario-after-kill: 20' 'REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/killed-cleanup.log"
if [[ -n "${VLAB_SCENARIO_KILLED:-}" ]]; then echo "LEFT ON spine: read after the kill" >>"$REPORT"; exit 78; fi
trap '"'"'echo "restore: started" >>"$REPORT"; while :; do sleep 1; done'"'"' EXIT
sleep 1000 & wait $!'
runsh "${d}" VLAB_SCENARIO_TIMEOUT=1 || true
expect "run.sh: a killed scenario with an after-kill header completes its report" grep -q '^    LEFT ON spine: read after the kill' "${d}/out"
expect "run.sh: ... after what it wrote before the kill" grep -q '^    restore: started' "${d}/out"
runsh "${d}" VLAB_SCENARIO_TIMEOUT=5 VLAB_RUN_DEADLINE=$(($(date +%s) + 15)) || true
expect "run.sh: ... and the deadline leaves time for it" row "${d}" killed 'fail (not started: deadline)'

for how in exit78 left-on-exit1 left-on-exit0; do
  d="${T}/${how}"
  lab "${d}"
  case "${how}" in
  exit78) body='exit 78' ;;
  left-on-exit1) body='echo "[t] LEFT ON spine: x" >"${VLAB_ARTIFACTS_DIR}/scenarios/unclean-cleanup.log"; exit 1' ;;
  left-on-exit0) body='echo "LEFT ON spine: x" >"${VLAB_ARTIFACTS_DIR}/scenarios/unclean-cleanup.log"' ;;
  esac
  scenario "${d}" 010-unclean '' "${body}"
  scenario "${d}" 020-after '' 'echo should not run'
  runsh "${d}" || true
  expect "run.sh: ${how} stops the run" row "${d}" after 'fail (not started: unclean left the lab unclean)'
  [[ "${how}" == left-on-exit1 ]] || expect "run.sh: ${how} is reported unclean" row "${d}" unclean 'fail (left the lab unclean)'
done

d="${T}/deadline"
lab "${d}"
scenario "${d}" 010-long '# vlab-scenario-timeout: 40
# vlab-scenario-kill-after: 20' 'echo should not run'
scenario "${d}" 020-short '' 'echo ok'
runsh "${d}" VLAB_SCENARIO_TIMEOUT=5 VLAB_SCENARIO_KILL_AFTER=5 VLAB_RUN_DEADLINE=$(($(date +%s) + 30)) || true
expect "run.sh: a scenario whose timeout and grace do not fit is not started" row "${d}" long 'fail (not started: deadline)'
expect "run.sh: a shorter one that fits runs" row "${d}" short pass

d="${T}/values"
lab "${d}"
scenario "${d}" 010-zero '# vlab-scenario-kill-after: 0
# vlab-scenario-timeout: 0900' 'echo ok'
runsh "${d}" VLAB_SCENARIO_TIMEOUT=5 || true
expect "run.sh: header values 0 and 0900 are ignored" grep -q 'scenario zero (timeout 5s, killed 600s later)' "${d}/out"
for v in VLAB_SCENARIO_KILL_AFTER=0 VLAB_SCENARIO_TIMEOUT=0900 VLAB_RUN_DEADLINE=0123; do
  if runsh "${d}" "${v}"; then fail "run.sh: ${v} is refused"; else expect "run.sh: ${v} is refused" grep -q ERROR "${d}/out"; fi
done

# ---- lib.sh: vlab::sync_saved_config ----------------------------------------

mkdir -p "${T}/syncbin"
printf '#!/bin/bash\nexec "$@"\n' >"${T}/syncbin/sudo"
printf '#!/bin/bash\ncat "$SIM/running.json"\n' >"${T}/syncbin/sonic-cfggen"
cat >"${T}/syncbin/config" <<'EOF'
#!/bin/bash
# The save, and whether the journal had an entry or a free lock meanwhile.
echo "config $*" >>"$SIM/calls"
if [ -d "$SIM/txn" ]; then
  if flock -n "$SIM/txn/.lock" true; then echo "lock free" >>"$SIM/calls"; fi
  if grep -q '"entry"' "$SIM/txn/journal.json" 2>/dev/null; then echo "in flight" >>"$SIM/calls"; fi
fi
cp "$SIM/running.json" "$SIM/saved.json"
exit "${SAVE_RC:-0}"
EOF
chmod +x "${T}/syncbin/"*
idle='{"version":1,"checksum":"x","applied":{"uid":"u","number":5}}'
flying='{"version":1,"checksum":"x","entry":{"id":"e","phase":"Verified"}}'
# syncsim NAME [JOURNAL]: a switch whose running configuration differs from
# the saved one, with JOURNAL as its transaction journal ("none": the
# directory without a journal; without it: no directory at all).
syncsim() {
  SIM="${T}/s-$1"
  mkdir -p "${SIM}"
  : >"${SIM}/calls"
  echo '{"VLAN":{"Vlan1":{"vlanid":"1"}},"SECRETS":{"k":{"password":"hunter2"}}}' >"${SIM}/running.json"
  echo '{"VLAN":{}}' >"${SIM}/saved.json"
  (($# > 1)) || return 0
  mkdir -p "${SIM}/txn"
  [[ "$2" == none ]] || echo "$2" >"${SIM}/txn/journal.json"
}
# sync_saved [VAR=VALUE...]: lib.sh's vlab::sync_saved_config against SIM,
# with an ssh that runs the command here.
sync_saved() {
  env SIM="${SIM}" PATH="${T}/syncbin:${PATH}" VLAB_TXN_DIRS="${SIM}/txn ${SIM}/txn2" VLAB_TXN_SETTLE_WAIT=2 "$@" bash -c '
    set -euo pipefail
    source "$1"
    vlab::ssh() { shift; sed "s#/etc/sonic/config_db.json#${SIM}/saved.json#g" | bash -c "$*"; }
    vlab::sync_saved_config 192.0.2.1' sync "${VLAB_DIR}/lib.sh" >"${SIM}/out" 2>&1 </dev/null
}
saves() { grep -c '^config save -y$' "${SIM}/calls" || true; }
unsaved() { [[ "$(saves)" == 0 && "$(cat "${SIM}/saved.json")" == '{"VLAN":{}}' ]]; }

syncsim nojournal
expect "sync_saved_config: a switch without a transaction journal is saved" sync_saved
expect "sync_saved_config: ... once" test "$(saves)" = 1
expect "sync_saved_config: ... naming the keys that differ" grep -q 'only running: VLAN|Vlan1' "${SIM}/out"
expect "sync_saved_config: ... without their values" bash -c "! grep -q hunter2 '${SIM}/out'"
expect "sync_saved_config: ... and no journal directory is created" test ! -e "${SIM}/txn"
expect "sync_saved_config: an equal configuration passes" sync_saved
expect "sync_saved_config: ... and is not saved again" test "$(saves)" = 1
syncsim empty none
expect "sync_saved_config: a journal directory without a journal is saved" sync_saved
expect "sync_saved_config: ... under the journal's lock" test "$(cat "${SIM}/calls")" = 'config save -y'
expect "sync_saved_config: ... whose file is private, as the engine wants it" test "$(stat -c %a "${SIM}/txn/.lock")" = 600
syncsim idle "${idle}"
expect "sync_saved_config: a journal without an entry is saved" sync_saved
expect "sync_saved_config: ... under the journal's lock" test "$(cat "${SIM}/calls")" = 'config save -y'
syncsim flying "${flying}"
if sync_saved; then fail "sync_saved_config: a transaction that stays in flight refuses"; else ok "sync_saved_config: a transaction that stays in flight refuses"; fi
expect "sync_saved_config: ... and nothing is saved" unsaved
expect "sync_saved_config: ... and the reason names the journal and the phase" grep -q "ERROR: .*in flight in ${SIM}/txn/journal.json (Verified).*was not saved" "${SIM}/out"
syncsim second "${idle}"
mkdir -p "${SIM}/txn2"
echo "${flying}" >"${SIM}/txn2/journal.json"
if sync_saved; then fail "sync_saved_config: a transaction in the second journal refuses"; else ok "sync_saved_config: a transaction in the second journal refuses"; fi
expect "sync_saved_config: ... and nothing is saved" unsaved
syncsim settles "${flying}"
(sleep 2 && echo "${idle}" >"${SIM}/txn/journal.new" && mv "${SIM}/txn/journal.new" "${SIM}/txn/journal.json") &
expect "sync_saved_config: a transaction that settles is waited for" sync_saved VLAB_TXN_SETTLE_WAIT=20
wait
expect "sync_saved_config: ... and saved after it" test "$(cat "${SIM}/calls")" = 'config save -y'
syncsim locked "${idle}"
flock "${SIM}/txn/.lock" sleep 6 &
sleep 0.5
if sync_saved; then fail "sync_saved_config: a journal lock that stays held refuses"; else ok "sync_saved_config: a journal lock that stays held refuses"; fi
expect "sync_saved_config: ... and nothing is saved" unsaved
wait
for bad in '{"version":1,' '[]' '{"version":2}' '{}'; do
  syncsim unreadable "${bad}"
  if sync_saved; then fail "sync_saved_config: the journal ${bad} refuses"; else expect "sync_saved_config: the journal ${bad} refuses" unsaved; fi
done
syncsim savefails "${idle}"
if sync_saved SAVE_RC=1; then fail "sync_saved_config: a failed config save fails"; else ok "sync_saved_config: a failed config save fails"; fi
expect "only vlab::sync_saved_config runs config save" bash -c "! grep -nE 'vlab::ssh .*config save' '${VLAB_DIR}/switchlet.sh' '${VLAB_DIR}'/scenarios/*.sh"

# ---- 042: the cleanup --------------------------------------------------------

S042="${VLAB_DIR}/scenarios/042-vlan-delivery.sh"
awk '/^# ---- cleanup/{p=1} p; /^trap cleanup EXIT$/{exit}' "${S042}" >"${T}/cleanup042.sh"
expect "042: found its cleanup" grep -q '^cleanup() {' "${T}/cleanup042.sh"
mkdir -p "${T}/vlanbin"
cp "${T}/syncbin/sudo" "${T}/vlanbin/"
# CONFIG_DB is a JSON file of rows; APPL_DB has the members of CONFIG_DB, and
# keeps them with APPL_STUCK (an orchagent that does not follow).
cat >"${T}/vlanbin/sonic-db-cli" <<'EOF'
#!/usr/bin/env python3
import json, os, sys
path = os.environ["SIM"] + "/db.json"
db = json.load(open(path))
name, op, args = sys.argv[1], sys.argv[2], sys.argv[3:]
if name == "APPL_DB":
    key = args[0].replace("VLAN_MEMBER_TABLE:", "VLAN_MEMBER|").replace(":", "|")
    print(1 if key in db or os.environ.get("APPL_STUCK") else 0)
elif op == "EXISTS":
    print(1 if args[0] in db else 0)
elif op == "DEL":
    print(len([db.pop(k) for k in args if k in db]))
elif op == "HSET":
    db.setdefault(args[0], {})[args[1]] = args[2]
json.dump(db, open(path, "w"))
EOF
cat >"${T}/vlanbin/sonic-cfggen" <<'EOF'
#!/usr/bin/env python3
import json, os
out = {}
for key, row in json.load(open(os.environ["SIM"] + "/db.json")).items():
    table, _, name = key.partition("|")
    out.setdefault(table, {})[name] = {k: v for k, v in row.items() if k != "NULL"}
print(json.dumps(out))
EOF
printf '#!/bin/bash\n[ -z "${SAVE_RC:-}" ] || exit "$SAVE_RC"\nsonic-cfggen >"$SIM/saved.json"\n' >"${T}/vlanbin/config"
printf '#!/bin/bash\nexit 0\n' >"${T}/vlanbin/pkill"
printf '#!/bin/bash\necho "${VLANMGRD:-Sl}"\n' >"${T}/vlanbin/ps"
printf '#!/bin/bash\nexit 0\n' >"${T}/vlanbin/sleep"
# The SwitchVLANs of the scenario and the SwitchConfig. Deleting them gives
# generation 8, which is applied unless STUCK_GENERATION is set; the agent
# then drops its records, unless KEEP_RECORD is set.
cat >"${T}/vlanbin/kubectl" <<'EOF'
#!/bin/bash
case "$*" in
*"delete switchvlan"*)
  [ -z "${STUCK_OBJECT:-}" ] || exit 1
  rm -f "$SIM/objects"
  if [ -n "${STUCK_GENERATION:-}" ]; then
    echo '{"metadata":{"generation":8},"spec":{"vlans":[{"id":10}]},"status":{"appliedGeneration":7,"failedGeneration":8}}' >"$SIM/sc.json"
  else
    echo '{"metadata":{"generation":8},"spec":{"vlans":[{"id":10}]},"status":{"appliedGeneration":8}}' >"$SIM/sc.json"
    [ -n "${KEEP_RECORD:-}" ] || cp "$SIM/records-before.json" "$SIM/journal/network.json"
    echo '{"claims":["VLAN/a"]}' >"$SIM/ownership.json"
  fi
  ;;
*"get switchvlan"*) if [ -e "$SIM/objects" ]; then cat "$SIM/objects"; fi ;;
*"get switchconfig"*) cat "$SIM/sc.json" ;;
esac
EOF
chmod +x "${T}/vlanbin/"*
# cleanup042 NAME RC [VAR=VALUE...]: a switch as a scenario that ended with RC
# in the middle leaves it, and the scenario's cleanup; prints its exit code.
cleanup042() {
  local name="$1" rc="$2"
  shift 2
  local SIM="${T}/v-${name}" out=0
  mkdir -p "${SIM}/journal" "${SIM}/txn" "${SIM}/art"
  # Vlan10 is not the scenario's.
  local foreign='"VLAN|Vlan10":{"vlanid":"10"},"VLAN_MEMBER|Vlan10|Ethernet0":{"tagging_mode":"tagged"}'
  echo "{${foreign},\"INTERFACE|Ethernet120\":{\"NULL\":\"NULL\"},\"INTERFACE|Ethernet120|10.0.0.60/31\":{\"NULL\":\"NULL\"}}" >"${SIM}/db.json"
  echo '{"records":{"VLAN|10":{"kind":"VLAN","owner_id":"a"}}}' >"${SIM}/records-before.json"
  cp "${SIM}/records-before.json" "${SIM}/journal/network.json"
  echo '{"claims":["VLAN/a"]}' >"${SIM}/ownership.json"
  env SIM="${SIM}" PATH="${T}/vlanbin:${PATH}" VLAB_TXN_DIRS="${SIM}/txn" VLAB_TXN_SETTLE_WAIT=1 "$@" bash -c '
    set -euo pipefail
    source "$1"
    kubectl() { command kubectl "$@"; }
    # The waits of the cleanup, one try each.
    vlab::wait_for() { shift 3; "$@"; }
    vlab::ssh() { shift; [[ -z "${NO_SSH:-}" || ! -e "${SIM}/seeded" ]] || return 255; sed "s#/etc/sonic/config_db.json#${SIM}/saved.json#g" | bash -c "$*"; }
    sw=leaf ip=192.0.2.1 P=vlab-042 V1=742 V2=743 V3=744 SC_NAMESPACE=x VLAB_ARTIFACTS_DIR="${SIM}/art"
    ports=(Ethernet116 Ethernet120 Ethernet124)
    journal_dir="${SIM}/journal" ownership_file="${SIM}/ownership.json"
    cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" </dev/null; }
    sc_field() { echo "?"; }
    source "$2"
    printf "INTERFACE|Ethernet120\nINTERFACE|Ethernet120|10.0.0.60/31\n" >"${work}/interfaces"
    switch_state running >"${work}/running" </dev/null
    switch_state records >"${work}/records" </dev/null
    if [[ -z "${NOT_SEEDED:-}" ]]; then
      seeded=1
      touch "${SIM}/seeded"
      cp "${SIM}/db.json" "${SIM}/db-before.json"
      # In the middle of the scenario, saved by a confirmed transaction.
      echo "{'"${foreign//\"/\\\"}"',\"VLAN|Vlan742\":{\"vlanid\":\"742\"},\"VLAN_MEMBER|Vlan742|Ethernet116\":{\"tagging_mode\":\"tagged\"},\"VLAN|Vlan743\":{\"vlanid\":\"743\"},\"VLAN_MEMBER|Vlan743|Ethernet120\":{\"tagging_mode\":\"untagged\"}}" >"${SIM}/db.json"
      sonic-cfggen >"${SIM}/saved.json"
      echo "{\"records\":{\"VLAN|10\":{\"owner_id\":\"a\"},\"VLAN|742\":{\"owner_id\":\"v1\"},\"VLAN|743\":{\"owner_id\":\"v2\"}}}" >"${SIM}/journal/network.json"
      echo "{\"claims\":[\"VLAN/a\",\"VLAN/v1\",\"VLAN/v2\"]}" >"${SIM}/ownership.json"
      echo "{\"metadata\":{\"generation\":7},\"spec\":{\"vlans\":[{\"id\":10},{\"id\":742}]},\"status\":{\"appliedGeneration\":7}}" >"${SIM}/sc.json"
      echo switchvlan/vlab-042-1 >"${SIM}/objects"
    fi
    exit '"${rc}" clean042 "${VLAB_DIR}/lib.sh" "${T}/cleanup042.sh" >"${SIM}/out" 2>&1 </dev/null || out=$?
  echo "${out}"
}
report042() { cat "${T}/v-$1/art/scenarios/vlan-delivery-cleanup.log"; }
left042() { grep -qE "LEFT ON leaf: .*$2" <<<"$(report042 "$1")"; }
clean042() { grep -q 'finished' <<<"$(report042 "$1")" && ! grep -q 'LEFT ON' <<<"$(report042 "$1")" && cmp -s <(jq -S . "${T}/v-$1/db.json") <(jq -S . "${T}/v-$1/db-before.json"); }

expect "042 cleanup: a failed scenario keeps its exit code" test "$(cleanup042 fails 1)" = 1
expect "042 cleanup: ... and leaves the switch as before" clean042 fails
expect "042 cleanup: ... with that saved" bash -c "! grep -q 'Vlan74' '${T}/v-fails/saved.json' && grep -q 10.0.0.60/31 '${T}/v-fails/saved.json'"
expect "042 cleanup: a passed scenario passes" test "$(cleanup042 passes 0)" = 0
expect "042 cleanup: a scenario that changed nothing keeps its exit code" test "$(cleanup042 unseeded 77 NOT_SEEDED=1)" = 77
expect "042 cleanup: a generation that is not applied exits 78" test "$(cleanup042 stuck 1 STUCK_GENERATION=1)" = 78
expect "042 cleanup: ... says so" left042 stuck 'no generation without .* was applied'
expect "042 cleanup: ... and removes nothing by hand" grep -q 'Vlan742|Ethernet116' "${T}/v-stuck/db.json"
expect "042 cleanup: ... and names the records left" left042 stuck 'VLAN records .*VLAN.742 owner v1'
expect "042 cleanup: a SwitchVLAN that stays exits 78" test "$(cleanup042 object 1 STUCK_OBJECT=1)" = 78
expect "042 cleanup: ... and is named" left042 object 'SwitchVLANs left: switchvlan/vlab-042-1'
expect "042 cleanup: a journal record that stays exits 78, also after a pass" test "$(cleanup042 record 0 KEEP_RECORD=1)" = 78
expect "042 cleanup: ... and is named" left042 record 'network journal record VLAN.742'
expect "042 cleanup: a port that stays in APPL_DB exits 78" test "$(cleanup042 appl 1 APPL_STUCK=1)" = 78
expect "042 cleanup: ... and is reported" left042 appl 'stay in its VLANs in APPL_DB'
expect "042 cleanup: a failed save exits 78" test "$(cleanup042 save 1 SAVE_RC=1)" = 78
expect "042 cleanup: ... and is reported" left042 save 'config_db.json is not as before'
expect "042 cleanup: a halted vlanmgrd exits 78" test "$(cleanup042 vlanmgrd 1 VLANMGRD=Tl)" = 78
expect "042 cleanup: ... and is reported" left042 vlanmgrd 'vlanmgrd does not run'
expect "042 cleanup: a switch that does not answer exits 78" test "$(cleanup042 nossh 1 NO_SSH=1)" = 78
expect "042 cleanup: ... and is reported" left042 nossh 'cannot be read'

# ---- 085: the restore ------------------------------------------------------

# The scripts 085 runs on the switch, cut from the scenario.
awk '/^restore_config\(\) \{/{f=1} f&&/<<.EOF.$/{p=1;next} p&&/^EOF$/{exit} p' "${S085}" >"${T}/restore.sh"
awk "/^STATE_PY='\$/{p=1;next} p&&/^'\$/{exit} p" "${S085}" >"${T}/state.py"
awk '/^ipv6_replay\(\) \{/{f=1} f&&/<<.EOS.$/{p=1;next} p&&/^EOS$/{exit} p' "${S085}" >"${T}/replay.sh"
for f in restore.sh state.py replay.sh; do
  expect "085: found its ${f}" test -s "${T}/${f}"
done

mkdir -p "${T}/bin"
cat >"${T}/bin/docker" <<'EOF'
#!/bin/bash
echo "docker $*" >>"$SIM/calls"
case "$1" in
stop)
  # Whether the txn journal lock is held while the agent stops.
  if flock -n "$SIM/txn/.lock" true; then echo free >"$SIM/lock-at-stop"; else echo held >"$SIM/lock-at-stop"; fi
  # A transaction the agent began just before it stopped; the watchdog
  # rolls it back after DOCKER_STOP_INFLIGHT seconds.
  if [ -n "${DOCKER_STOP_INFLIGHT:-}" ]; then
    echo '{"version":1,"checksum":"y","entry":{"id":"e2","phase":"Applying"}}' >"$SIM/txn/journal.json"
    (sleep "${DOCKER_STOP_INFLIGHT}" && echo '{"version":1,"checksum":"z","applied":{"uid":"u","number":9}}' >"$SIM/txn/journal.json") >/dev/null 2>&1 &
  fi
  exit "${DOCKER_STOP_RC:-0}"
  ;;
inspect) echo "${AGENT_RUNNING:-false}" ;;
esac
EOF
cat >"${T}/bin/systemctl" <<'EOF'
#!/bin/bash
echo "systemctl $*" >>"$SIM/calls"
case "$*" in
"is-active --quiet "*) exit 0 ;;
"is-active "*) echo "${SERVICE_STATE:-inactive}"; exit 3 ;;
"start "*) exit "${TIMER_START_RC:-0}" ;;
esac
EOF
cat >"${T}/bin/config" <<'EOF'
#!/bin/bash
echo "config $*" >>"$SIM/calls"
# The end of the ssh session: SIGHUP for the restore, which runs timeout,
# which runs this.
[ -z "${RELOAD_HUP:-}" ] || kill -HUP "$(ps -o ppid= -p "$PPID" | tr -d ' ')"
sleep "${RELOAD_SLEEP:-0}"
exit "${RELOAD_RC:-0}"
EOF
printf '#!/bin/bash\ntrue\n' >"${T}/bin/sync"
chmod +x "${T}/bin/"*

# restore NAME [VAR=VALUE...]: a switch with the state 085 leaves, the
# changes VAR=VALUE asks for, and the restore; prints its exit code.
restore() {
  local name="$1"
  shift
  local SIM="${T}/r-${name}"
  mkdir -p "${SIM}/journal/frr-migration" "${SIM}/jbackup" "${SIM}/etc" "${SIM}/txn" "${SIM}/host"
  local vlan='"VLAN|Vlan10":{"kind":"VLAN","owner_id":"a"}'
  echo "{\"checksum\":\"b\",\"version\":1,\"records\":{${vlan}}}" >"${SIM}/jbackup/network.json"
  echo "{\"checksum\":\"b\",\"version\":1,\"records\":{${vlan}}}" >"${SIM}/journal/network.json"
  echo '{"version":1,"checksum":"x","applied":{"uid":"u","number":5}}' >"${SIM}/txn/journal.json"
  echo '{"version":1,"switchConfigUID":"u","generation":5,"claims":["VLAN/a"]}' >"${SIM}/txn/ownership.json"
  echo '{"management":{}}' >"${SIM}/host/host.json"
  touch "${SIM}/host/lock"
  local before
  before="$(python3 -c "$(cat "${T}/state.py")" "${SIM}/txn" "${SIM}/txn/ownership.json" "${SIM}/host" "${SIM}/journal")"
  # What 085 changes itself.
  echo "{\"checksum\":\"n\",\"version\":1,\"records\":{${vlan},\"FRRMigration|unified\":{\"kind\":\"FRRMigration\",\"owner_id\":\"u\"}}}" >"${SIM}/journal/network.json"
  echo launch >"${SIM}/journal/frr-migration/launch.json"
  echo '{"version":1,"checksum":"y","applied":{"uid":"u","number":9}}' >"${SIM}/txn/journal.json"
  echo '{"uptime":99}' >"${SIM}/txn/watchdog.json"
  echo '{"version":1,"switchConfigUID":"u","generation":9,"claims":["FRRMigration/u","VLAN/a"]}' >"${SIM}/txn/ownership.json"
  echo 1 >"${SIM}/host/lock"
  echo before >"${SIM}/backup.json"
  echo during >"${SIM}/etc/config_db.json"
  local v
  for v in "$@"; do
    case "${v}" in
    CHANGE_CLAIM=1) sed -i 's#"VLAN/a"#"VLAN/a","VRF/x"#' "${SIM}/txn/ownership.json" ;;
    CHANGE_RECORD=1) sed -i 's/"owner_id":"a"/"owner_id":"b"/' "${SIM}/journal/network.json" ;;
    HOST_PENDING=1) echo '{"management":{},"pending":{"id":"h"}}' >"${SIM}/host/host.json" ;;
    UNREADABLE=1) echo '{"version":1,' >"${SIM}/txn/journal.json" ;;
    IN_FLIGHT=*)
      echo '{"version":1,"checksum":"y","entry":{"id":"e","phase":"Verified"}}' >"${SIM}/txn/journal.json"
      # Settles after the given seconds; never with "never".
      if [[ "${v#*=}" != never ]]; then
        (sleep "${v#*=}" && echo '{"version":1,"checksum":"z","applied":{"uid":"u","number":10}}' >"${SIM}/txn/journal.json") &
      fi
      ;;
    esac
  done
  sed "s#/etc/sonic/config_db.json#${SIM}/etc/config_db.json#" "${T}/restore.sh" >"${SIM}/restore.sh"
  local rc=0
  env SIM="${SIM}" PATH="${T}/bin:${PATH}" "$@" bash "${SIM}/restore.sh" agent "${SIM}/backup.json" "${SIM}/jbackup" "${SIM}/journal" \
    "$(cat "${T}/state.py")" "${before}" "${SIM}/txn" "${SIM}/txn/ownership.json" "${SIM}/host" 6 2 "${SIM}/progress" \
    2>"${SIM}/err" </dev/null || rc=$?
  wait
  echo "${rc}"
}
restored() { [[ "$(cat "${T}/r-$1/etc/config_db.json")" == before && ! -e "${T}/r-$1/journal/frr-migration" ]]; }
untouched() { [[ "$(cat "${T}/r-$1/etc/config_db.json")" == during && -e "${T}/r-$1/backup.json" ]]; }
# steps NAME prints the steps the restore recorded, on one line.
steps() { sed 's/^\[[^]]*\] //' "${T}/r-$1/progress" | paste -sd, ; }
stopped_agent() { grep -q '^docker stop' "${T}/r-$1/calls"; }

expect "085 restore: the scenario's own changes restore" test "$(restore ok)" = 0
expect "085 restore: ... and it is restored" restored ok
expect "085 restore: a transaction in flight that settles is waited for" test "$(restore settles IN_FLIGHT=2)" = 0
expect "085 restore: ... before the agent is stopped" grep -q 'transactions settled: txn-applied-generation 10' "${T}/r-settles/err"
expect "085 restore: a transaction that stays in flight refuses with exit 4" test "$(restore stuck IN_FLIGHT=never)" = 4
expect "085 restore: ... without stopping the agent" bash -c "! grep -q '^docker stop' '${T}/r-stuck/calls' 2>/dev/null"
expect "085 restore: ... and changes nothing" untouched stuck
expect "085 restore: the agent stops under the txn journal lock" grep -qx held "${T}/r-ok/lock-at-stop"
expect "085 restore: a transaction begun just before the stop is waited for" test "$(restore stopsettles DOCKER_STOP_INFLIGHT=2)" = 0
expect "085 restore: ... and it is restored" restored stopsettles
expect "085 restore: one that stays after the stop refuses with exit 5" test "$(restore stopstuck DOCKER_STOP_INFLIGHT=never)" = 5
expect "085 restore: ... and changes nothing" untouched stopstuck
expect "085 restore: an unreadable txn journal refuses with exit 4" test "$(restore unreadable UNREADABLE=1)" = 4
expect "085 restore: ... without stopping the agent" bash -c "! grep -q '^docker stop' '${T}/r-unreadable/calls' 2>/dev/null"
expect "085 restore: ... and changes nothing" untouched unreadable
expect "085 restore: another ownership claim refuses" test "$(restore claim CHANGE_CLAIM=1)" = 2
expect "085 restore: another network record refuses" test "$(restore record CHANGE_RECORD=1)" = 2
expect "085 restore: a pending host transaction refuses" test "$(restore host HOST_PENDING=1)" = 2
expect "085 restore: the agent still running refuses" test "$(restore agent AGENT_RUNNING=true)" = 2
expect "085 restore: a recovery that keeps running refuses" test "$(restore recovery SERVICE_STATE=activating)" = 2
expect "085 restore: ... and is never stopped" bash -c "! grep -q 'stop sonic-operator-host-recovery.service' '${T}/r-recovery/calls'"
expect "085 restore: the timer not starting after a restore is exit 3" test "$(restore timer TIMER_START_RC=1)" = 3
expect "085 restore: a failed reload is exit 1 with the backups kept" test "$(restore reload RELOAD_RC=1)" = 1
expect "085 restore: ... backups kept" test -e "${T}/r-reload/backup.json"
expect "085 restore: stopped the agent when it restored" stopped_agent ok
expect "085 restore: a reload that hangs is stopped, exit 1" test "$(restore hang RELOAD_SLEEP=30)" = 1
expect "085 restore: ... and is named" grep -q 'config reload did not finish within 2s' "${T}/r-hang/err"
expect "085 restore: ... with the backups kept" test -e "${T}/r-hang/backup.json"
expect "085 restore: ... and the timer started again" grep -q 'systemctl start sonic-operator-host-recovery.timer' "${T}/r-hang/calls"
expect "085 restore: it survives the end of its session" test "$(restore hup RELOAD_HUP=1)" = 0
expect "085 restore: its record of a restore" test "$(steps ok)" = "step settling,step agent-stopped,step restoring,step reloading,step restored,exit 0"
expect "085 restore: ... of one whose session ended" test "$(steps hup)" = "$(steps ok)"
expect "085 restore: ... of one that refused with the agent running" test "$(steps stuck)" = "step settling,exit 4"
expect "085 restore: ... of one that refused with the agent stopped" test "$(steps stopstuck)" = "step settling,step agent-stopped,exit 5"
expect "085 restore: ... of a reload that hangs" test "$(steps hang)" = "step settling,step agent-stopped,step restoring,step reloading,exit 1"
expect "085 restore: ... of one whose timer does not start" test "$(steps timer)" = "step settling,step agent-stopped,step restoring,step reloading,step restored,exit 3"

expect "085: diagnose bounds its commands on the switch" bash -c "sed -n '/^diagnose() {/,/^}/p' '${S085}' | grep -q 'vlab::ssh .*timeout -k 10 60 '"

# ---- 085: the report after a kill --------------------------------------------

mkdir -p "${T}/killbin"
cp "${T}/syncbin/sudo" "${T}/killbin/"
printf '#!/bin/bash\n[ -n "${RUNNING:-}" ]\n' >"${T}/killbin/pgrep"
printf '#!/bin/bash\necho "${VMNAME:-spine}"\n' >"${T}/killbin/hostname"
printf '#!/bin/bash\n[ -n "${NO_DOCKER0:-}" ] || echo "multicast ff00::/8 proto kernel metric 256"\n' >"${T}/killbin/ip"
printf '#!/bin/bash\necho "${OBJECT:-}"\n' >"${T}/killbin/kubectl"
cat >"${T}/killbin/systemctl" <<'EOF'
#!/bin/bash
case "$*" in
*timer) echo "${TIMER:-active}" ;;
*) echo active ;;
esac
EOF
cat >"${T}/killbin/docker" <<'EOF'
#!/bin/bash
[ "${AGENT:-true}" != absent ] || exit 1
case "$*" in
*Running*) echo "${AGENT:-true}" ;;
*Args*) echo "[-port 57400 ${AGENT_FLAGS:--write-ceiling=base,network} -x]" ;;
esac
EOF
chmod +x "${T}/killbin/"*
# killed NAME PROGRESS STATE [VAR=VALUE...]: 085 as run.sh calls it after a
# kill. PROGRESS: the steps the restore recorded (separated by commas;
# empty: no record). STATE: assignments for its state file ("none": no
# file). A backup exists unless the restore reached "restored".
killed() {
  local name="$1" progress="$2" state="$3" step out=0
  shift 3
  local SIM="${T}/k-${name}"
  mkdir -p "${SIM}/vlab/scenarios" "${SIM}/work" "${SIM}/conf/eth0" "${SIM}/conf/eth1"
  cp "${S085}" "${SIM}/vlab/scenarios/"
  cp "${VLAB_DIR}/lib.sh" "${SIM}/vlab/"
  cat >>"${SIM}/vlab/lib.sh" <<'EOF'
vlab::ssh() {
  shift
  [ -z "${NO_SSH:-}" ] || return 255
  sed "s#/root/vlab-085#${SIM}/vlab-085#g; s#/proc/sys/net/ipv6/conf#${SIM}/conf#g" | bash -c "$*" | sed "s#${SIM}/vlab-085#/root/vlab-085#g"
}
EOF
  echo 1 >"${SIM}/conf/eth0/accept_ra_pinfo"
  echo "${ETH1_OFF:-0}" >"${SIM}/conf/eth1/disable_ipv6"
  if [[ -n "${progress}" ]]; then
    while read -r step; do echo "[10:00:00] ${step}"; done < <(tr ',' '\n' <<<"${progress}") >"${SIM}/vlab-085-progress"
  fi
  if [[ "${state}" != none ]]; then
    [[ "${progress}" == *restored* || "${state}" != *stripped* ]] || touch "${SIM}/vlab-085-config_db.json" "${SIM}/vlab-085-network-journal"
    echo "sw=spine ip=192.0.2.1 txn_dir=/txn journal_dir=/net vm_hostname=spine ${state}" >"${SIM}/work/frr-migration.state"
  fi
  env SIM="${SIM}" PATH="${T}/killbin:${PATH}" VLAB_WORK_DIR="${SIM}/work" VLAB_SCENARIO_KILLED=1 "$@" \
    bash "${SIM}/vlab/scenarios/085-frr-migration.sh" >"${SIM}/out" 2>&1 </dev/null || out=$?
  echo "${out}"
}
killed_report() { cat "${T}/k-$1/work/artifacts/scenarios/frr-migration-cleanup.log"; }
says() { grep -qE "LEFT ON spine: .*$2" <<<"$(killed_report "$1")"; }
silent() { ! says "$1" "$2"; }

done_steps="step settling,step agent-stopped,step restoring,step reloading,step restored,exit 0"
expect "085 killed: before it changed anything exits 78" test "$(killed early "" none)" = 78
expect "085 killed: ... and says so" grep -q 'LEFT ON .*killed before it changed anything' <<<"$(killed_report early)"
expect "085 killed: during the migration exits 78" test "$(killed body "" "stripped=yes restarted=yes" AGENT_FLAGS=-write-ceiling=base,frr-migration)" = 78
expect "085 killed: ... the restore did not start, the backups are named" says body 'the restore did not start.*/root/vlab-085-config_db.json'
expect "085 killed: ... and the agent runs with the scenario's flags" says body "runs with the scenario's flags"
killed stopped "step settling,step agent-stopped,exit 5" "stripped=yes" AGENT=false >/dev/null
expect "085 killed: a restore that refused left the configuration unchanged" says stopped 'ended \(exit 5\) before it changed them'
expect "085 killed: ... and the agent stopped" says stopped 'does not run \(false\)'
killed reload "step settling,step agent-stopped,step restoring,step reloading,exit 1" "stripped=yes" AGENT=false >/dev/null
expect "085 killed: a failed reload is named" says reload 'not reloaded completely'
killed half "step settling,step agent-stopped,step restoring" "stripped=yes" AGENT=false >/dev/null
expect "085 killed: a restore that ended in the middle is named" says half 'may be half restored'
killed running "step settling" "stripped=yes" RUNNING=1 VLAB_KILLED_WAIT=0 >/dev/null
expect "085 killed: a restore that still runs is named" says running 'still runs'
killed finished "${done_steps}" "stripped=yes restarted=yes" AGENT=false >/dev/null
expect "085 killed: a restore that finished on its own: only the agent is stopped" says finished 'does not run \(false\)'
expect "085 killed: ... and no restore by hand is asked for" silent finished 'config reload'
killed timer "${done_steps}" "stripped=yes" TIMER=inactive VMNAME=sonic >/dev/null
expect "085 killed: a stopped timer is named" says timer 'host-recovery.timer is inactive'
expect "085 killed: a changed hostname is named" says timer 'hostname is sonic, it was spine'
killed late "" "stripped=restored" >/dev/null
expect "085 killed: after a complete cleanup nothing is asked for" says late 'nothing found by this check'
expect "085 killed: ... also no restore" silent late 'config reload'
ETH1_OFF=1 killed ipv6 "${done_steps}" "stripped=yes eth0_changed=yes eth0_ra_pinfo=1 extra_ifs=eth1 docker0_multicast=yes" NO_DOCKER0=1 >/dev/null
expect "085 killed: IPv6 left off is named" says ipv6 'IPv6 is off on eth1'
expect "085 killed: a missing docker0 route is named" says ipv6 'docker0 lacks'
killed object "" "stripped=yes" OBJECT=switchfrrmigration/x >/dev/null
expect "085 killed: a resource that stays is named" says object 'may still be present: switchfrrmigration/x'
expect "085 killed: a switch that does not answer exits 78" test "$(killed nossh "" "stripped=yes" NO_SSH=1)" = 78
expect "085 killed: ... and is named" says nossh 'cannot be read: 192.0.2.1 does not answer'

# ---- 085: the IPv6 replay --------------------------------------------------

# A stub ip(8) over a table file of "DEV|ROUTE" lines, with the kernel's
# IPv6 rules for routes of the same prefix, table and metric on different
# devices (such as "multicast ff00::/8 table local metric 256", which every
# interface has): "add" refuses one if any device has it (File exists),
# "append" adds it next to the others and refuses only an identical one on
# the same device, and "replace" takes over the first of them whatever its
# device.
cat >"${T}/bin/ip" <<'EOF'
#!/bin/bash
db="$SIM/routes"
touch "${db}"
key() { sed -E 's/ (proto|pref) [^ ]+//g' <<<"$1"; }
case "$*" in
"-6 -o addr show dev "*) exit 0 ;;
"-6 route show table all dev "*) grep "^${*: -1}|" "${db}" | cut -d'|' -f2- ;;
"-6 route show table local dev "*) grep "^${*: -1}|.* table local" "${db}" | cut -d'|' -f2- ;;
"-6 route add "* | "-6 route append "* | "-6 route replace "*)
  [ ! -e "$SIM/readonly" ] || { echo "RTNETLINK answers: Operation not permitted" >&2; exit 2; }
  op="$3"
  shift 3
  dev="" route=""
  while (($#)); do
    if [ "$1" = dev ]; then dev="$2"; shift 2; else route="${route:+${route} }$1"; shift; fi
  done
  case " ${route} " in *" pref "*) ;; *) route="${route} pref medium" ;; esac
  k="$(key "${route}")"
  first="" same=""
  while IFS='|' read -r d r; do
    [ "$(key "${r}")" = "${k}" ] || continue
    [ -n "${first}" ] || first="${d}|${r}"
    [ "${d}" != "${dev}" ] || same=1
  done <"${db}"
  case "${op}" in
  add) [ -z "${first}" ] || { echo "RTNETLINK answers: File exists" >&2; exit 2; } ;;
  append) [ -z "${same}" ] || { echo "RTNETLINK answers: File exists" >&2; exit 2; } ;;
  replace)
    if [ -n "${first}" ]; then
      grep -vxF -- "${first}" "${db}" >"${db}.new"
      mv "${db}.new" "${db}"
    fi
    ;;
  esac
  echo "${dev}|${route}" >>"${db}"
  ;;
*) exit 1 ;;
esac
EOF
printf '#!/bin/bash\nexec "$@"\n' >"${T}/bin/sudo"
chmod +x "${T}/bin/ip" "${T}/bin/sudo"
mc='multicast ff00::/8 table local proto kernel metric 256 pref medium'
# v6 NAME ROUTES...: a switch whose route table has ROUTES ("DEV|ROUTE").
v6() {
  SIM="${T}/v6-$1"
  shift
  mkdir -p "${SIM}"
  printf '%s\n' "$@" >"${SIM}/routes"
}
# replay: 085's IPv6 replay of a snapshot with eth0's multicast route.
replay() {
  printf 'route eth0 %s\n' "${mc}" >"${SIM}/state"
  sed 's/^sleep [0-9]*$/:/; s/^  sleep 5$/  :/' "${T}/replay.sh" >"${SIM}/replay.sh"
  env SIM="${SIM}" PATH="${T}/bin:${PATH}" bash "${SIM}/replay.sh" "${SIM}/state" 2>"${SIM}/err"
}
# docker0_step: the command 085's cleanup runs to put docker0's multicast
# route back, cut from the scenario.
docker0_cmd="$(sed -n 's/^ *if vlab::ssh "${ip}" "\(.*dev docker0 table local.*\)"; then$/\1/p' "${S085}")"
expect "085 cleanup: found the docker0 step" test -n "${docker0_cmd}"
docker0_step() { env SIM="${SIM}" PATH="${T}/bin:${PATH}" bash -c "${docker0_cmd}" 2>"${SIM}/err"; }
count() { grep -cxF -- "$1" "${SIM}/routes"; }

v6 stub "eth0|${mc}"
env SIM="${SIM}" PATH="${T}/bin:${PATH}" ip -6 route replace multicast ff00::/8 dev docker0 table local proto kernel metric 256
expect "stub ip: replace takes eth0's route over to docker0, as in the lab run" test "$(count "eth0|${mc}")" = 0

v6 lab "docker0|${mc}"
expect "085 replay: eth0's lost multicast route comes back next to docker0's" replay
expect "085 replay: ... on eth0" test "$(count "eth0|${mc}")" = 1
v6 present "eth0|${mc}" "docker0|${mc}"
expect "085 replay: a route that is there already passes (append refuses an identical one)" replay
expect "085 replay: ... and is not added twice" test "$(count "eth0|${mc}")" = 1
v6 missing "docker0|${mc}"
touch "${SIM}/readonly"
rc=0
replay || rc=$?
expect "085 replay: a route that cannot be added fails the replay" test "${rc}" = 1
expect "085 replay: ... and is named" grep -qF "not restored: route ${mc} on eth0" "${SIM}/err"

v6 docker0 "eth0|${mc}"
expect "085 cleanup: the docker0 step runs" docker0_step
expect "085 cleanup: ... docker0 has its multicast route back" test "$(count "docker0|${mc}")" = 1
expect "085 cleanup: ... and eth0 keeps its own" test "$(count "eth0|${mc}")" = 1
expect "085 cleanup: the docker0 step again changes nothing" docker0_step
expect "085 cleanup: ... still one route each" test "$(count "docker0|${mc}")$(count "eth0|${mc}")" = 11

# ---- switchlet.sh: sl::forget_push -------------------------------------------

mkdir -p "${T}/forgetbin"
printf '#!/bin/bash\nexec "$@"\n' >"${T}/forgetbin/sudo"
printf '#!/bin/bash\necho "docker $*" >>"$SIM/calls"\n' >"${T}/forgetbin/docker"
printf '#!/bin/bash\necho "systemctl $*" >>"$SIM/calls"\n[ "$1" != show ] || echo inactive\n' >"${T}/forgetbin/systemctl"
chmod +x "${T}/forgetbin/"*
# forgetsim NAME JOURNAL: a switch with records of push delivery and JOURNAL
# as its transaction journal.
forgetsim() {
  SIM="${T}/f-$1"
  mkdir -p "${SIM}/network" "${SIM}/txn" "${SIM}/host"
  : >"${SIM}/calls"
  echo '{"records":{"Port|Ethernet0":{}}}' >"${SIM}/network/network.json"
  echo '{"claims":["Port/uid"]}' >"${SIM}/txn/ownership.json"
  echo "$2" >"${SIM}/txn/journal.json"
  : >"${SIM}/txn/.lock"
}
forget_push() {
  env SIM="${SIM}" PATH="${T}/forgetbin:${PATH}" SL_JOURNAL_DIRS="${SIM}/network ${SIM}/txn ${SIM}/host ${SIM}/missing" bash -c '
    set -euo pipefail
    source "$1/lib.sh"
    source "$1/switchlet.sh"
    vlab::ssh() { shift; bash -c "$*"; }
    SL_IP=192.0.2.1
    sl::forget_push' forget "${VLAB_DIR}" >"${SIM}/out" 2>&1
}
forgetsim idle "${idle}"
expect "forget_push: the journals of an idle switch are cleared" forget_push
expect "forget_push: ... and nothing is left in them" test -z "$(find "${SIM}/network" "${SIM}/txn" "${SIM}/host" -mindepth 1)"
expect "forget_push: ... the directories stay" test -d "${SIM}/network" -a -d "${SIM}/txn" -a -d "${SIM}/host"
expect "forget_push: ... with the agent and the watchdog's timer stopped, and only the timer started again" \
  test "$(grep -vE 'is-active|show' "${SIM}/calls" | cut -d ' ' -f 1,2 | paste -sd,)" = "docker stop,systemctl stop,systemctl start"
forgetsim flying "${flying}"
forget_push_refused() { ! forget_push; }
expect "forget_push: a transaction in flight is refused" forget_push_refused
expect "forget_push: ... nothing is removed" test -s "${SIM}/network/network.json" -a -s "${SIM}/txn/ownership.json" -a -s "${SIM}/txn/journal.json"
expect "forget_push: ... it says why" grep -q 'transaction is in flight' "${SIM}/out"
expect "forget_push: ... and the agent and the timer run again" test "$(tail -n 2 "${SIM}/calls" | cut -d ' ' -f 1,2 | paste -sd,)" = "docker start,systemctl start"

# ---- lib.sh: VLAB_DELIVERY ----------------------------------------------------

# setting VAR [NAME=VALUE...]: prints VAR as lib.sh sets it.
setting() {
  local var="$1"
  shift
  env -u VLAB_ENROLLMENT -u VLAB_ZTP_INSTALL -u VLAB_MANAGER_ARGS -u VLAB_DELIVERY "$@" \
    bash -c 'source "$1/lib.sh"; printf "%s\n" "${!2}"' setting "${VLAB_DIR}" "${var}" 2>&1
}
refused_setting() { ! setting VLAB_DELIVERY "$@" >"${T}/setting"; }
expect "VLAB_DELIVERY: push by default" test "$(setting VLAB_DELIVERY)$(setting VLAB_ZTP_INSTALL)" = push
expect "VLAB_DELIVERY: switchlet runs enrollment and installs by ZTP" \
  test "$(setting VLAB_ENROLLMENT VLAB_DELIVERY=switchlet)$(setting VLAB_ZTP_INSTALL VLAB_DELIVERY=switchlet)" = 11
expect "VLAB_DELIVERY: ... with the compiler and staged rollouts" \
  grep -q -- '--enable-switchconfig-compiler --switchconfig-staged-rollout' <<<"$(setting VLAB_MANAGER_ARGS VLAB_DELIVERY=switchlet)"
expect "VLAB_DELIVERY: another value is refused" refused_setting VLAB_DELIVERY=both
expect "VLAB_DELIVERY: switchlet refuses a manager flag of push delivery" \
  refused_setting VLAB_DELIVERY=switchlet VLAB_MANAGER_ARGS="--observe-only=false --deliver-switchconfig"
expect "VLAB_DELIVERY: ... and names it" grep -q -- 'remove --deliver-switchconfig' "${T}/setting"
expect "VLAB_DELIVERY: ... also with a value" refused_setting VLAB_DELIVERY=switchlet VLAB_MANAGER_ARGS="--allow-host-config=true"

d="${T}/delivery"
lab "${d}"
scenario "${d}" 010-pushonly '' 'vlab::push_only "why"'
mkdir -p "${d}/work"
echo switchlet >"${d}/work/delivery"
mixed() { ! runsh "${d}"; }
expect "run.sh: refuses a lab that was brought up with the other delivery" mixed
expect "run.sh: ... and says so" grep -q 'brought up with VLAB_DELIVERY=switchlet' "${d}/out"
expect "run.sh: runs with the lab's delivery" runsh "${d}" VLAB_DELIVERY=switchlet
expect "push_only: skips in a switchlet lab" grep -q '| pushonly | skip' "${d}/out"
echo push >"${d}/work/delivery"
expect "push_only: runs in a push lab" runsh "${d}"
expect "push_only: ... and passes" row "${d}" pushonly pass

# ---- switchlet.sh: the installed switchlet ------------------------------------

# sl CODE [ARGS...]: runs CODE in a switchlet lab with the helpers; the switch
# is this host, with the stubs of forgetbin.
sl() {
  local code="$1"
  shift
  env SIM="${SIM:-}" PATH="${T}/forgetbin:${PATH}" VLAB_DELIVERY=switchlet SL_INSTALLED_FILES="${SL_INSTALLED_FILES:-}" \
    SL_INSTALLED_STATE="${SL_INSTALLED_STATE:-}" SL_SERIAL_STUB="${SIM:-}/serial" CODE="${code}" bash -c '
    set -euo pipefail
    source "$1/lib.sh"
    source "$1/switchlet.sh"
    shift
    vlab::ssh() { shift; bash -c "$*"; }
    SL_SW=sonic-leaf1 SL_IP=192.0.2.1 SL_DROPIN_DIR="${SIM}/dropin"
    eval "${CODE}"' sl "${VLAB_DIR}" "$@" 2>&1
}
expect "args_value: -FLAG VALUE" test "$(sl 'sl::args_value dir "$@"' -a -dir /x -b)" = /x
expect "args_value: --FLAG=VALUE" test "$(sl 'sl::args_value dir "$@"' --other-dir=/y --dir=/x)" = /x
expect "args_value: a flag without a value" test "$(sl 'sl::args_value a "$@" && echo found' -a -dir /x)" = $'\nfound'
no_flag() { ! sl 'sl::args_value dir "$@"' --other-dir=/y; }
expect "args_value: a missing flag fails" no_flag
expect "ceiling_args: adds a kind once" \
  test "$(sl 'sl::ceiling_args +host "$@"; sl::ceiling_args +host -write-ceiling=base,host' --write-ceiling=base,network -a | paste -sd' ')" = "-write-ceiling=base,network,host -a -write-ceiling=base,host"
expect "ceiling_args: replaces the ceiling" \
  test "$(sl 'sl::ceiling_args observe-only "$@"' -a -write-ceiling base -b | paste -sd' ')" = "-write-ceiling=observe-only -a -b"
no_ceiling() { ! sl 'sl::ceiling_args +host -a'; }
expect "ceiling_args: nothing to add to fails" no_ceiling
expect "cut_prefix: another host of the /30" \
  test "$(sl 'for a in 192.0.2.1 192.0.2.2 192.0.2.6 192.0.2.4; do sl::cut_prefix "$a"; done' | paste -sd' ')" = "192.0.2.2/30 192.0.2.1/30 192.0.2.5/30 192.0.2.5/30"

# systemctl for a unit that stays up as one process, unless CRASHES is there.
cat >"${T}/forgetbin/systemctl" <<'EOF'
#!/bin/bash
echo "systemctl $*" >>"$SIM/calls"
case "$*" in
*MainPID*) if [ -e "$SIM/crashes" ]; then echo "$RANDOM$RANDOM"; else cat "$SIM/pid" 2>/dev/null || echo 4711; fi ;;
show*) echo inactive ;;
esac
EOF
printf '#!/bin/bash\necho "it ended"\n' >"${T}/forgetbin/journalctl"
printf '#!/bin/bash\n' >"${T}/forgetbin/sleep"
chmod +x "${T}/forgetbin/"*

SIM="${T}/installed"
mkdir -p "${SIM}"
: >"${SIM}/calls"
expect "run_agent: the installed switchlet restarts with other flags" sl 'sl::run_agent "$@"' -write-ceiling=base,host --dir=/x
expect "run_agent: ... through a drop-in that replaces ExecStart" \
  test "$(paste -sd'|' "${SIM}/dropin/vlab.conf")" = "[Service]|ExecStart=|ExecStart=/usr/local/sbin/sonic-operator-agent -write-ceiling=base,host --dir=/x"
expect "run_agent: ... loaded before the restart" \
  test "$(grep -E 'daemon-reload|restart' "${SIM}/calls" | cut -d ' ' -f 2 | paste -sd,)" = "daemon-reload,restart"
# A process whose command line is that of an installed switchlet.
(exec -a /usr/local/sbin/sonic-operator-agent python3 -c 'import time; time.sleep(60)' \
  --switchlet --switchlet-serial-number=VLAB-x --write-ceiling=base,network --switchconfig-transactions) &
echo "$!" >"${SIM}/pid"
until grep -q python3 "/proc/$(cat "${SIM}/pid")/comm"; do :; done
expect "agent_args: the flags of the running service, without those of the switchlet" \
  test "$(sl 'sl::agent_args | tail -n 2' | paste -sd' ')" = "--write-ceiling=base,network --switchconfig-transactions"
kill "$(cat "${SIM}/pid")"
rm "${SIM}/pid"
cp "${SIM}/dropin/vlab.conf" "${SIM}/before"
unsafe() { ! sl 'sl::run_agent "$@"' '-a=$(id)' >"${SIM}/out"; }
expect "run_agent: a flag systemd would expand is refused" unsafe
expect "run_agent: ... and the drop-in is unchanged" cmp -s "${SIM}/before" "${SIM}/dropin/vlab.conf"
expect "start_switchlet: runs the unit as it was installed" sl sl::start_switchlet
expect "start_switchlet: ... without the drop-in" test ! -e "${SIM}/dropin"
: >"${SIM}/crashes"
crashing() { ! sl 'sl::run_agent -a' >"${SIM}/out"; }
expect "run_agent: a switchlet that systemd keeps restarting fails" crashing
expect "run_agent: ... with its log" grep -q 'it ended' "${SIM}/out"

# installsim NAME JOURNAL: an installed switchlet with JOURNAL.
installsim() {
  forgetsim "$1" "$2"
  SL_INSTALLED_FILES="${SIM}/binary ${SIM}/unit ${SIM}/missing-file"
  SL_INSTALLED_STATE="${SIM}/network ${SIM}/txn ${SIM}/host ${SIM}/missing"
  : >"${SIM}/binary"
  : >"${SIM}/unit"
  : >"${SIM}/foreign"
}
installsim un-idle "${idle}"
expect "uninstall: an idle switchlet is removed" sl sl::uninstall
expect "uninstall: ... with its files, journals and record" \
  test ! -e "${SIM}/binary" -a ! -e "${SIM}/unit" -a ! -e "${SIM}/network" -a ! -e "${SIM}/txn" -a ! -e "${SIM}/host"
expect "uninstall: ... and nothing else" test -e "${SIM}/foreign"
expect "uninstall: ... the switch reports the lab serial number" test "$(sh "${SIM}/serial")" = VLAB-sonic-leaf1
expect "uninstall: ... nothing is started again" test -z "$(grep ' start ' "${SIM}/calls")"
installsim un-flying "${flying}"
uninstall_refused() { ! sl sl::uninstall >"${SIM}/out"; }
expect "uninstall: a transaction in flight is refused" uninstall_refused
expect "uninstall: ... nothing is removed" test -e "${SIM}/binary" -a -e "${SIM}/unit" -a -s "${SIM}/txn/journal.json" -a -s "${SIM}/txn/ownership.json"
expect "uninstall: ... it says why" grep -q 'transaction is in flight' "${SIM}/out"
expect "uninstall: ... and the switchlet and the timer run again" \
  test "$(grep ' start ' "${SIM}/calls" | cut -d ' ' -f 3 | paste -sd,)" = "sonic-operator-agent.service,sonic-operator-host-recovery.timer,sonic-operator-artifact-supervisor.service"
for phase in Confirmed RolledBack Conflict; do
  installsim "un-${phase}" "{\"phase\":\"${phase}\"}"
  expect "uninstall: a supervisor at rest (${phase}) is removed" sl sl::uninstall
  expect "uninstall: ... with its journal" test ! -e "${SIM}/txn"
done
installsim un-upgrade '{"phase":"AwaitingConfirmation"}'
expect "uninstall: an upgrade in flight is refused" uninstall_refused
expect "uninstall: ... nothing is removed" test -e "${SIM}/binary" -a -s "${SIM}/txn/journal.json"
expect "uninstall: ... it says why" grep -q 'an upgrade is in flight' "${SIM}/out"

echo
if ((fails > 0)); then
  echo "${fails} failed"
  exit 1
fi
echo "all passed"
