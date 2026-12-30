#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: a changed SNMP credential in a Secret reaches the switch (#281).
#
# On the switchlet leaf from 050 (enrolled first if it is not):
#
# 0. The switch has a community that nobody declared. The first claim of SNMP is
#    refused with ForeignConflict, names the table but not the community, and
#    changes nothing. A generation without the SwitchSystem gives the claim up,
#    so this is a first claim on every run. Only if the clean-up of an earlier
#    run did not get that far, the switch still holds the claim and this step is
#    skipped. After the rows are removed by hand, it is applied (1).
# 1. A SwitchSystem sets a read-only community and an SNMPv3 user (authPriv)
#    from a Secret. The generation is applied and saved, and snmpd answers an
#    SNMP GET with these credentials.
# 2. Only the values in the Secret change. spec.secretRevision goes up by one
#    in one new generation, which changes nothing else and is applied and saved
#    at the first try. snmpd answers with the new credentials and no longer
#    with the old ones, and the old ones are gone from CONFIG_DB, snmpd.conf,
#    snmp.yml and config_db.json.
# 3. Neither the old nor the new credentials show in any object of the
#    operator, in the events, or in the logs of the switchlet, the rollback
#    watchdog, the manager and the CSR approver.
#
# The SNMP GETs are real: snmpget in the switch's snmp container asks the snmpd
# there. The credentials are random, are only passed on stdin or in private
# files, and are never printed.
#
# No host profile is known for the lab's SONiC image; as in 057, the scenario
# installs one and adds host to the switchlet's write ceiling for its own run.
#
# Deleting a SwitchSystem leaves its settings on the switch. At the end, also on
# failure, the scenario puts back the SNMP tables and snmp.yml from before, and
# removes the user snmpd stored. What cannot be cleaned up is named in LEFT ON
# lines of scenarios/switchlet-snmp-secret-cleanup.log in the artifacts, and the
# scenario exits VLAB_UNCLEAN_CODE.
# vlab-scenario-kill-after: 1200

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"
# shellcheck source=test/vlab/hostconfig.sh
source "${VLAB_DIR}/hostconfig.sh"

P="vlab-067"
SNMP_USER="vlab067"
SECRET_NAMESPACE="sonic-operator-system"
BACKUP="/root/vlab-067-snmp.json"
EVERYWHERE="db conf boot saved v2c v3"
NOWHERE="- - - - - -"

vlab::require jq openssl
sl::require
sl::pick
# The helpers of hostconfig.sh use it.
# shellcheck disable=SC2034
ip="${SL_IP}"
sl::ensure_switchlet

mapfile -t args < <(sl::switchlet_args)
for flag in host-journal-dir host-unit-dir sonic-container-socket; do
  [[ -n "$(sl::args_value "${flag}" "${args[@]}")" ]] || vlab::die "${SL_SW}: the switchlet runs without -${flag}"
done
mapfile -t host_args < <(sl::ceiling_args +host "${args[@]}")
((${#host_args[@]} > 0)) || vlab::die "${SL_SW}: the switchlet runs without -write-ceiling"

# The credentials: community, authentication and privacy passphrase.
old=() new=() patterns=()
for _ in 1 2 3; do
  old+=("$(openssl rand -hex 12)")
  new+=("$(openssl rand -hex 12)")
done
# A Secret has them in base64.
foreign="$(openssl rand -hex 12)"
for v in "${old[@]}" "${new[@]}" "${foreign}"; do
  patterns+=("${v}" "$(printf '%s' "${v}" | base64 -w 0)")
done
# has_credential: stdin has one of the credentials.
has_credential() { grep -qF -f <(printf '%s\n' "${patterns[@]}"); }
redact() { sed -f <(printf 's#%s#(credential)#g\n' "${patterns[@]}"); }

sc() { sl::sc_field "${SL_SW}" "$1"; }
dump() {
  {
    kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o yaml
    kubectl get switchsystem "${P}" -o yaml
    sl::switchlet_log "" | tail -n 60
  } 2>&1 | redact >&2 || true
}
fail() {
  dump
  vlab::die "$*"
}

secret_object() { # COMMUNITY AUTH PRIV
  cat <<YAML
apiVersion: v1
kind: Secret
metadata:
  name: ${P}
  namespace: ${SECRET_NAMESPACE}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
stringData:
  community: "$1"
  auth: "$2"
  priv: "$3"
YAML
}
system_object() {
  cat <<YAML
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchSystem
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  managementPolicy: Manage
  snmp:
    location: ${P}
    communitySecretRef: {namespace: ${SECRET_NAMESPACE}, name: ${P}, key: community}
    users:
    - name: ${SNMP_USER}
      authPasswordSecretRef: {namespace: ${SECRET_NAMESPACE}, name: ${P}, key: auth}
      privPasswordSecretRef: {namespace: ${SECRET_NAMESPACE}, name: ${P}, key: priv}
YAML
}

# credentials_in COMMUNITY AUTH PRIV says where the switch has the
# credentials, as "db conf boot saved v2c v3": CONFIG_DB, snmpd.conf in the
# snmp container, snmp.yml (only the community), config_db.json, and whether
# snmpd answers a GET with the community and as the SNMPv3 user. It prints -
# for each place that has none of them, and WORD(part) for one that has some.
credentials_in() {
  local script
  # shellcheck disable=SC2016 # expanded on the switch
  script='
import json, subprocess, sys
user, location = sys.argv[1:]
community, auth, priv = sys.stdin.read().split()
def run(args, data=None):
    return subprocess.run(args, input=data, capture_output=True, text=True).stdout
def read(path):
    try:
        with open(path) as f:
            return f.read()
    except FileNotFoundError:
        return ""
def get(version, conf):
    # The file keeps the credentials off the command line; the directory keeps
    # the state of snmpget apart from that of snmpd.
    out = run(["docker", "exec", "-i", "snmp", "bash", "-c", """
set -eu
umask 077
d="$(mktemp -d)"
trap "rm -rf $d" EXIT
cat >"$d/snmp.conf"
SNMPCONFPATH="$d" SNMP_PERSISTENT_DIR="$d" snmpget "$1" -t 2 -r 1 -Oqvn 127.0.0.1 1.3.6.1.2.1.1.6.0""", "get", version], conf)
    return out.strip().strip("\"") == location
def where(word, text, values):
    n = sum(v in text for v in values)
    return "-" if n == 0 else word if n == len(values) else word + "(part)"
every = (community, auth, priv)
db = json.loads(run(["sonic-cfggen", "-d", "--print-data"]))
db = json.dumps([db.get("SNMP_COMMUNITY"), db.get("SNMP_USER")])
print(
    where("db", db, every),
    where("conf", run(["docker", "exec", "snmp", "cat", "/etc/snmp/snmpd.conf"]), every),
    where("boot", read("/etc/sonic/snmp.yml"), every[:1]),
    where("saved", read("/etc/sonic/config_db.json"), every),
    "v2c" if get("-v2c", "defCommunity %s\n" % community) else "-",
    "v3" if get("-v3", "defSecurityName %s\ndefSecurityLevel authPriv\ndefAuthType SHA\ndefPrivType AES\ndefAuthPassphrase %s\ndefPrivPassphrase %s\n" % (user, auth, priv)) else "-",
)'
  printf '%s\n' "$@" | vlab::ssh "${SL_IP}" "sudo python3 -c $(printf '%q' "${script}") ${SNMP_USER} ${P}" | tr -d '\r'
}

# snmp_settings save|restore keeps the SNMP tables and snmp.yml of the switch
# in BACKUP, or puts them back and restarts the snmp service without the users
# snmpd stored.
snmp_settings() {
  vlab::ssh "${SL_IP}" "sudo python3 - $1 ${BACKUP}" <<'EOF'
import io, json, os, signal, subprocess, sys, tarfile, time
signal.signal(signal.SIGHUP, signal.SIG_IGN)
signal.signal(signal.SIGPIPE, signal.SIG_IGN)
action, backup = sys.argv[1:]
boot = "/etc/sonic/snmp.yml"
tables = ("SNMP", "SNMP_COMMUNITY", "SNMP_USER")

def run(*args, data=None):
    r = subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if r.returncode != 0:
        # Neither the arguments nor the output: both can have a community.
        sys.exit("%s failed (exit %d)" % (" ".join(args[:2]), r.returncode))
    return r.stdout

def rows():
    db = json.loads(run("sonic-cfggen", "-d", "--print-data"))
    return {t: db.get(t, {}) for t in tables}

def running():
    r = subprocess.run(["docker", "exec", "snmp", "supervisorctl", "status", "snmpd"], capture_output=True, text=True)
    return "RUNNING" in r.stdout

def private(path, data, mode):
    with open(os.open(path + ".vlab", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "wb") as f:
        os.fchmod(f.fileno(), mode)
        f.write(data)
    os.replace(path + ".vlab", path)

if action == "save":
    state = {"rows": rows(), "boot": None}
    if os.path.exists(boot):
        with open(boot, "rb") as f:
            state["boot"] = [f.read().decode("latin-1"), os.stat(boot).st_mode & 0o777]
    private(backup, json.dumps(state).encode(), 0o600)
    sys.exit()

with open(backup) as f:
    state = json.load(f)
run("systemctl", "stop", "snmp.service")
# snmpd stores its users with their keys, and would load them again.
stored = "/var/lib/snmp"
out = io.BytesIO()
with tarfile.open(fileobj=io.BytesIO(run("docker", "cp", "snmp:" + stored, "-"))) as tar, tarfile.open(fileobj=out, mode="w") as clean:
    for m in tar:
        if m.name == "snmp/snmpd.conf" and m.isreg():
            data = b"".join(l for l in tar.extractfile(m).read().splitlines(True) if l.split()[:1] != [b"usmUser"])
            m.name, m.size = "snmpd.conf", len(data)
            clean.addfile(m, io.BytesIO(data))
run("docker", "cp", "-a", "-", "snmp:" + stored, data=out.getvalue())
for table, old in rows().items():
    for key in old:
        run("sonic-db-cli", "CONFIG_DB", "DEL", table + "|" + key)
for table, old in state["rows"].items():
    for key, fields in old.items():
        pairs = [x for kv in fields.items() for x in kv] or ["NULL", "NULL"]
        run("sonic-db-cli", "CONFIG_DB", "HSET", table + "|" + key, *pairs)
if state["boot"] is None:
    if os.path.exists(boot):
        os.remove(boot)
else:
    private(boot, state["boot"][0].encode("latin-1"), state["boot"][1])
# SONiC allows three starts in 20 minutes. This clears the count, and fails if
# systemd has unloaded the stopped unit, which clears it too.
subprocess.run(["systemctl", "reset-failed", "snmp.service"], stderr=subprocess.DEVNULL)
run("systemctl", "start", "snmp.service")
end = time.monotonic() + 120
while not running():
    if time.monotonic() > end:
        sys.exit("snmpd does not run 120s after its restart")
    time.sleep(3)
# The start imports snmp.yml into CONFIG_DB.
if rows() != state["rows"]:
    sys.exit("the SNMP tables differ from those before the scenario")
os.remove(backup)
EOF
}

# reported: the SwitchSystem says what the SwitchConfig says.
reported() {
  [[ "$(kubectl get switchsystem "${P}" -o jsonpath='{.status.conditions[?(@.type=="Applied")].status}/{.status.conditions[?(@.type=="Applied")].reason}' 2>/dev/null)" == True/Applied ]]
}
# check_applied WHAT: the newest generation is confirmed: applied, running and
# saved, and none was rolled back.
check_applied() {
  local c
  for c in Configured Running Persisted; do
    [[ "$(sc "{.status.conditions[?(@.type==\"${c}\")].status}")" == True ]] ||
      fail "$1: ${c} is not True: $(sc "{.status.conditions[?(@.type==\"${c}\")].message}")"
  done
  [[ "$(sc '{.status.failedGeneration}')" == "${failed_before}" ]] || fail "$1: a generation was rolled back"
  vlab::wait_for 60 2 "$1: the SwitchSystem is Applied" reported || fail "$1: the SwitchSystem does not report Applied"
}

REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/switchlet-snmp-secret-cleanup.log"
mkdir -p "${REPORT%/*}"
rm -f "${REPORT}"
restarted=0
profile_installed=0
snmp_saved=0
unclean=""
left() {
  unclean=yes
  vlab::log "LEFT ON ${SL_SW}: $*"
  printf 'LEFT ON %s: %s\n' "${SL_SW}" "$*" >>"${REPORT}"
}
# no_objects: the applied generation and the switch's own Secret have nothing
# of the scenario.
no_objects() {
  local g names keys
  names="$(kubectl get switchsystem "${P}" --ignore-not-found -o name 2>/dev/null)" && [[ -z "${names}" ]] || return 1
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "$(sc '{.status.appliedGeneration}')" == "${g}" && -z "$(sc '{.spec.system.snmp}')" ]] || return 1
  keys="$(kubectl get secret -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" --ignore-not-found -o json | jq -r '.data // {} | keys[]')" || return 1
  [[ "${keys}" != *snmp-* ]]
}
cleanup() {
  local rc=$? by_hand
  trap '' TERM INT HUP PIPE
  set +e
  by_hand="once no transaction is in flight: 'sudo systemctl stop snmp', put the SNMP, SNMP_COMMUNITY and SNMP_USER rows and /etc/sonic/snmp.yml of ${BACKUP} back, remove the usmUser lines from /var/lib/snmp/snmpd.conf in the snmp container, 'sudo systemctl start snmp', 'sudo config save -y' and remove ${BACKUP}"
  kubectl delete switchsystem "${P}" --ignore-not-found --wait=false >/dev/null 2>&1
  if ((restarted)); then
    if ! vlab::wait_for 420 5 "${SL_SW}: an applied generation without the scenario's objects" no_objects; then
      dump
      left "SNMP settings of the scenario in its SwitchConfig. Manual step: find out why no generation without SwitchSystem ${P} is applied; then ${by_hand}"
    elif ((snmp_saved)); then
      if ! snmp_settings restore || ! vlab::sync_saved_config "${SL_IP}"; then
        left "the scenario's SNMP credentials. Manual step: ${by_hand}"
      fi
    fi
    sl::restore_switchlet || left "a switchlet with other flags, or none. Manual step: remove ${SL_DROPIN_DIR}, run 'systemctl daemon-reload' and restart ${SL_UNIT}"
  fi
  kubectl delete secret -n "${SECRET_NAMESPACE}" "${P}" --ignore-not-found >/dev/null 2>&1 ||
    left "Secret ${SECRET_NAMESPACE}/${P} in the cluster. Manual step: delete it"
  if ((profile_installed)); then
    vlab::ssh "${SL_IP}" "sudo rm -f /etc/sonic/sonic-operator-host-profile.json" ||
      left "the scenario's host profile. Manual step: remove /etc/sonic/sonic-operator-host-profile.json"
  fi
  [[ -z "${unclean}" ]] || rc="${VLAB_UNCLEAN_CODE}"
  exit "${rc}"
}

others="$(kubectl get switchsystems -o json | jq -r --arg sw "${SL_SW}" '.items[] | select(.spec.switchRef.name == $sw) | .metadata.name')"
[[ -z "${others}" ]] || vlab::skip "${SL_SW} already has a SwitchSystem: ${others}"
[[ "$(vlab::ssh "${SL_IP}" "sudo test -e ${BACKUP} && echo yes || echo no" | tr -d '\r')" == no ]] ||
  vlab::die "${SL_SW}: ${BACKUP} is left from an earlier run that could not restore the SNMP settings; restore them first"
# SONiC starts the container some minutes after a boot or a config reload.
snmpd_runs() { [[ "$(vlab::ssh "${SL_IP}" "docker exec snmp supervisorctl status snmpd" 2>/dev/null </dev/null)" == *RUNNING* ]]; }
vlab::wait_for 420 5 "snmpd on ${SL_SW}" snmpd_runs || vlab::die "${SL_SW}: snmpd does not run in the snmp container"

trap cleanup EXIT
case "$(install_profile snmp)" in
installed) profile_installed=1 ;;
present) vlab::log "${SL_SW}: keeps its own host profile" ;;
*) vlab::die "${SL_SW}: cannot install the host profile" ;;
esac
vlab::log "${SL_SW}: restarting the switchlet with host writes"
restarted=1
sl::run_own "${host_args[@]}" || fail "${SL_SW}: the switchlet did not reconnect with host writes"
vlab::sync_saved_config "${SL_IP}"
snmp_settings save || vlab::die "${SL_SW}: cannot keep the SNMP settings"
snmp_saved=1
failed_before="$(sc '{.status.failedGeneration}')"

# 0. Settings that are not the operator's.
# foreign_rows add|clear: adds the community on stdin, or removes every SNMP row.
# It prints a digest of the SNMP rows afterwards.
foreign_rows() {
  local script
  # shellcheck disable=SC2016 # expanded on the switch
  script='
import hashlib, json, subprocess, sys
def run(*args):
    return subprocess.run(args, stdout=subprocess.PIPE, check=True, text=True).stdout
def rows():
    db = json.loads(run("sonic-cfggen", "-d", "--print-data"))
    return {t: db.get(t, {}) for t in ("SNMP", "SNMP_COMMUNITY", "SNMP_USER")}
value = sys.stdin.read().strip()
if sys.argv[1] == "add":
    run("sonic-db-cli", "CONFIG_DB", "HSET", "SNMP_COMMUNITY|" + value, "TYPE", "RO")
elif sys.argv[1] == "clear":
    for table, old in rows().items():
        for key in old:
            run("sonic-db-cli", "CONFIG_DB", "DEL", table + "|" + key)
print(hashlib.sha256(json.dumps(rows(), sort_keys=True).encode()).hexdigest())'
  printf '%s\n' "${2:-}" | vlab::ssh "${SL_IP}" "sudo python3 -c $(printf '%q' "${script}") $1" | tr -d '\r'
}
apply_objects() {
  {
    secret_object "${old[@]}"
    echo ---
    system_object
  } | kubectl apply -f - >/dev/null
}
refused() {
  local g
  g="$(sc '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "${gen}" && "$(sc '{.status.failedGeneration}')" == "${g}" ]]
}
# host.json has the claim, system.claims.json the parts of it; the second
# file stays when the claim is given up.
journal="$(sl::args_value host-journal-dir "${args[@]}")"
claimed="$(vlab::ssh "${SL_IP}" "sudo grep -qs '\"system\"' '${journal}/host.json' && sudo grep -qs snmp '${journal}/native-runtime/system.claims.json' && echo yes || echo no" | tr -d '\r')"
if [[ "${claimed}" == yes ]]; then
  vlab::log "0. ${SL_SW}: skipped, SNMP is claimed since an earlier run"
else
  rows="$(foreign_rows add "${foreign}")"
  [[ -n "${rows}" ]] || vlab::die "${SL_SW}: cannot add a community"
  gen="$(sl::sc_generation "${SL_SW}")"
  apply_objects
  vlab::wait_for 240 5 "0. ${SL_SW}: the first claim over a foreign community to be refused" refused ||
    fail "the first claim over a foreign community was not refused"
  message="$(sc '{.status.conditions[?(@.type=="Configured")].message}')"
  [[ "${message}" == *ForeignConflict* && "${message}" == *SNMP_COMMUNITY* ]] || fail "the refusal does not name the conflict: $(redact <<<"${message}")"
  has_credential <<<"${message}" && vlab::die "the refusal shows a credential"
  [[ "$(foreign_rows show)" == "${rows}" ]] || fail "the refused claim changed the SNMP rows"
  gen="$(sl::sc_generation "${SL_SW}")"
  kubectl delete switchsystem "${P}" >/dev/null
  sl::wait_applied "${SL_SW}" "${gen}" "0. ${SL_SW}: a generation without the refused object"
  foreign_rows clear >/dev/null || fail "cannot remove the foreign SNMP rows"
  vlab::log "0. ${SL_SW}: the first claim was refused and changed nothing"
fi
failed_before="$(sc '{.status.failedGeneration}')"

# 1. The first credentials.
gen="$(sl::sc_generation "${SL_SW}")"
apply_objects
sl::wait_applied "${SL_SW}" "${gen}" "1. ${SL_SW}: the SNMP credentials of Secret ${P}"
check_applied "the first credentials"
found="$(credentials_in "${old[@]}")"
[[ "${found}" == "${EVERYWHERE}" ]] || fail "the first credentials are applied, but found only in: ${found}"
found="$(credentials_in "${new[@]}")"
[[ "${found}" == "${NOWHERE}" ]] || fail "credentials that are not set yet are in: ${found}"
vlab::log "1. ${SL_SW}: snmpd answers SNMPv2c and SNMPv3 GETs with the first credentials, and not with others"

# 2. Only the values change.
before="$(kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o json)"
gen="$(jq -r .metadata.generation <<<"${before}")"
revision="$(jq -r '.spec.secretRevision // 0' <<<"${before}")"
((revision > 0)) || fail "spec.secretRevision is not set with SNMP credentials"
system_gen="$(kubectl get switchsystem "${P}" -o jsonpath='{.metadata.generation}')"
secret_object "${new[@]}" | kubectl apply -f - >/dev/null
vlab::log "2. Secret ${P} has other values; generation ${gen}, secretRevision ${revision} until now"
sl::wait_applied "${SL_SW}" "${gen}" "2. ${SL_SW}: the changed SNMP credentials"
check_applied "the changed credentials"
after="$(kubectl get switchconfig -n "${SL_NAMESPACE}" "$(vlab::object_name "${SL_SW}")" -o json)"
got="$(jq -r '"\(.metadata.generation) \(.spec.secretRevision)"' <<<"${after}")"
[[ "${got}" == "$((gen + 1)) $((revision + 1))" ]] ||
  fail "generation and secretRevision are ${got}, want $((gen + 1)) $((revision + 1))"
[[ "$(jq -cS '.spec | del(.secretRevision)' <<<"${before}")" == "$(jq -cS '.spec | del(.secretRevision)' <<<"${after}")" ]] ||
  fail "the new generation changes more than secretRevision"
[[ "$(kubectl get switchsystem "${P}" -o jsonpath='{.metadata.generation}')" == "${system_gen}" ]] || fail "the SwitchSystem changed"
found="$(credentials_in "${new[@]}")"
[[ "${found}" == "${EVERYWHERE}" ]] || fail "the changed credentials are applied, but found only in: ${found}"
found="$(credentials_in "${old[@]}")"
[[ "${found}" == "${NOWHERE}" ]] || fail "the old credentials are still in: ${found}"
vlab::log "2. ${SL_SW}: generation $((gen + 1)), secretRevision $((revision + 1)): snmpd answers with the changed credentials and not with the old ones"

# 3. Where they must not be.
has_credential <<<"$(kubectl get secret -n "${SECRET_NAMESPACE}" "${P}" -o json)" || vlab::die "the search does not find the credentials in their own Secret"
switchlet_log="$(sl::switchlet_log "")"
grep -q "applying SwitchConfig ${SL_NAMESPACE}/$(vlab::object_name "${SL_SW}") generation $((gen + 1))" <<<"${switchlet_log}" ||
  fail "the switchlet log does not show generation $((gen + 1))"
kinds="$(kubectl api-resources --api-group=sonic.k8c.io --verbs=list -o name | paste -sd,)"
[[ "${kinds}" == *switchconfigs* && "${kinds}" == *switchsystems* ]] || vlab::die "cannot list the kinds of the operator: ${kinds}"
objects="$(kubectl get "${kinds}" -A -o json --show-managed-fields)"
events="$(kubectl get events -A -o json)"
watchdog_log="$(vlab::ssh "${SL_IP}" "sudo journalctl --no-pager -o cat -u sonic-operator-host-recovery.service")"
leaks=()
has_credential <<<"${objects}" && leaks+=("an object of the operator (spec, status or metadata)")
has_credential <<<"${events}" && leaks+=("the events")
has_credential <<<"${switchlet_log}" && leaks+=("the switchlet's log")
has_credential <<<"${watchdog_log}" && leaks+=("the rollback watchdog's log")
has_credential <"${VLAB_MANAGER_LOG}" && leaks+=("the manager's log")
has_credential <"${VLAB_APPROVER_LOG}" && leaks+=("the CSR approver's log")
((${#leaks[@]} == 0)) || vlab::die "SNMP credentials are in: $(printf '%s; ' "${leaks[@]}")"
vlab::log "3. no credential in the operator's objects, the events and the logs"

vlab::log "PASS: ${SL_SW}: a changed SNMP credential in a Secret is a new generation, which its switchlet applies, and snmpd accepts only the new credential"
