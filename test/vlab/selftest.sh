#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Tests of the VLAB harness itself, without a lab: run.sh against stub
# scenarios, vlab::sync_saved_config, the helpers of switchlet.sh and the
# cleanup of 042, against stubs of the switch's commands and kubectl in a
# temporary directory. Needs bash, python3, jq and timeout(1); runs in about a
# minute.
#
#   test/vlab/selftest.sh

# The stub scenarios are written in single quotes on purpose: they expand
# when they run.
# shellcheck disable=SC2016

set -euo pipefail

VLAB_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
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

# A range of numbers, as the workflow splits the scenarios. 008 and 064 are not octal.
d="${T}/range"
lab "${d}"
for n in 008-first 064-last 065-next 099-end; do scenario "${d}" "${n}" '' 'true'; done
# ran DIR: the names of the scenarios that passed, in order.
ran() { sed -n 's/^| \([a-z]*\) | pass |.*/\1/p' "$1/out" | paste -sd ' '; }
rangesh() { (cd "${d}" && env VLAB_WORK_DIR="${d}/work" bash vlab/run.sh "$@" >"${d}/out" 2>&1); }
rangesh 000-064 || true
expect "run.sh: a range runs the scenarios up to its end" test "$(ran "${d}")" = "first last"
rangesh 065-999 || true
expect "run.sh: ... and the next range the others" test "$(ran "${d}")" = "next end"
rangesh 065-999 first || true
expect "run.sh: a range and a name are combined" test "$(ran "${d}")" = "next end first"
if rangesh 010-020; then fail "run.sh: a range without scenarios is refused"; else expect "run.sh: a range without scenarios is refused" grep -q 'no scenario has a number from 010 to 020' "${d}/out"; fi
# The workflow's ranges leave out no scenario.
mapfile -t ranges < <(sed -n 's/.*scenarios="\([0-9]\{3\}-[0-9]\{3\}\)".*/\1/p' "${VLAB_DIR}/../../.github/workflows/vlab.yml")
next=0
for r in "${ranges[@]}"; do
  ((10#${r%-*} == next)) || next=-1
  ((next < 0)) || next=$((10#${r#*-} + 1))
done
expect "vlab.yml: its ranges cover every scenario number once" test "${next}" = 1000
# 070, 098 and 099 skip themselves without these settings, and a skip is no failure.
# lab_of NUMBER prints the workflow's settings of the lab that runs it.
lab_of() {
  awk -v n="$1" '/^            [a-z0-9-]+\)/ { block = "" } { block = block $0 "\n" }
    match($0, /scenarios="[0-9][0-9][0-9]-[0-9][0-9][0-9]"/) { r = substr($0, RSTART + 11, 7); hit = (n + 0 >= substr(r, 1, 3) + 0 && n + 0 <= substr(r, 5, 3) + 0) }
    /;;/ { if (hit) printf "%s", block; hit = 0; block = "" }' "${VLAB_DIR}/../../.github/workflows/vlab.yml"
}
if grep -q 'scenarios=' <<<"$(lab_of 70)" && ! grep -q VLAB_CERT_LIFETIME <<<"$(lab_of 70)"; then ok "vlab.yml: 070 runs with the short certificates"; else fail "vlab.yml: 070 runs with the short certificates"; fi
for n in 98 99; do
  expect "vlab.yml: 0${n} runs with the artifact supervisor" grep -q 'VLAB_SWITCHLET_UPGRADE=1' <<<"$(lab_of "${n}")"
done

# vlab-image.yml builds the SONiC image and vlab.yml puts it where
# build_sonic_image.sh looks; a difference would only make every lab build its own.
workflows="${VLAB_DIR}/../../.github/workflows"
build="${VLAB_DIR}/../emulation/clos/build_sonic_image.sh"
releases() { grep -o '"20[0-9]\{4\}", "20[0-9]\{4\}"' "$1"; }
expect "vlab-image.yml: builds the SONiC branches vlab.yml tests" test "$(releases "${workflows}/vlab-image.yml")" = "$(releases "${workflows}/vlab.yml")"
package="$(sed -n 's/^  PACKAGE: //p' "${workflows}/vlab-image.yml")"
expect "vlab.yml: takes the image from the package of vlab-image.yml" grep -q "/${package:-none}:" "${workflows}/vlab.yml"
name="$(sed -n 's/^REGISTRY_NAME=.*:-\(.*\)}"$/\1/p' "${build}")" port="$(sed -n 's/^REGISTRY_HOST_PORT=.*:-\(.*\)}"$/\1/p' "${build}")" repo="$(sed -n 's/^IMAGE_REPO="\(.*\)"$/\1/p' "${build}")"
expect "vlab.yml: starts the registry build_sonic_image.sh uses" grep -qF -- "--name ${name} -p 127.0.0.1:${port}:5000" "${workflows}/vlab.yml"
expect "vlab.yml: ... and copies the image to where it looks" grep -qF -- "localhost:${port}/${repo}:\${SONIC_BRANCH}" "${workflows}/vlab.yml"
# vlab-go-cache.yml saves the Go cache vlab.yml restores: both need the same key and
# paths, in the same order, and a difference would only make every lab compile from nothing.
go_cache() { grep -E -A 1 '^ +(path: \||~/go/pkg/mod|key: vlab-go-)' "$1" | grep -oE '[~]/.*|key: vlab-go-.*' | awk '!seen[$0]++'; }
expect "vlab-go-cache.yml: names a Go cache" test "$(go_cache "${workflows}/vlab-go-cache.yml" | wc -l)" = 3
expect "vlab.yml: restores the Go cache of vlab-go-cache.yml" test "$(go_cache "${workflows}/vlab.yml")" = "$(go_cache "${workflows}/vlab-go-cache.yml")"
tag="$(SONIC_BRANCH=202611 bash "${build}" --print-tag)" || true
expect "build_sonic_image.sh: the tag has the SONiC branch and a hash" grep -qxE '202611-[0-9a-f]{12}' <<<"${tag}"
{ cat "${build}"; echo '# changed'; } >"${T}/build_sonic_image.sh"
if [[ "$(SONIC_BRANCH=202611 bash "${T}/build_sonic_image.sh" --print-tag)" == "${tag}" ]]; then fail "build_sonic_image.sh: a changed script has another tag"; else ok "build_sonic_image.sh: a changed script has another tag"; fi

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
  echo '{"VLAN":{"Vlan1":{"vlanid":"1"}},"SECRETS":{"k":{"password":"hunter2"}},"SNMP_COMMUNITY":{"hunter3":{"TYPE":"RO"}}}' >"${SIM}/running.json"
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
expect "sync_saved_config: ... nor an SNMP community, which is a key" bash -c "grep -q 'only running: SNMP_COMMUNITY|(not shown)' '${SIM}/out' && ! grep -q hunter3 '${SIM}/out'"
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
# generation 8, which is applied unless STUCK_GENERATION is set; the switchlet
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

# ---- switchlet.sh: the installed switchlet ------------------------------------

mkdir -p "${T}/swbin"
printf '#!/bin/bash\nexec "$@"\n' >"${T}/swbin/sudo"
# switchsim NAME JOURNAL: a switch whose switchlet has records and JOURNAL as its
# transaction journal.
switchsim() {
  SIM="${T}/f-$1"
  mkdir -p "${SIM}/network" "${SIM}/txn" "${SIM}/host"
  : >"${SIM}/calls"
  echo '{"records":{"Port|Ethernet0":{}}}' >"${SIM}/network/network.json"
  echo '{"claims":["Port/uid"]}' >"${SIM}/txn/ownership.json"
  echo "$2" >"${SIM}/txn/journal.json"
  : >"${SIM}/txn/.lock"
}
# sl CODE [ARGS...]: runs CODE with the helpers; the switch is this host, with
# the stubs of swbin.
sl() {
  local code="$1"
  shift
  env SIM="${SIM:-}" PATH="${T}/swbin:${PATH}" SL_INSTALLED_FILES="${SL_INSTALLED_FILES:-}" \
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
cat >"${T}/swbin/systemctl" <<'EOF'
#!/bin/bash
echo "systemctl $*" >>"$SIM/calls"
case "$*" in
*MainPID*) if [ -e "$SIM/crashes" ]; then echo "$RANDOM$RANDOM"; else cat "$SIM/pid" 2>/dev/null || echo 4711; fi ;;
show*) echo inactive ;;
esac
EOF
printf '#!/bin/bash\necho "it ended"\n' >"${T}/swbin/journalctl"
printf '#!/bin/bash\n' >"${T}/swbin/sleep"
chmod +x "${T}/swbin/"*

SIM="${T}/installed"
mkdir -p "${SIM}"
: >"${SIM}/calls"
expect "run_switchlet: the installed switchlet restarts with other flags" sl 'sl::run_switchlet "$@"' -write-ceiling=base,host --dir=/x
expect "run_switchlet: ... through a drop-in that replaces ExecStart" \
  test "$(paste -sd'|' "${SIM}/dropin/vlab.conf")" = "[Service]|ExecStart=|ExecStart=/usr/local/sbin/sonic-operator-switchlet -write-ceiling=base,host --dir=/x"
expect "run_switchlet: ... loaded before the restart" \
  test "$(grep -E 'daemon-reload|restart' "${SIM}/calls" | cut -d ' ' -f 2 | paste -sd,)" = "daemon-reload,restart"
# A process whose command line is that of an installed switchlet.
(exec -a /usr/local/sbin/sonic-operator-switchlet python3 -c 'import time; time.sleep(60)' \
  --switchlet --switchlet-serial-number=VLAB-x --write-ceiling=base,network --switchconfig-transactions) &
echo "$!" >"${SIM}/pid"
until grep -q python3 "/proc/$(cat "${SIM}/pid")/comm"; do :; done
expect "switchlet_args: the flags of the running service, without those of the switchlet" \
  test "$(sl 'sl::switchlet_args | tail -n 2' | paste -sd' ')" = "--write-ceiling=base,network --switchconfig-transactions"
kill "$(cat "${SIM}/pid")"
rm "${SIM}/pid"
cp "${SIM}/dropin/vlab.conf" "${SIM}/before"
unsafe() { ! sl 'sl::run_switchlet "$@"' '-a=$(id)' >"${SIM}/out"; }
expect "run_switchlet: a flag systemd would expand is refused" unsafe
expect "run_switchlet: ... and the drop-in is unchanged" cmp -s "${SIM}/before" "${SIM}/dropin/vlab.conf"
expect "run_switchlet: without flags, the unit runs as it was installed" sl sl::run_switchlet
expect "run_switchlet: ... without the drop-in" test ! -e "${SIM}/dropin"
: >"${SIM}/crashes"
crashing() { ! sl 'sl::run_switchlet -a' >"${SIM}/out"; }
expect "run_switchlet: a switchlet that systemd keeps restarting fails" crashing
expect "run_switchlet: ... with its log" grep -q 'it ended' "${SIM}/out"

# installsim NAME JOURNAL: an installed switchlet with JOURNAL.
installsim() {
  switchsim "$1" "$2"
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
  test "$(grep ' start ' "${SIM}/calls" | cut -d ' ' -f 3 | paste -sd,)" = "sonic-operator-switchlet.service,sonic-operator-host-recovery.timer,sonic-operator-artifact-supervisor.service"
for phase in Confirmed RolledBack Conflict; do
  installsim "un-${phase}" "{\"phase\":\"${phase}\"}"
  expect "uninstall: a supervisor at rest (${phase}) is removed" sl sl::uninstall
  expect "uninstall: ... with its journal" test ! -e "${SIM}/txn"
done
installsim un-upgrade '{"phase":"AwaitingConfirmation"}'
expect "uninstall: an upgrade in flight is refused" uninstall_refused
expect "uninstall: ... nothing is removed" test -e "${SIM}/binary" -a -s "${SIM}/txn/journal.json"
expect "uninstall: ... it says why" grep -q 'an upgrade is in flight' "${SIM}/out"
installsim un-watchdog '{"phase":"Confirmed"}'
mkdir "${SIM}/txn/watchdog"
echo '{"phase":"Confirmed"}' >"${SIM}/txn/watchdog/journal.json"
expect "uninstall: an upgrade of the watchdog in flight is refused" uninstall_refused
expect "uninstall: ... it says why" grep -q 'an upgrade of the rollback watchdog is in flight' "${SIM}/out"
echo '{"phase":"Confirmed","released":true}' >"${SIM}/txn/watchdog/journal.json"
expect "uninstall: ... and one that ended is not" sl sl::uninstall

echo
if ((fails > 0)); then
  echo "${fails} failed"
  exit 1
fi
echo "all passed"
