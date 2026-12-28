#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# vlab-scenario-kill-after: 1800

# Scenario: the generated ZTP script breaks out a port
# (spec.baseConfiguration.breakouts).
#
# SONiC-VS ships no platform.json and no BREAKOUT_CFG, so the scenario
# installs both for one port, as 047 does. A lab leaf then runs its generated
# ZTP script. With VLAB_DELIVERY=push the leaf is still delivered by push; with
# VLAB_DELIVERY=switchlet the switchlet, its journals and its credentials are
# taken away first, as a reinstallation does, because the script refuses to
# break out ports on a switch whose switchlet ran:
#
# 1. while the port has an IP: the script refuses, names the INTERFACE row,
#    and changes neither CONFIG_DB nor config_db.json;
# 2. without the IP: the script splits the port with `config interface
#    breakout` and saves exactly the rows the CLI writes. When SONiC-VS
#    creates no host interface for a new port (its hostif limitation, see
#    047), the script must report that and save nothing; after a restart of
#    swss the next run finishes it;
# 3. again: nothing is changed or saved.
#
# With VLAB_DELIVERY=switchlet the run that breaks out the port also installs
# the switchlet: the leaf must enroll and apply its SwitchConfig, and the third
# run happens with the switchlet running. The order against the FRR mode is not
# covered: the lab's switches carry the image's preset routing, which frrMode
# refuses.
#
# The cleanup merges the port and restores its rows. With
# VLAB_DELIVERY=switchlet it takes the switchlet away before that and enrolls
# the leaf again without the breakout. What cannot be cleaned up is named in
# LEFT ON lines of scenarios/ztp-breakout-cleanup.log in the artifacts, and the
# scenario exits VLAB_UNCLEAN_CODE.
#
# Needs VLAB_ENROLLMENT=1 for up.sh (the provisioning server).

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

sl::require
sl::pick
sw="${SL_SW}"
ip="${SL_IP}"
if vlab::switchlet_lab; then
  sl::ensure_switchlet
elif [[ "$(sl::switch_field "${sw}" '{.spec.configDelivery}')" == Switchlet ]]; then
  vlab::skip "${sw} is delivered by the switchlet of 050 to 070; run 070 to hand it back to push delivery"
fi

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

# saved_id identifies the content and the write of the saved configuration.
saved_id() { vlab::ssh "${ip}" "sudo stat -c '%i %Y' /etc/sonic/config_db.json; sudo sha256sum /etc/sonic/config_db.json" | tr -d '\r'; }
# run_ztp runs the generated ZTP script of the leaf; its output is in ztp_out.
run_ztp() {
  local rc=0
  ztp_out="$(vlab::ssh "${ip}" "bash -s -- '${VLAB_PROVISIONING_URL}/ztp'" <<'EOF' 2>&1
set -eu
umask 077
f="$(mktemp)"
trap 'rm -f "$f"' EXIT
curl -fsS -m 30 -o "$f" "$1"
grep -q 'so_breakouts check' "$f" || { echo "the script has no breakout"; exit 1; }
sudo bash "$f"
EOF
  )" || rc=$?
  vlab::log "${sw}: ZTP script exit ${rc}: ${ztp_out}"
  return "${rc}"
}
restart_swss() {
  vlab::ssh "${ip}" "sudo systemctl restart swss" >/dev/null
  vlab::wait_for 420 10 "swss on ${sw} to bring the ports of ${port} back" ports_up
}

# The last routed port without a lab link (no LLDP neighbour) that has a
# host interface. SONiC-VS binds the host interface of EthernetN to the VM
# NIC eth(N/4+1); a port whose NIC is missing has none (orchagent logs
# "Failed to create host interface") and orchagent aborts when the port is
# removed, by the agent or by the CLI ("Remove hostif for the port failed").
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

snap=/root/vlab-049-config.json
patterns=("PORT|${children[0]}" "PORT|${children[1]}" "PORT|${children[2]}" "PORT|${children[3]}" "BREAKOUT_CFG|*" "INTERFACE|${port}" "INTERFACE|${port}|*")
installed=""
taken=""
unclean=""
REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/ztp-breakout-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
left() {
  unclean=yes
  vlab::log "LEFT ON ${sw}: $1"
  printf 'LEFT ON %s: %s\n' "${sw}" "$1" >>"${REPORT}"
}
# settled succeeds once the running switchlet applied and saved the newest
# generation. The status alone does not say that: after a reinstallation it still
# holds what the switchlet before reported for the same generation.
settled() {
  local g
  g="$(sl::sc_field "${sw}" '{.metadata.generation}')"
  [[ -n "${g}" && "$(sl::sc_field "${sw}" '{.status.appliedGeneration}')" == "${g}" ]] || return 1
  [[ "$(vlab::ssh "${ip}" 'sudo journalctl --no-pager -o cat "_SYSTEMD_INVOCATION_ID=$(systemctl show -p InvocationID --value sonic-operator-agent.service)"')" == *"generation ${g} applied, confirmed and persisted"* ]]
}
# children_gone succeeds once the switchlet's report lists the parent and none of
# the ports the breakout added.
children_gone() {
  kubectl get switchconfig -n "${SL_NAMESPACE}" "${sw}" -o json | jq -e --arg port "${port}" \
    '[.status.interfaces[]?.name] | index($port) != null and all(.[]; IN($ARGS.positional[]) | not)' --args "${children[@]:1}" >/dev/null
}
# forget_children deletes the SwitchInterfaces of the ports the breakout added:
# the manager keeps those of a port that is gone, and creates them again while
# the report of the switchlet before still lists the ports.
forget_children() {
  local names
  # Under push delivery the manager reads the ports from the switch itself.
  [[ -z "${taken}" ]] || vlab::wait_for 180 5 "the switchlet of ${sw} to report its ports without the breakout" children_gone || return 1
  names="$(kubectl get switchinterfaces -o json | jq -r --arg sw "${sw}" \
    '.items[] | select(.spec.switchRef.name == $sw and (.spec.nativeName | IN($ARGS.positional[]))) | .metadata.name' --args "${children[@]:1}")" || return 1
  # shellcheck disable=SC2086 # names is a list
  [[ -z "${names}" ]] || kubectl delete switchinterface --wait=false ${names} >/dev/null
}
cleanup() {
  local rc=$?
  trap '' TERM INT HUP PIPE
  set +e
  undo
  if [[ -n "${taken}" && -z "${unclean}" ]]; then
    # sl::first_boot exits on failure.
    if ! (sl::first_boot) || ! vlab::wait_for 300 5 "${sw}: its SwitchConfig" settled; then
      left "its configuration is back, but its switchlet does not deliver it. Manual step: read the agent's log, and enroll the leaf again with 050"
    fi
  fi
  forget_children || left "SwitchInterfaces of ${children[*]:1}. Manual step: delete them"
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}
undo() {
  if [[ -n "${taken}" ]] && ! vlab::wait_for 300 15 "the switchlet of ${sw} to be removed" sl::uninstall; then
    left "the breakout of ${port} to ${four}, with a switchlet that has a transaction in flight. Manual step: read the agent's log; then recreate the lab, or uninstall the switchlet, merge ${port} with 'config interface breakout ${port} \"${one}\"' and write back the rows of ${snap}"
    return
  fi
  kubectl patch switch "${sw}" --type=json -p '[{"op": "remove", "path": "/spec/baseConfiguration"}]' >/dev/null 2>&1
  [[ -n "${installed}" ]] || return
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
if vlab::switchlet_lab; then
  vlab::log "${sw}: removing the switchlet, the rollback watchdog and their state, as a reinstallation does"
  taken=yes
  sl::uninstall || vlab::die "${sw}: the switchlet was not removed"
fi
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

base="$(jq -n --arg port "${port}" --arg mode "${four}" '{baseConfiguration: {breakouts: [{port: $port, mode: $mode}]}}')"
if vlab::switchlet_lab; then
  kubectl patch switch "${sw}" --type=merge -p "{\"spec\": ${base}}" >/dev/null
  gen="$(sl::open_window)"
  vlab::log "${sw}: provisioning window open for generation ${gen}"
else
  src="$(sl::ztp_source_address)"
  host="$(cdb HGET "'DEVICE_METADATA|localhost'" hostname)"
  [[ -n "${src}" && -n "${host}" ]] || vlab::die "${sw}: no ZTP source address or hostname"
  kubectl patch switch "${sw}" --type=merge -p "$(jq -n --arg host "${host}" --arg src "${src}" --argjson base "${base}" \
    '{spec: ({hostname: $host, ztp: {sourceAddress: $src}} + $base)}')" >/dev/null
fi
# The manager serves the script from its cache.
sleep 5
before="$(rows "${children[@]}")"

# 1.
id="$(saved_id)"
if run_ztp; then vlab::die "the script broke out the routed port ${port}"; fi
[[ "${ztp_out}" == *"INTERFACE|${port}"* && "${ztp_out}" == *"This run changed nothing"* ]] || vlab::die "no refusal naming INTERFACE|${port}"
[[ "$(rows "${children[@]}")" == "${before}" && "$(saved_id)" == "${id}" ]] || vlab::die "the refused run changed the ports or config_db.json"

# 2.
for key in $(cdb KEYS "'INTERFACE|${port}*'"); do cdb DEL "'${key}'" >/dev/null; done
released() {
  [[ -z "$(db APPL_DB KEYS "'INTF_TABLE:${port}*'")$(db APPL_DB KEYS "'NEIGH_TABLE:${port}:*'")" ]] || return 1
  vlab::ssh "${ip}" "bash -s -- ${port}" <<'EOF2'
oid=$(sonic-db-cli COUNTERS_DB HGET COUNTERS_PORT_NAME_MAP "$1")
for k in $(sonic-db-cli ASIC_DB KEYS 'ASIC_STATE:SAI_OBJECT_TYPE_ROUTER_INTERFACE:*'); do
  [ "$(sonic-db-cli ASIC_DB HGET "$k" SAI_ROUTER_INTERFACE_ATTR_PORT_ID)" != "${oid}" ] || exit 1
done
EOF2
}
vlab::wait_for 300 5 "orchagent to release ${port}" released || vlab::die "orchagent still holds ${port} after its IP was removed"
vlab::sync_saved_config "${ip}"
if ! run_ztp; then
  [[ "${ztp_out}" == *"has no kernel interface"* ]] || vlab::die "the script did not break out ${port}"
  saved_layout "${one}" "${port}" || vlab::die "a breakout that was not verified is in config_db.json"
  vlab::log "${sw}: SONiC-VS created no host interface; restarting swss as the script says"
  restart_swss || vlab::die "swss did not bring the ports of ${port} back"
  run_ztp || vlab::die "the script did not finish the breakout after swss was restarted"
fi
want_rows="$(cli_rows "${four}" | sort)"
[[ -n "${want_rows}" && "$(rows "${children[@]}" | sort)" == "${want_rows}" ]] || vlab::die "CONFIG_DB does not hold the ports of ${four}: $(rows "${children[@]}")"
saved_layout "${four}" "${children[@]}" || vlab::die "config_db.json does not hold the ports of ${four}"
ports_up || vlab::die "a port of ${port} is not up in APPL_DB, STATE_DB or the kernel"

# 3.
if vlab::switchlet_lab; then
  sl::wait_enrolled
  # What it applies is saved, so the comparison starts after it.
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${sw}: its SwitchConfig" settled || vlab::die "${sw}: the switchlet does not apply its SwitchConfig after the breakout"
  [[ "$(rows "${children[@]}" | sort)" == "${want_rows}" ]] || vlab::die "the ports of ${four} changed when the switchlet applied its SwitchConfig: $(rows "${children[@]}")"
  saved_layout "${four}" "${children[@]}" || vlab::die "config_db.json does not hold the ports of ${four} after the switchlet saved it"
fi
id="$(saved_id)"
run_ztp || vlab::die "the second run failed"
[[ "${ztp_out}" != *"breaking out"* && "$(rows "${children[@]}" | sort)" == "${want_rows}" && "$(saved_id)" == "${id}" ]] ||
  vlab::die "the second run changed something"

vlab::log "PASS: ${sw} broke out ${port} to ${four} from its generated ZTP script"
