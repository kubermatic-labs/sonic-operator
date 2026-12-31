# Install the switchlet over SSH

This page brings a switch under the operator that already runs SONiC and has a
saved configuration (`/etc/sonic/config_db.json`), without reinstalling it. You
log in over SSH and run the script that SONiC's ZTP would otherwise run. The
switch keeps its configuration, except for the hostname and what
`spec.baseConfiguration` sets.

This has run once on hardware, on a Dell Z9100 with SONiC 202511. The switchlet
adopted the ports, VLANs, L3 interfaces, BGP, NTP and SNMP, and the management
settings without changing their configuration; NTP and SNMP restarted once. Not
tested on hardware are a rollback after a change that cuts the management path, a
reboot and a reinstallation. That switch had been managed by push delivery of an
earlier release, which is not a supported starting point. So start with a switch
whose loss is harmless.

Use another page for:

- a switch without SONiC, or one you want to erase: [First
  switch](/installation/first-switch);
- a switch without `/etc/sonic/config_db.json`: see [First
  boot](/usage/provisioning#first-boot). The script stops there, unless SONiC's
  ZTP is active;
- a switch with `sonic-operator-agent`, the agent of v0.2.0-beta.1 or earlier: see
  [Upgrading a switch with the old
  agent](/usage/provisioning#upgrading-a-switch-with-the-old-agent). The script
  refuses it.

## 1. Before you start

- The cluster side is installed as in [Install with
  Kustomize](/installation/kustomize), up to and including
  [Verify](/installation/kustomize#verify).
- You can log in to the switch over SSH and use `sudo`.
- The switch reaches the provisioning server, the server with the switchlet and
  watchdog files, and kube-apiserver. The manager needs no route to the switch.
- The provisioning server sees the switch's own address. It finds the `Switch`
  by the source address of the request, so source NAT or a proxy in between
  breaks this.
- The management VRF is off (`show mgmt-vrf`). Neither the script nor the
  switchlet's service selects a VRF, and this case is not tested.

## 2. Check the switch

Run these on the switch. The first three print the values for step 3; replace
`192.0.2.5` with the address of the provisioning server.

```sh
sudo decode-syseeprom -s              # spec.serialNumber
cat /sys/class/net/eth0/address       # spec.macAddress
ip route get 192.0.2.5                # spec.ztp.sourceAddress, after "src"
hostname                              # spec.hostname
```

Then compare the running configuration with the saved one:

```sh
diff <(sudo sonic-cfggen -d --print-data | python3 -m json.tool --sort-keys) \
     <(sudo cat /etc/sonic/config_db.json | python3 -m json.tool --sort-keys)
```

Resolve every difference that you do not want to keep. The script does not save
the running configuration, but the switchlet does, as a whole, once its first
change is confirmed. What was only running until then survives a reboot
afterwards.

`spec.macAddress` must be the address that `eth0` has now. The switchlet sends
that address with the join token, and enrollment is refused if it is another one
than in the `Switch`. If the management MAC address was changed on this switch,
use the changed address, not the one on the label.

Keep a copy of `/etc/sonic/config_db.json`. It can hold passwords, so keep it
private.

### If the switch runs BGP

The operator's default BGP backend needs the unified FRR mode:

```sh
sonic-db-cli CONFIG_DB HGET 'DEVICE_METADATA|localhost' docker_routing_config_mode
sonic-db-cli CONFIG_DB HGET 'DEVICE_METADATA|localhost' frr_mgmt_framework_config
```

| The switch | `spec.baseConfiguration.frrMode` |
| --- | --- |
| Prints `unified` and `true` | `Unified`. The script leaves the mode as it is. |
| Is in another mode and has no routing configuration | `Unified`, if the operator is to configure BGP. The script changes the mode and restarts `bgp.service`. |
| Is in another mode and has routing configuration, also from a factory preset | Leave it out: the script would stop. If the operator is to configure BGP, remove the routing configuration before you run the script for the first time, or reinstall the switch: once the switchlet has applied a change, the script does not change the mode any more. |

Routing configuration includes IP addresses on ports and loopbacks; see [FRR
mode](/usage/provisioning#frr-mode).

## 3. Declare the switch

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  hostname: leaf-01                  # the name of the object if left out
  macAddress: "aa:bb:cc:00:00:01"
  serialNumber: "ABC1234567"
  provisioningGeneration: 1
  ztp:
    sourceAddress: "192.0.2.11"
```

```sh
kubectl apply -f leaf-01.yaml
kubectl wait switch leaf-01 --for=condition=ProvisioningWindowOpen --timeout=2m
```

If `SwitchInterface` objects for this switch exist already, for example from an
earlier installation or from Git, look for those that manage the admin state of their
port before you go on. They have `managementPolicy: Manage` and the annotation
`sonic.k8c.io/manage-admin-state: "true"`:

```sh
kubectl get switchinterfaces -o json | jq -r '.items[]
  | select(.spec.switchRef.name == "leaf-01")
  | select(.spec.managementPolicy == "Manage")
  | select(.metadata.annotations["sonic.k8c.io/manage-admin-state"] == "true")
  | "\(.metadata.name) \(.spec.nativeName) \(.spec.adminState)"'
```

The operator sets `spec.adminState` on these ports as soon as the switch is enrolled.
A wrong `Down` shuts the port down. Set the objects to `managementPolicy: Observe`
until you take over the port, or check that `adminState` is what the port has now.
With `Observe`, a `SwitchInterface` changes nothing, with or without the annotation. A
manager from before this rule sets the admin state with `Observe` too; see [Port admin
state](/usage/network-resources#port-admin-state).

The `kubectl apply` above opens the [provisioning window](/usage/provisioning#enrollment), 30 minutes
by default.

- **Hostname.** The script sets it on the switch, before it compares the serial
  number. Without `spec.hostname` the switch is renamed to the name of the
  `Switch` object.
- **Breakouts.** Leave `spec.baseConfiguration.breakouts` out to keep the ports
  as they are. The script does not break out a port that is in use; see [Port
  breakouts](/usage/provisioning#port-breakouts).
- **`nextBootMode`.** Do not set `InstallOS`: every later reboot would install
  SONiC again.

## 4. Run the script

Log in to the switch and run this there, not on your own machine: the server
would see the wrong address. Replace the URL with your provisioning server.

```sh
sudo bash -s -- https://provisioning.example.com:8082/ztp <<'EOF'
set -eu
umask 077
dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
code="$(curl -sS -m 30 -D "$dir/headers" -o "$dir/ztp.sh" -w '%{http_code}' "$1")"
if [ "$code" != 200 ]; then
  echo "GET $1 answered $code: $(head -c 400 "$dir/ztp.sh")" >&2
  exit 1
fi
if grep -i '^X-Sonic-Enrollment:' "$dir/headers" >&2; then
  echo "the script has no join token, so it was not run" >&2
  exit 1
fi
bash "$dir/ztp.sh" </dev/null
EOF
```

If the server's certificate comes from a private CA, see [Private
CA](#private-ca) first. Do not use `-k`: the script runs as root.

The script holds the single-use join token of the switch. The commands keep it
in a private directory and remove it at the end. Do not print it or store it
elsewhere.

It installs the rollback watchdog and the switchlet, and ends with
`sonic-operator: the switchlet is installed and running`. The switchlet then
enrolls by itself. [Installing the
switchlet](/usage/provisioning#installing-the-switchlet) lists every step.

If the script fails or the SSH session ends early, solve the reason it names and
run the commands again. Files that are right already are kept. Once the switch
has enrolled, do not run them again without need: while the window is open, that
raises an `EnrollmentConflict`.

| What you see | What to do |
| --- | --- |
| `no switch configured for ZTP source address "..."` | Set `spec.ztp.sourceAddress` to the address in the message, if it is the switch's own. |
| `multiple switches use ZTP source address "..."` | Give every `Switch` its own address. If they share one, there is NAT in between. |
| `answered 503` | The window is not open yet. Try again after a few seconds. |
| `X-Sonic-Enrollment: WindowClosed` or `TooManyTokens` | Open a new window, see below. |
| `X-Sonic-Enrollment: AlreadyRedeemed` | A switch enrolled in this window already. If it was not this one, find out which one did before you open a new window. |
| `the switch reports serial number ...` | Correct `spec.serialNumber`, or `spec.ztp.sourceAddress` if this is another switch. |
| `cannot download ... (HTTP status 000 ...)` | The switch does not reach the file server, or does not trust its certificate: see [Private CA](#private-ca). |
| `... was not installed by this script (left unchanged)` | Another switchlet or an earlier installation is on the switch. The message names the file. |

To open a new window:

```sh
kubectl patch switch leaf-01 --type merge -p "{\"spec\":{\"enrollment\":{\"reopenWindow\":\"$(date +%s)\"}}}"
```

### Private CA

Three connections check a certificate that the switch may not trust yet:

| Connection | How it trusts the CA |
| --- | --- |
| Your `curl` in the commands above | Copy the CA certificate to the switch and add `--cacert <file>`. |
| The script's downloads, and the switchlet's enrollment | The manager's `--enrollment-server-ca-file`, see [Private CA for the provisioning server](/usage/provisioning#private-ca-for-the-provisioning-server). |
| The switchlet to kube-apiserver | Nothing to do: the script brings that CA. |

Releases up to v0.2.0-beta.1 do not have `--enrollment-server-ca-file`, and a
switchlet of such a release ignores the CA that a newer manager sends. There, add
the CA to the trust store of the switch before you run the script:

```sh
sudo cp ca.crt /usr/local/share/ca-certificates/sonic-operator-enrollment.crt
sudo update-ca-certificates
```

This makes every program on the switch trust the CA. Once the switch has enrolled
([step 5](#5-check-the-enrollment)), you can remove it again. Renewals of the
certificate go to kube-apiserver and do not need it; a new enrollment does.

```sh
sudo rm /usr/local/share/ca-certificates/sonic-operator-enrollment.crt
sudo update-ca-certificates
```

If the switchlet was already running when you added the CA, restart it: it reads
the trust store once. In these releases its service is called
`sonic-operator-agent`:

```sh
sudo systemctl restart sonic-operator-agent
```

## 5. Check the enrollment

```sh
kubectl sonic status leaf-01
kubectl get switchinterfaces | grep leaf-01
```

`SwitchletConnected` and `DeviceReported` are `True`, and there is one
`SwitchInterface` per port. If not, see [What you should
see](/installation/first-switch#5-what-you-should-see), and on the switch
`journalctl -u sonic-operator-switchlet`.

| The journal says | What to do |
| --- | --- |
| `certificate signed by unknown authority` | See [Private CA](#private-ca). |
| `enrollment refused`, and the `Switch` has an `EnrollmentRejected` event about the serial number or MAC address | Set `spec.macAddress` to `cat /sys/class/net/eth0/address`, open a new window and run the script again. |

## 6. Take over configuration

Until you create objects with `managementPolicy: Manage`, the switchlet
configures nothing. What is on the switch stays there.

- An object that describes what the switch already has **adopts** it. Deleting
  the object later leaves what was there before.
- An object that contradicts a value on the switch is refused with
  `ForeignConflict`, and the value stays. Change the object, or change the
  switch by hand first.
- Configuration that no object describes is left alone. `SwitchSystem` and
  `SwitchManagement` describe whole sets: all NTP servers, all SNMP communities and
  users, all addresses of `eth0`. If the switch has one that the object does not
  declare, the object is refused with `ForeignConflict` as well. See [Taking over
  existing settings](/usage/host-resources#taking-over-existing-settings).

The admin state of a port is not adopted but set: a `SwitchInterface` with
`managementPolicy: Manage` and the annotation
`sonic.k8c.io/manage-admin-state: "true"` overwrites it with `spec.adminState`. Check
that value before you set such an object to `Manage`. Without the annotation, the
admin state stays as it is. See [Port admin
state](/usage/network-resources#port-admin-state).

`kubectl sonic import` writes the objects for you, and `kubectl sonic diff` compares
the declared with the running configuration. Both need a switchlet with `--switchlet-commands`, which the script sets only if the manager runs
with its own flag `--switchlet-commands`. For a single switch, see [Turn on operator
commands on one switch](/usage/switchcommand#turn-on-operator-commands-on-one-switch).

### Import the running configuration

```sh
kubectl sonic import leaf-01 > leaf-01-config.yaml
```

The command has to list every kind it prints; see [Access for
imports](/usage/switchcommand#access-for-imports).

1. Read what the command prints on the terminal. It lists the configuration that is
   in no object, by table, key and field. The operator leaves that as it is; if you
   need it under the operator, [the reasons](/usage/switchcommand#importing-the-running-configuration)
   say what is missing. BGP that was configured by hand is among it.
2. Create the Secret it names, if the switch has an SNMP community. The value must
   be the one on the switch. With another one, the switch refuses the object with
   `ForeignConflict` once you set it to `Manage`.
3. Read the file, and apply it:

   ```sh
   kubectl apply -f leaf-01-config.yaml
   ```

   Every object has `managementPolicy: Observe`, so the operator changes no setting
   of the switch yet. The switch does get a new `SwitchConfig` generation that names
   the objects as observed, and once that is confirmed the switchlet saves the whole
   running configuration. What somebody changed and did not save is saved with it,
   so compare the running with the saved configuration [as
   above](#2-check-the-switch) first. For the `SwitchInterface` objects, `kubectl apply` warns that they were not
   created by it; that is expected.

### Set the objects to Manage

Start with one object that carries no traffic, and then take over the rest step by
step:

```sh
kubectl patch switchvrf leaf-01-vrf-vrfblue --type merge -p '{"spec":{"managementPolicy":"Manage"}}'
kubectl wait switchvrf leaf-01-vrf-vrfblue --for=condition=Ready --timeout=5m
```

An object needs those it refers to: a VLAN its port channels, a VLAN interface its
VLAN, a BGP peer its BGP instance. Set those to `Manage` first, or together. Do the
import shortly before: what somebody changes on the switch after it makes an
object contradict the switch, and it is refused with `ForeignConflict`. [Ownership and
deletes](/usage/switchlet-reference#ownership-and-deletes) has the details.

### NTP, SNMP and the management interface

A `SwitchSystem` and a `SwitchManagement` hold whole sets, and must have everything
that the switch has:

- `SwitchSystem` with `spec.ntp`: all NTP servers.
- `SwitchSystem` with `spec.snmp`: the SNMP community and all SNMPv3 users.
- `SwitchSystem` with `spec.syslog` or `spec.dns`: all syslog servers, or all DNS
  servers.
- `SwitchManagement`: all addresses of `eth0`.

An imported object has them, so the switch accepts it and changes nothing in
CONFIG_DB. If somebody adds an NTP server on the switch after the import, or the
community in the Secret has a typo, the switch refuses the object with
`ForeignConflict` and changes nothing. That rolls back the whole generation, with
the other objects in it, and it is not attempted again until an object changes. See
[Taking over existing settings](/usage/host-resources#taking-over-existing-settings).

::: warning The refusal is for the first claim only
Once the switch has applied the object, the object replaces the whole set with every
change. That ends with the first applied generation that is without the settings:
the object is deleted, set back to `Observe`, or left out, for example because its
Secret is missing. The settings stay on the switch, and the next object is checked
like the first one. In a few cases the switch still holds the claim, and an object
replaces the set from the start; see [Deleting an object and creating it
again](/usage/host-resources#deleting-an-object-and-creating-it-again). So compare
every time before you set it to `Manage`.
:::

Take them over last, one at a time. NTP and SNMP can restart once. Directly before
each:

1. Import again, and read what it says about the object:

   ```sh
   kubectl sonic import leaf-01 >/dev/null
   ```

   It must say `no difference` below the object. If it names a field, such as
   `ntp.servers`, somebody changed the switch: correct the object first. A field
   under `not compared` is no difference, so leave it in the object and check it by
   hand: the community as in the next step, and `mac` of a `SwitchManagement`, which
   the import does not read, against `cat /sys/class/net/eth0/address` on the switch.
2. For SNMP, compare the community in the Secret with the one on the switch. The
   import cannot do that, because the community does not leave the switch:

   ```sh
   # on the switch
   sudo sonic-db-cli CONFIG_DB KEYS 'SNMP_COMMUNITY|*'
   # where you run kubectl
   kubectl -n sonic-operator-system get secret leaf-01-snmp -o jsonpath='{.data.community}' | base64 -d
   ```
3. Set the object to `Manage`.
