#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# vlab-scenario-timeout: 3600
# vlab-scenario-kill-after: 1800

# Scenario: a running switchlet breaks out a port
# (spec.baseConfiguration.breakouts of a Switch).
#
# SONiC-VS ships no platform.json and no BREAKOUT_CFG, so the scenario
# installs both for one port of the lab leaf, and restarts the leaf's switchlet
# with breakout in its write ceiling. Then:
#
# 1. while the port has an IP: the switchlet refuses the breakout, names the
#    INTERFACE row, and changes neither CONFIG_DB nor config_db.json;
# 2. without the IP: it splits the port without another change to the Switch,
#    writes the rows `config interface breakout` writes, and saves them;
# 3. it merges the port again and gets the rows from before;
# 4. it splits the port and is killed after it deleted the old port and before
#    it added the new ones. orchagent is stopped from the shutdown of the port
#    until then, so the switchlet waits for it. STATE_DB then gets rows for the
#    old and a new port as xcvrd writes them for a port that is gone (SONiC-VS
#    runs no xcvrd). The rollback watchdog restores the port without the
#    switchlet, and config_db.json does not change. The switchlet reports the
#    generation as failed when it is back;
# 5. it splits the port and the leaf is reset without a shutdown (sysrq) between
#    the verification and the confirmation. The leaf boots with the old port, the
#    transaction is rolled back, and the generation is then applied and saved;
# 6. swss restarts, and the new ports are back. The log says which of their OIDs
#    from before now belong to another port.
#
# A watcher on the switch logs what happens to the port's rows in CONFIG_DB,
# APPL_DB, STATE_DB, COUNTERS_DB and ASIC_DB, every write to the parent's row in
# CONFIG_DB and APPL_DB, and when SONiC's daemons start.
# After the reset and the restart of swss, the log has their first messages.
# It also says when orchagent failed to create host interfaces or traps, before
# and during the scenario.
#
# The cleanup removes the breakout from the Switch, merges the port with the
# CLI if it is still split, writes its rows back and restarts the switchlet as
# its ZTP script installed it. What cannot be cleaned up is named in LEFT ON
# lines of scenarios/switchlet-breakout-cleanup.log in the artifacts, and the
# scenario exits VLAB_UNCLEAN_CODE.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

NO_RESTART="/run/systemd/system/${SL_UNIT}.d"
WATCH_LOG="/tmp/vlab-047-watch.log"
KILL_LOG="/tmp/vlab-047-kill.log"
EVIDENCE="/root/vlab-047-reset"
: "${VLAB_REBOOT_WAIT:=600}"

sl::require_leaf
sw="${SL_SW}"
ip="${SL_IP}"
TXN_DIR="$(sl::flag_value transaction-journal-dir)" || vlab::die "${sw}: the switchlet runs without -transaction-journal-dir"
mapfile -t flags < <(sl::switchlet_args)
mapfile -t flags < <(sl::ceiling_args +breakout "${flags[@]}")
((${#flags[@]} > 1)) || vlab::die "${sw}: the switchlet runs without -write-ceiling"

cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
db() { vlab::ssh "${ip}" "sonic-db-cli $*" | tr -d '\r'; }
# rows NAME... prints the PORT entries of the names, one field per line.
rows() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@")" <<'EOF'
import sys
from swsscommon.swsscommon import ConfigDBConnector
c = ConfigDBConnector()
c.connect()
for name in sys.argv[1:]:
    for k, v in sorted(c.get_entry("PORT", name).items()):
        print(name, k, v)
EOF
}
# saved_layout MODE PORT [CHILD...] succeeds when config_db.json has the
# breakout mode MODE and exactly the given ports of the parent.
saved_layout() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@" "${children[@]}")" <<'EOF'
import json, sys
mode, want, names = sys.argv[1], sys.argv[2:-4], sys.argv[-4:]
d = json.load(open("/etc/sonic/config_db.json"))
have = sorted(n for n in names if n in d.get("PORT", {}))
got = d.get("BREAKOUT_CFG", {}).get(names[0], {}).get("brkout_mode", "")
print("saved:", got or "no BREAKOUT_CFG", have)
sys.exit(0 if have == sorted(want) and (got == mode or (got == "" and len(want) == 1)) else 1)
EOF
}
# cli_rows MODE prints, in the format of rows, the PORT entries that
# `config interface breakout` writes for MODE: config/main.py takes them
# from portconfig.get_child_ports with the platform.json of the switch.
cli_rows() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "${dev}/platform.json" "${port}" "$1")" <<'EOF'
import sys
from portconfig import get_child_ports
platform_json, port, mode = sys.argv[1:4]
for name, fields in sorted(get_child_ports(port, mode, platform_json).items()):
    for k, v in sorted(fields.items()):
        print(name, k, v)
EOF
}
# ports_up succeeds when every configured port of the parent is in APPL_DB,
# STATE_DB and the kernel after port initialisation.
ports_up() {
  local c
  [[ "$(db APPL_DB EXISTS PORT_TABLE:PortInitDone)" == 1 ]] || return 1
  for c in "${children[@]}"; do
    [[ "$(cdb EXISTS "'PORT|${c}'")" == 1 ]] || continue
    [[ "$(db APPL_DB EXISTS "'PORT_TABLE:${c}'")" == 1 && "$(db STATE_DB EXISTS "'PORT_TABLE|${c}'")" == 1 ]] || return 1
    vlab::ssh "${ip}" "ip link show ${c}" >/dev/null 2>&1 || return 1
  done
}

# snapshot FILE PATTERN... keeps the CONFIG_DB entries matching the patterns
# on the switch; restore FILE PATTERN... deletes what matches them now and
# writes the kept entries back.
snapshot() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@")" <<'EOF'
import json, os, sys
from swsscommon.swsscommon import SonicV2Connector
d = SonicV2Connector(use_unix_socket_path=False)
d.connect(d.CONFIG_DB)
out = {}
for pattern in sys.argv[2:]:
    for key in d.keys(d.CONFIG_DB, pattern) or []:
        out[key] = d.get_all(d.CONFIG_DB, key)
with open(os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as f:
    json.dump(out, f)
EOF
}
restore() {
  vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "$@")" <<'EOF'
import json, sys
from swsscommon.swsscommon import ConfigDBConnector, SonicV2Connector
d = SonicV2Connector(use_unix_socket_path=False)
d.connect(d.CONFIG_DB)
c = ConfigDBConnector()
c.connect()
kept = json.load(open(sys.argv[1]))
# Entries that remain are updated in place (set_entry removes extra fields),
# so a kept PORT entry is never deleted and added again.
for pattern in sys.argv[2:]:
    for key in d.keys(d.CONFIG_DB, pattern) or []:
        if key not in kept:
            table, rest = key.split("|", 1)
            c.set_entry(table, rest, None)
for key, fields in kept.items():
    if d.get_all(d.CONFIG_DB, key) != fields:
        table, rest = key.split("|", 1)
        c.set_entry(table, rest, fields)
EOF
}

sc() { sl::sc_field "${sw}" "$1"; }
sc_message() { sc '{.status.conditions[?(@.type=="Configured")].message}'; }
# journal FIELD... prints a field of the transaction journal, or nothing.
journal() {
  vlab::ssh "${ip}" "sudo python3 -c 'import json, sys
v = json.load(open(sys.argv[1]))
for k in sys.argv[2:]: v = (v or {}).get(k)
print(\"\" if v is None else v)' ${TXN_DIR}/journal.json $*" | tr -d '\r'
}
restart_swss() {
  vlab::ssh "${ip}" "sudo systemctl restart swss" >/dev/null
  vlab::wait_for 420 10 "swss on ${sw} to bring the ports of ${port} back" ports_up
}
# watch_start logs every change of the ports of the parent on the switch, until
# watch_print stops it and prints the log.
watch_start() {
  vlab::ssh "${ip}" "sudo tee /tmp/vlab-047-watch.py >/dev/null" <<'EOF'
import subprocess, sys, threading, time
import redis
from swsscommon.swsscommon import SonicV2Connector
names = sys.argv[1:]
def stamp():
    return time.strftime("%H:%M:%S") + ".%03d" % (time.time() % 1 * 1000)
# events follows every write to the parent's row in CONFIG_DB and APPL_DB: the
# old port is down in APPL_DB only for a moment before it is deleted.
def events():
    dbs = {4: "PORT|" + names[0], 0: "PORT_TABLE:" + names[0]}
    clients = {n: redis.Redis(host="127.0.0.1", db=n, decode_responses=True) for n in dbs}
    sub = clients[0].pubsub(ignore_subscribe_messages=True)
    sub.subscribe(*["__keyspace@%d__:%s" % (n, key) for n, key in dbs.items()])
    for m in sub.listen():
        n = int(m["channel"].split("@")[1].split("_")[0])
        print(stamp(), "event", dbs[n], m["data"], "admin_status=%s" % clients[n].hget(dbs[n], "admin_status"), flush=True)
threading.Thread(target=events, daemon=True).start()
d = SonicV2Connector(use_unix_socket_path=False)
for db in ("CONFIG_DB", "APPL_DB", "STATE_DB", "COUNTERS_DB", "ASIC_DB"):
    d.connect(getattr(d, db))
def look():
    out = {}
    oids = d.get_all(d.COUNTERS_DB, "COUNTERS_PORT_NAME_MAP") or {}
    for key in ("PORT_TABLE:PortConfigDone", "PORT_TABLE:PortInitDone"):
        out[key] = "there" if d.get_all(d.APPL_DB, key) else None
    for daemon in ("orchagent", "portsyncd", "portmgrd", "buffermgrd"):
        out["process " + daemon] = subprocess.run(["pgrep", "-x", daemon], capture_output=True, text=True).stdout.split() or None
    kernel = subprocess.run(["ls", "/sys/class/net"], capture_output=True, text=True).stdout.split()
    for n in names:
        for db, key in ((d.CONFIG_DB, "PORT|" + n), (d.APPL_DB, "PORT_TABLE:" + n), (d.STATE_DB, "PORT_TABLE|" + n)):
            row = d.get_all(db, key)
            out[key] = dict(row) if row else None
        oid = oids.get(n)
        out["OID " + n] = oid
        out["kernel " + n] = n in kernel
        if oid:
            row = d.get_all(d.ASIC_DB, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:" + oid) or {}
            out["ASIC " + n] = row.get("SAI_PORT_ATTR_HW_LANE_LIST", "no lanes") if row else None
        for table in ("BUFFER_PG", "BUFFER_QUEUE", "BUFFER_PORT_INGRESS_PROFILE_LIST", "PORT_QOS_MAP", "QUEUE", "CABLE_LENGTH"):
            for sep in ("|", ""):
                for key in d.keys(d.CONFIG_DB, table + "|" + n + (sep + "*" if sep else "")) or []:
                    out[key] = dict(d.get_all(d.CONFIG_DB, key) or {})
    return out
last = {}
while True:
    try:
        now = look()
    except Exception as e:
        now = {"error": type(e).__name__}
    t = stamp()
    for k in sorted(set(last) | set(now)):
        a, b = last.get(k), now.get(k)
        if a != b:
            if isinstance(a, dict) and isinstance(b, dict):
                b = "changed " + ", ".join("%s=%s" % (f, b.get(f)) for f in sorted(set(a) | set(b)) if a.get(f) != b.get(f))
            print(t, k, "gone" if b is None else b, flush=True)
    last = now
    time.sleep(0.1)
EOF
  vlab::ssh "${ip}" "sudo setsid nohup python3 /tmp/vlab-047-watch.py ${children[*]} >${WATCH_LOG} 2>&1 </dev/null & disown; sleep 1; true"
}
watch_print() {
  vlab::ssh "${ip}" "sudo pkill -f '/tmp/vlab-[0]47-watch.py'; cat ${WATCH_LOG} 2>/dev/null; sudo rm -f ${WATCH_LOG}" </dev/null 2>/dev/null | tr -d '\r' | sed "s/^/watch $1: /" || true
}
# start_log prints what the port daemons logged since the time SINCE (as syslog
# has it) while they started, and whether they run.
start_log() {
  vlab::ssh "${ip}" "docker exec swss supervisorctl status | grep -E 'orchagent|portsyncd|portmgrd|buffermgrd|swssconfig'
    sudo grep -ahE '(portmgrd|portsyncd|orchagent).*(PortInitDone|PortConfigDone|Starting|starting|(${children[0]}|${children[1]})([^0-9]|\$))' /var/log/syslog |
      awk -v since='$1' 'substr(\$0, 1, 20) >= since' | head -n 60" </dev/null 2>/dev/null | tr -d '\r' | cut -c1-260 | sed 's/^/start: /' || true
}
now() { vlab::ssh "${ip}" "date '+%Y %b %d %H:%M:%S'" | tr -d '\r'; }
# hostif_errors prints when orchagent failed to create host interfaces, traps
# or trap tables (all SAI_API_HOSTIF), and its messages right before.
hostif_errors() {
  vlab::ssh "${ip}" "sudo python3 -" <<'EOF' | tr -d '\r' | cut -c1-260 | sed "s/^/hostif $1: /" || true
import re, os
lines = []
for name in ("/var/log/syslog.1", "/var/log/syslog"):
    if os.path.exists(name):
        lines += [l for l in open(name, errors="replace").read().splitlines() if "orchagent" in l]
minutes, before, total = {}, {}, 0
for i, l in enumerate(lines):
    if "SAI_API_HOSTIF" not in l:
        continue
    m = re.search(r"message repeated (\d+) times", l)
    n = int(m.group(1)) if m else 1
    total += n
    minutes[l[:17]] = minutes.get(l[:17], 0) + n
    if i and "SAI_API_HOSTIF" not in lines[i - 1]:
        text = lines[i - 1].split("orchagent", 1)[1]
        before[text] = before.get(text, 0) + 1
print("%d errors in %d minutes" % (total, len(minutes)))
shown = sorted(minutes.items())
for minute, n in shown if len(shown) <= 24 else shown[:12] + shown[-12:]:
    print(minute, n)
for text, n in sorted(before.items(), key=lambda kv: -kv[1])[:10]:
    print("%d times after%s" % (n, text))
EOF
}
fail() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${sw}")" -o yaml >&2 || true
  sl::switchlet_log "" | tail -n 60 >&2 || true
  vlab::ssh "${ip}" "sudo journalctl --no-pager -n 30 -u sonic-operator-host-recovery.service; sudo cat ${TXN_DIR}/breakout-progress.json 2>/dev/null" >&2 || true
  watch_print failed >&2
  start_log "${started:-0}" >&2
  hostif_errors failed >&2
  vlab::ssh "${ip}" "sudo grep -ahE '($(IFS='|'; echo "${children[*]}"))([^0-9]|\$)|SAI_STATUS|hostif' /var/log/syslog | grep -iE 'orchagent|portmgrd|portsyncd|syncd|buffermgrd' | grep -v COUNTERS_ | tail -60" >&2 || true
  vlab::die "$*"
}

# The last routed port without a lab link (no LLDP neighbour) that has a
# host interface. SONiC-VS binds the host interface of EthernetN to the VM
# NIC eth(N/4+1); a port whose NIC is missing has none (orchagent logs
# "Failed to create host interface") and orchagent aborts when the port is
# removed, by the switchlet or by the CLI ("Remove hostif for the port failed").
port="$(vlab::ssh "${ip}" "bash -s" <<'EOF' | tr -d '\r'
bad=$(sudo grep -ohE 'Failed to create host interface for port Ethernet[0-9]+$' /var/log/syslog | awk '{print $NF}' | sort -u)
usable=()
for p in $(sonic-db-cli CONFIG_DB KEYS 'PORT|Ethernet*' | sed 's/^PORT|//' | sort -rV); do
  n=${p#Ethernet}
  grep -qx "$p" <<<"$bad" && continue
  ip link show "eth$((n / 4 + 1))" >/dev/null 2>&1 && ip link show "$p" >/dev/null 2>&1 || continue
  [ -n "$(sonic-db-cli CONFIG_DB KEYS "INTERFACE|$p|*")" ] || continue
  [ "$(sonic-db-cli APPL_DB EXISTS "LLDP_ENTRY_TABLE:$p")" = 0 ] || continue
  usable+=("$p")
done
# A port without a link first, so the lab's links stay up.
for p in "${usable[@]}"; do
  [ "$(sonic-db-cli APPL_DB HGET "PORT_TABLE:$p" oper_status)" = up ] && continue
  echo "$p"
  exit 0
done
[ "${#usable[@]}" = 0 ] || echo "${usable[0]}"
EOF
)"
[[ -n "${port}" ]] || vlab::skip "${sw}: no routed front-panel port with a host interface"
n="${port#Ethernet}"
lanes="$(cdb HGET "'PORT|${port}'" lanes)"
alias="$(cdb HGET "'PORT|${port}'" alias)"
index="$(cdb HGET "'PORT|${port}'" index)"
speed="$(cdb HGET "'PORT|${port}'" speed)"
IFS=, read -r -a lane <<<"${lanes}"
((${#lane[@]} == 4)) && [[ "${speed}" =~ ^[0-9]+000$ && -n "${index}" ]] || vlab::skip "${sw}: ${port} has lanes '${lanes}', speed '${speed}', index '${index}': need 4 lanes"
children=("${port}" "Ethernet$((n + 1))" "Ethernet$((n + 2))" "Ethernet$((n + 3))")
for c in "${children[@]:1}"; do
  [[ "$(cdb EXISTS "'PORT|${c}'")" != 1 ]] || vlab::skip "${sw}: ${c} exists; ${port} cannot be split"
done
platform="$(cdb HGET "'DEVICE_METADATA|localhost'" platform)"
hwsku="$(cdb HGET "'DEVICE_METADATA|localhost'" hwsku)"
dev="/usr/share/sonic/device/${platform}"
vlab::ssh "${ip}" "test ! -e ${dev}/platform.json && test ! -e ${dev}/${hwsku}/hwsku.json" ||
  vlab::skip "${sw}: ${platform} has its own platform files; this scenario installs lab ones"
[[ -z "$(cdb KEYS "'BREAKOUT_CFG|*'")" ]] || vlab::skip "${sw}: CONFIG_DB already has BREAKOUT_CFG"
[[ -n "$(cdb KEYS "'INTERFACE|${port}|*'")" ]] || vlab::skip "${sw}: ${port} is not routed"

g=$((speed / 1000))
one="1x${g}G[10G]"
four="4x$((g / 4))G"
if [[ "${alias}" =~ ^(.*[^0-9])${n}$ ]]; then
  prefix="${BASH_REMATCH[1]}"
  aliases=("${prefix}${n}" "${prefix}$((n + 1))" "${prefix}$((n + 2))" "${prefix}$((n + 3))")
else
  aliases=("${alias}" "${alias}-1" "${alias}-2" "${alias}-3")
fi

snap=/root/vlab-047-config.json
patterns=("PORT|${children[0]}" "PORT|${children[1]}" "PORT|${children[2]}" "PORT|${children[3]}" "BREAKOUT_CFG|*" "INTERFACE|${port}" "INTERFACE|${port}|*")
installed=""
paused=""
stale=""
unclean=""
REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-breakout-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
left() {
  unclean=yes
  vlab::log "LEFT ON ${sw}: $1"
  printf 'LEFT ON %s: %s\n' "${sw}" "$1" >>"${REPORT}"
}
switchlet_start() {
  vlab::ssh "${ip}" "sudo rm -rf ${NO_RESTART}; sudo systemctl daemon-reload; sudo systemctl reset-failed ${SL_UNIT} 2>/dev/null; sudo systemctl start ${SL_UNIT}"
}
idle() { [[ -z "$(journal entry)" ]]; }
settled() {
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" ]]
}
# children_gone succeeds once the switchlet's report lists the parent and none of
# the ports the breakout added.
children_gone() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${sw}")" -o json | jq -e --arg port "${port}" \
    '[.status.interfaces[]?.name] | index($port) != null and all(.[]; IN($ARGS.positional[]) | not)' --args "${children[@]:1}" >/dev/null
}
# forget_children deletes the SwitchInterfaces of the ports the breakout added:
# the manager keeps those of a port that is gone.
forget_children() {
  local names
  vlab::wait_for 180 5 "the switchlet of ${sw} to report its ports without the breakout" children_gone || return 1
  names="$(kubectl get switchinterfaces -o json | jq -r --arg sw "${sw}" \
    '.items[] | select(.spec.switchRef.name == $sw and (.spec.nativeName | IN($ARGS.positional[]))) | .metadata.name' --args "${children[@]:1}")" || return 1
  # shellcheck disable=SC2086 # names is a list
  [[ -z "${names}" ]] || kubectl delete switchinterface --wait=false ${names} >/dev/null
}
cleanup() {
  local rc=$?
  trap '' TERM INT HUP PIPE
  set +e
  # Two sessions: a shell that names the files would match the pattern.
  vlab::ssh "${ip}" "sudo pkill -f 'vlab-[0]47-(kill|watch)'" >/dev/null 2>&1
  vlab::ssh "${ip}" "sudo rm -f /tmp/vlab-047-watch.py ${WATCH_LOG} ${KILL_LOG} ${KILL_LOG}.py ${KILL_LOG}.err ${EVIDENCE}" >/dev/null 2>&1
  [[ -z "${paused}" ]] || vlab::ssh "${ip}" "sudo pkill -CONT -x orchagent" >/dev/null 2>&1
  kubectl patch switch "${sw}" --type=json -p '[{"op": "remove", "path": "/spec/baseConfiguration"}]' >/dev/null 2>&1
  switchlet_start
  [[ -z "${stale}" ]] || db STATE_DB HDEL "'PORT_TABLE|${children[1]}'" NPU_SI_SETTINGS_SYNC_STATUS >/dev/null 2>&1
  undo
  if ! sl::restore_switchlet || ! vlab::wait_for 600 5 "${sw}: its SwitchConfig" settled; then
    left "a switchlet that does not apply its SwitchConfig. Manual step: read the switchlet's log, and enroll the leaf again with 050"
  fi
  forget_children || left "SwitchInterfaces of ${children[*]:1}. Manual step: delete them"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
undo() {
  [[ -n "${installed}" ]] || return
  if ! vlab::wait_for 600 5 "the transaction on ${sw} to end" idle; then
    left "a transaction in flight, with ${port} in an unknown layout. Manual step: read the logs of the switchlet and of sonic-operator-host-recovery.service, or recreate the lab"
    return
  fi
  vlab::ssh "${ip}" "sudo systemctl stop ${SL_UNIT}"
  if [[ "$(cdb HGET "'BREAKOUT_CFG|${port}'" brkout_mode)" == "${four}" ]]; then
    # The CLI writes a file into its working directory.
    vlab::ssh "${ip}" "cd \"\$(mktemp -d)\" && yes | sudo config interface breakout ${port} '${one}' -y" >/dev/null 2>&1
  fi
  for c in "${children[@]:1}"; do cdb DEL "'PORT|${c}'" >/dev/null; done
  sleep 5
  restore "${snap}" "${patterns[@]}"
  if ! vlab::wait_for 60 5 "the ports of ${port}" ports_up; then
    restart_swss || left "${port}, which swss did not bring back after the merge. Manual step: compare the rows with ${snap}, then restart swss"
  fi
  vlab::ssh "${ip}" "sudo rm -f '${dev:?}/platform.json' '${dev:?}/${hwsku:?}/hwsku.json'"
  if ! vlab::sync_saved_config "${ip}"; then
    left "a saved configuration that is not the running one. Manual step: sudo config save -y"
  fi
  [[ -n "${unclean}" ]] || vlab::ssh "${ip}" "sudo rm -f ${snap}"
}
trap cleanup EXIT

vlab::sync_saved_config "${ip}"
snapshot "${snap}" "${patterns[@]}"
installed=yes

# The platform files, in the format of sonic-buildimage's
# platform/vs/docker-sonic-vs/{platform,hwsku}.json, for this port.
vlab::ssh "${ip}" "sudo python3 - $(printf '%q ' "${dev}" "${hwsku}" "${port}" "${lanes}" "${index}" "${one}" "${four}" "${aliases[@]}")" <<'EOF'
import json, os, sys
dev, hwsku, port, lanes, index, one, four = sys.argv[1:8]
aliases = sys.argv[8:]
os.makedirs(os.path.join(dev, hwsku), exist_ok=True)
platform = {"interfaces": {port: {"index": ",".join([index] * 4), "lanes": lanes, "breakout_modes": {
    one: aliases[:1], four: aliases}}}}
with open(os.path.join(dev, "platform.json"), "w") as f:
    json.dump(platform, f, indent=4)
with open(os.path.join(dev, hwsku, "hwsku.json"), "w") as f:
    json.dump({"interfaces": {port: {"default_brkout_mode": one}}}, f, indent=4)
EOF
cdb HSET "'BREAKOUT_CFG|${port}'" brkout_mode "'${one}'" >/dev/null
cdb HSET "'PORT|${port}'" subport 0 >/dev/null
vlab::sync_saved_config "${ip}"
vlab::log "${sw}: ${port} (lanes ${lanes}) offers ${one} and ${four}"
vlab::log "${sw}: buffer model '$(cdb HGET "'DEVICE_METADATA|localhost'" buffer_model)', $(cdb KEYS "'BUFFER_PG|*'" | grep -c . || true) BUFFER_PG rows; xcvrd: $(vlab::ssh "${ip}" "docker exec pmon supervisorctl status xcvrd 2>&1 | head -n 1" | tr -d '\r' || true)"

sl::run_own "${flags[@]}" || vlab::die "${sw}: the switchlet did not come back with ${flags[*]}"
capable() { [[ " $(sc '{.status.driver.capabilities[*]}') " == *" breakout "* ]]; }
vlab::wait_for 180 5 "the switchlet of ${sw} to report the capability breakout" capable || fail "${sw}: no capability breakout: $(sc '{.status.driver}')"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${sw}: its SwitchConfig" settled || fail "${sw}: its SwitchConfig is not applied"

# want MODE sets the breakout mode of the port on the Switch, waits for the
# generation with it, and sets gen to it.
want() {
  local mode="$1"
  kubectl patch switch "${sw}" --type=merge -p "$(jq -n --arg port "${port}" --arg mode "${mode}" '{spec: {baseConfiguration: {breakouts: [{port: $port, mode: $mode}]}}}')" >/dev/null
  # shellcheck disable=SC2329 # called by vlab::wait_for
  delivered() { [[ "$(sc '{.spec.breakouts[*].mode}')" == "${mode}" ]]; }
  vlab::wait_for 120 2 "the SwitchConfig of ${sw} with ${mode}" delivered || fail "${sw}: its SwitchConfig does not ask for ${mode}"
  gen="$(sc '{.metadata.generation}')"
  vlab::log "${sw}: generation ${gen} asks for ${mode}"
}
# has_layout MODE PORT... succeeds once the newest generation is applied and the
# switch runs MODE.
has_layout() {
  settled && [[ "$(cdb HGET "'BREAKOUT_CFG|${port}'" brkout_mode)" == "$1" ]]
}
cli_fields() { grep -E " ($(awk '{print $2}' <<<"${want_rows}" | sort -u | paste -sd'|')) " | sort; }
check_split() {
  saved_layout "${four}" "${children[@]}" || fail "$1: config_db.json does not hold the ports of ${four}"
  [[ "$(rows "${children[@]}" | cli_fields)" == "${want_rows}" ]] || fail "$1: CONFIG_DB does not hold the ports of ${four}: $(rows "${children[@]}")"
  ports_up || fail "$1: a port of ${port} is not in APPL_DB, STATE_DB or the kernel"
  for c in "${children[@]:1}"; do
    [[ "$(cdb HGET "'PORT|${c}'" admin_status)" == down ]] || fail "$1: ${c} is not admin down"
  done
}
want_rows="$(cli_rows "${four}" | sort)"
[[ -n "${want_rows}" ]] || vlab::die "portconfig.get_child_ports returned nothing for ${four}"
hostif_errors before
watch_start

# 1.
before="$(rows "${children[@]}")"
saved="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved}" ]] || vlab::die "${sw}: cannot read the saved configuration"
want "${four}"
refused() { [[ "$(sc_message)" == *"INTERFACE|${port}"* ]]; }
vlab::wait_for 180 3 "the breakout of the routed port to be refused" refused || fail "1. no refusal naming INTERFACE|${port}: $(sc_message)"
vlab::log "1. ${sw}: refused: $(sc_message)"
[[ "$(sc '{.status.appliedGeneration}')" != "${gen}" && "$(sc '{.status.failedGeneration}')" != "${gen}" ]] || fail "1. generation ${gen} is applied or latched as failed"
[[ "$(rows "${children[@]}")" == "${before}" ]] || fail "1. the refused breakout changed the ports"
vlab::check_saved_config "${ip}" "${saved}" || fail "1. the refused breakout changed config_db.json"

# 2.
for key in $(cdb KEYS "'INTERFACE|${port}*'"); do cdb DEL "'${key}'" >/dev/null; done
vlab::sync_saved_config "${ip}"
start=${SECONDS}
vlab::wait_for 700 3 "${sw} to split ${port} to ${four}" has_layout "${four}" || fail "2. ${port} was not split: $(sc_message)"
vlab::log "2. ${sw}: split $((SECONDS - start))s after the IP was removed"
check_split "2."
watch_print split

# 3.
watch_start
start=${SECONDS}
want "${one}"
vlab::wait_for 700 3 "${sw} to merge ${port} to ${one}" has_layout "${one}" || fail "3. ${port} was not merged: $(sc_message)"
vlab::log "3. ${sw}: merged $((SECONDS - start))s after the change"
[[ "$(rows "${children[@]}")" == "${before}" ]] || fail "3. the merge did not bring the rows of ${port} back: $(rows "${children[@]}")"
saved_layout "${one}" "${port}" && ports_up || fail "3. ${port} is not saved, or not in APPL_DB, STATE_DB or the kernel"
watch_print merge

# 4.
vlab::sync_saved_config "${ip}"
saved="$(vlab::keep_saved_config "${ip}")"
watch_start
since="$(vlab::ssh "${ip}" "date '+%Y-%m-%d %H:%M:%S'" | tr -d '\r')"
vlab::ssh "${ip}" "sudo install -d -m 0755 ${NO_RESTART} && printf '[Service]\\nRestart=no\\n' | sudo tee ${NO_RESTART}/vlab-047.conf >/dev/null && sudo systemctl daemon-reload"
paused=yes
vlab::ssh "${ip}" "sudo rm -f ${KILL_LOG}; sudo tee ${KILL_LOG}.py >/dev/null" <<'EOF'
# Stops orchagent once SONiC has shut the port down, so that it does not remove
# the port, and kills the switchlet once it has deleted the port.
import json, subprocess, sys, time
import redis
parent, child, unit, journal = sys.argv[1:]
config, appl = (redis.Redis(host="127.0.0.1", db=n, decode_responses=True) for n in (4, 0))
sub = appl.pubsub(ignore_subscribe_messages=True)
sub.subscribe("__keyspace@0__:PORT_TABLE:" + parent, "__keyspace@4__:PORT|" + parent)
print("listening", file=sys.stderr, flush=True)
stopped, end = False, time.time() + 300
while time.time() < end:
    m = sub.get_message(timeout=1)
    if not m:
        continue
    if "PORT_TABLE" in m["channel"]:
        if not stopped and appl.hget("PORT_TABLE:" + parent, "admin_status") == "down":
            subprocess.check_call(["pkill", "-STOP", "-x", "orchagent"])
            stopped = True
    elif m["data"] == "del":
        subprocess.check_call(["systemctl", "kill", "-s", "KILL", unit])
        time.sleep(1)
        print("killed parent %d child %d stopped %s phase %s" % (config.exists("PORT|" + parent), config.exists("PORT|" + child), stopped, json.load(open(journal))["entry"]["phase"]), flush=True)
        sys.exit(0)
print("timeout", flush=True)
EOF
vlab::ssh "${ip}" "sudo setsid nohup python3 ${KILL_LOG}.py '${port}' '${children[1]}' ${SL_UNIT} ${TXN_DIR}/journal.json >${KILL_LOG} 2>${KILL_LOG}.err </dev/null & disown; for _ in \$(seq 1 30); do grep -q listening ${KILL_LOG}.err && exit 0; sleep 1; done; cat ${KILL_LOG}.err >&2; exit 1" || fail "4. the script that kills the switchlet does not run"
want "${four}"
killed() { vlab::ssh "${ip}" "grep -q . ${KILL_LOG}"; }
vlab::wait_for 300 2 "the switchlet to be killed between the ports" killed || fail "4. the switchlet deleted no port: $(sc_message)"
vlab::ssh "${ip}" "sudo pkill -CONT -x orchagent" >/dev/null
paused=""
start=${SECONDS}
evidence="$(vlab::ssh "${ip}" "cat ${KILL_LOG}" | tr -d '\r')"
[[ "${evidence}" == 'killed parent 0 child 0 stopped True phase Applying' ]] || fail "4. the switchlet was not killed between the ports: ${evidence}"
unlisted() { [[ "$(db STATE_DB EXISTS "'PORT_TABLE|${port}'")" == 0 ]]; }
vlab::wait_for 60 2 "SONiC to remove ${port}" unlisted || fail "4. SONiC did not remove ${port}"
stale=yes
for c in "${port}" "${children[1]}"; do
  db STATE_DB HSET "'PORT_TABLE|${c}'" NPU_SI_SETTINGS_SYNC_STATUS NPU_SI_SETTINGS_DEFAULT >/dev/null
done
restored() { [[ "$(cdb EXISTS "'PORT|${port}'")" == 1 ]] && idle; }
vlab::wait_for 420 3 "the watchdog to restore ${port}" restored || fail "4. the watchdog did not restore ${port}"
vlab::log "4. ${sw}: the watchdog restored ${port} $((SECONDS - start))s after the switchlet was killed"
[[ "$(vlab::ssh "${ip}" "systemctl is-active ${SL_UNIT}" | tr -d '\r')" != active ]] || fail "4. the switchlet runs again; the rollback was not done without it"
vlab::ssh "${ip}" "sudo journalctl -o cat --no-pager -u sonic-operator-host-recovery.service --since '${since}'" | grep -iE 'roll|breakout|wait' | tail -n 20 || true
[[ "$(rows "${children[@]}")" == "${before}" && "$(cdb HGET "'BREAKOUT_CFG|${port}'" brkout_mode)" == "${one}" ]] || fail "4. the rollback did not bring the rows of ${port} back: $(rows "${children[@]}")"
vlab::check_saved_config "${ip}" "${saved}" || fail "4. config_db.json changed"
vlab::wait_for 60 3 "${port} in APPL_DB, STATE_DB and the kernel" ports_up || fail "4. SONiC does not run ${port} after the rollback"
[[ "$(db STATE_DB EXISTS "'PORT_TABLE|${children[1]}'")" == 1 ]] || fail "4. the row of ${children[1]} in STATE_DB is gone; the rollback did not have to ignore it"
db STATE_DB HDEL "'PORT_TABLE|${children[1]}'" NPU_SI_SETTINGS_SYNC_STATUS >/dev/null
stale=""
watch_print rollback
switchlet_start || true
vlab::wait_for 120 3 "the switchlet on ${sw}" sl::switchlet_ok || fail "4. the switchlet did not come back"
failed() { [[ "$(sc '{.status.failedGeneration}')" == "${gen}" ]]; }
vlab::wait_for 120 3 "generation ${gen} to be reported as failed" failed || fail "4. generation ${gen} is not reported as failed"
want "${one}"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${sw}: generation ${gen}" settled || fail "4. the generation without the breakout is not applied"

# 5.
vlab::sync_saved_config "${ip}"
boot="$(vlab::ssh "${ip}" "cat /proc/sys/kernel/random/boot_id" | tr -d '\r')"
want "${four}"
start=${SECONDS}
# The session ends with the reset; the evidence says what the switch did.
vlab::ssh "${ip}" "sudo bash -s -- '${TXN_DIR}/journal.json' '${children[1]}' '${EVIDENCE}'" <<'EOF' || true
set -eu
end=$((SECONDS + 400))
until grep -q '"phase":"Verified"' "$1" 2>/dev/null && [ "$(sonic-db-cli CONFIG_DB EXISTS "PORT|$2")" = 1 ]; do
  [ "${SECONDS}" -lt "${end}" ] || { echo "no verified transaction with $2" >&2; exit 1; }
  sleep 0.1
done
saved=unsaved
if grep -qF "\"$2\"" /etc/sonic/config_db.json; then saved=saved; fi
# Read last: the generation was still not confirmed then.
grep -o '"phase":"[A-Za-z]*"' "$1" | tr '\n' ' ' >"$3"
echo "${saved}" >>"$3"
sync -- "$3"
echo b >/proc/sysrq-trigger
EOF
booted() {
  local state
  state="$(vlab::ssh "${ip}" "cat /proc/sys/kernel/random/boot_id; sonic-db-cli CONFIG_DB GET CONFIG_DB_INITIALIZED; systemctl is-active ${SL_UNIT}" 2>/dev/null </dev/null | tr -d '\r' | tr '\n' ' ')" || return 1
  [[ "${state}" =~ ^([0-9a-f-]{36})\ 1\ active\ $ && "${BASH_REMATCH[1]}" != "${boot}" ]]
}
vlab::wait_for "${VLAB_REBOOT_WAIT}" 5 "${sw} to boot" booted || vlab::die "${sw} did not come back"
evidence="$(vlab::ssh "${ip}" "sudo cat ${EVIDENCE}" | tr -d '\r')" || true
[[ "${evidence}" == '"phase":"Verified" unsaved' ]] || fail "5. the leaf was not reset with an unconfirmed breakout: ${evidence:-no evidence}"
vlab::log "5. ${sw}: reset with an unconfirmed breakout, and booted after $((SECONDS - start))s"
started="$(vlab::ssh "${ip}" "date -d \"\$(uptime -s)\" '+%Y %b %d %H:%M:%S'" | tr -d '\r')"
watch_start
boot_log() { vlab::ssh "${ip}" "sudo journalctl --no-pager -o cat -b -u ${SL_UNIT} -u sonic-operator-host-recovery.service" | tr -d '\r'; }
rolled_back() { grep -qE "for generation .*/${gen}: rolled back" <<<"$(boot_log)"; }
vlab::wait_for 420 3 "the rollback of generation ${gen}" rolled_back || fail "5. generation ${gen} was not rolled back after the reset"
boot_log | grep -iE 'roll|breakout' | head -n 20 || true
vlab::wait_for 900 5 "${sw} to split ${port} after the reset" has_layout "${four}" || fail "5. ${port} was not split after the reset: $(sc_message)"
check_split "5."
watch_print reset
start_log "${started}"

# 6.
oids() { db COUNTERS_DB HGETALL COUNTERS_PORT_NAME_MAP | python3 -c 'import ast, sys
for n, o in sorted(ast.literal_eval(sys.stdin.read()).items()): print(o, n)' | sort; }
oids_before="$(oids)"
watch_start
started="$(now)"
restart_swss || fail "6. swss did not bring the ports of ${port} back"
sl_back() { settled && sl::switchlet_ok; }
vlab::wait_for 300 5 "the switchlet on ${sw}" sl_back || fail "6. the switchlet is not back after the restart of swss"
check_split "6."
watch_print swss
start_log "${started}"
hostif_errors after
vlab::log "6. ${sw}: OIDs that another port has after the restart of swss (OID, port before, port after):"
join <(echo "${oids_before}") <(oids) | awk '$2 != $3' | sed 's/^/  /'
vlab::log "6. ${sw}: OIDs of ${port} before: $(grep -E " ($(IFS='|'; echo "${children[*]}"))\$" <<<"${oids_before}" | paste -sd, -); after: $(oids | grep -E " ($(IFS='|'; echo "${children[*]}"))\$" | paste -sd, -)"

vlab::log "PASS: the switchlet of ${sw} refused, split, merged and rolled back the breakout of ${port}"
