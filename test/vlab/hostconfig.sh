#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Helpers of the scenarios that change host settings
# (056-switchlet-system-services, 057-switchlet-port-system, 063-config-import,
# 067-switchlet-snmp-secret). Source it after lib.sh.
# They work on the switch at the address in ip, which the scenario sets.

# shellcheck disable=SC2154 # ip is set by the scenario

# keep_running_config keeps the running CONFIG_DB on the switch;
# check_running_config [TABLE...] fails, naming the keys that differ (never
# values), if it changed since, apart from the tables named.
keep_running_config() {
  vlab::ssh "${ip}" "sudo sh -c 'sonic-cfggen -d --print-data > /root/vlab-running.json'"
}
check_running_config() {
  vlab::ssh "${ip}" "sudo python3 - $*" <<'EOF'
import json, subprocess, sys
old = json.load(open("/root/vlab-running.json"))
new = json.loads(subprocess.run(["sonic-cfggen", "-d", "--print-data"], capture_output=True, check=True).stdout)
def flat(d):
    return {(t, k, n): v for t, rows in d.items() if t not in sys.argv[1:] for k, r in rows.items()
            for n, v in (list(r.items()) if isinstance(r, dict) else [("", r)]) + [("<row>", "")]}
a, b = flat(old), flat(new)
diff = sorted(k for k in a.keys() | b.keys() if a.get(k) != b.get(k))
for k in diff[:40]:
    # The key of an SNMP community is the community itself.
    shown = (k[0], "(not shown)", k[2]) if k[0] == "SNMP_COMMUNITY" else k
    print("added" if k not in a else "removed" if k not in b else "changed", "|".join(map(str, shown)), file=sys.stderr)
sys.exit(1 if diff else 0)
EOF
}

# install_profile [snmp] installs a host profile qualified for the lab image, as
# the fleet's qualification would: the digests of the image, the templates and
# the NTP and interfaces consumers on the switch, and with "snmp" those of the
# SNMP container too, which must exist. It prints "installed", or "present" when
# the switch has a profile already (which it keeps).
install_profile() {
  vlab::ssh "${ip}" "sudo python3 - ${1:-}" <<'EOF' | tr -d '\r'
import hashlib, io, json, os, subprocess, sys, tarfile
path = "/etc/sonic/sonic-operator-host-profile.json"
if os.path.exists(path):
    print("present")
    raise SystemExit
h = lambda p: hashlib.sha256(open(p, "rb").read()).hexdigest()
profile = {
    "imageSHA256": h("/etc/sonic/sonic_version.yml"),
    "interfacesSHA256": h("/usr/share/sonic/templates/interfaces.j2"),
    "chronySHA256": h("/usr/share/sonic/templates/chrony.conf.j2"),
    "ntpBackend": "chrony",
    "consumerSHA256": {
        "ntp-generator": h("/usr/bin/chrony-config.sh"),
        "ntp-startup": h("/usr/local/sbin/chronyd-starter.sh"),
        "ntp-daemon": h("/usr/sbin/chronyd"),
        "interfaces-generator": h("/usr/bin/interfaces-config.sh"),
    },
}
if sys.argv[1:] == ["snmp"]:
    def c(p):
        out = subprocess.run(["docker", "cp", "-L", "snmp:" + p, "-"], stdout=subprocess.PIPE, check=True).stdout
        tar = tarfile.open(fileobj=io.BytesIO(out))
        return hashlib.sha256(tar.extractfile(tar.next()).read()).hexdigest()
    profile["snmpSHA256"] = c("/usr/share/sonic/templates/snmpd.conf.j2")
    profile["consumerSHA256"].update({
        "snmp-init": c("/usr/bin/docker-snmp-init.sh"),
        "snmp-startup": c("/usr/bin/start.sh"),
        "snmp-importer": c("/usr/bin/snmp_yml_to_configdb.py"),
        "snmp-supervisor-template": c("/usr/share/sonic/templates/supervisord.conf.j2"),
        "snmp-daemon": c("/usr/sbin/snmpd"),
        "snmp-library": c("/usr/lib/x86_64-linux-gnu/libnetsnmp.so.40"),
    })
with open(path + ".tmp", "w") as f:
    json.dump(profile, f)
os.chmod(path + ".tmp", 0o644)
os.rename(path + ".tmp", path)
print("installed")
EOF
}

# ntp_server_in SERVER says where the switch has the NTP server, as
# "db conf daemon saved" (CONFIG_DB, chrony.conf, chronyd's sources, the
# saved configuration) with - for each place it is not.
ntp_server_in() {
  vlab::ssh "${ip}" "sudo python3 - '$1'" <<'EOF' | tr -d '\r'
import json, subprocess, sys
s = sys.argv[1]
run = lambda *a: subprocess.run(a, capture_output=True, text=True).stdout
db = run("sonic-db-cli", "CONFIG_DB", "KEYS", "NTP_SERVER|" + s).strip() != ""
conf = any(s in line.split() for line in open("/etc/chrony/chrony.conf"))
daemon = any(line.split(",")[2:3] == [s] for line in run("chronyc", "-c", "-N", "sources").splitlines())
saved = s in json.load(open("/etc/sonic/config_db.json")).get("NTP_SERVER", {})
print(" ".join(w if ok else "-" for w, ok in (("db", db), ("conf", conf), ("daemon", daemon), ("saved", saved))))
EOF
}
