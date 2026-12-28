# Install the switchlet over SSH

This page brings a switch under the operator that already runs SONiC and has a
saved configuration (`/etc/sonic/config_db.json`), without reinstalling it. You
log in over SSH and run the script that SONiC's ZTP would otherwise run. The
switch keeps its configuration, except for the hostname and what
`spec.baseConfiguration` sets.

This has not run on hardware yet, so start with a switch whose loss is harmless.

Use another page for:

- a switch without SONiC, or one you want to erase: [First
  switch](/installation/first-switch);
- a switch that an earlier release configured by push: it must be reinstalled,
  see [Moving a switch to the switchlet](/usage/switchlet-migration);
- a switch without `/etc/sonic/config_db.json`: see [First
  boot](/usage/provisioning#first-boot). The script stops there, unless SONiC's
  ZTP is active.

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
  configDelivery: Switchlet
  provisioningGeneration: 1
  ztp:
    sourceAddress: "192.0.2.11"
```

```sh
kubectl apply -f leaf-01.yaml
kubectl wait switch leaf-01 --for=condition=ProvisioningWindowOpen --timeout=2m
```

This opens the [provisioning window](/usage/provisioning#enrollment), 30 minutes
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

If the server's certificate comes from a private CA, copy the CA certificate to
the switch and add `--cacert <file>` to `curl`. Do not use `-k`: the script runs
as root.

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
| `... was not installed by this script (left unchanged)` | Another agent or an earlier installation is on the switch. The message names the file. |

To open a new window:

```sh
kubectl patch switch leaf-01 --type merge -p "{\"spec\":{\"enrollment\":{\"reopenWindow\":\"$(date +%s)\"}}}"
```

## 5. Check the enrollment

```sh
kubectl sonic status leaf-01
kubectl get switchinterfaces | grep leaf-01
```

`SwitchletConnected` and `DeviceReported` are `True`, and there is one
`SwitchInterface` per port. If not, see [What you should
see](/installation/first-switch#5-what-you-should-see), and on the switch
`journalctl -u sonic-operator-agent`.

## 6. Take over configuration

Until you create objects with `managementPolicy: Manage`, the switchlet
configures nothing. What is on the switch stays there and is not imported into
the cluster.

- An object that describes what the switch already has **adopts** it. Deleting
  the object later leaves what was there before.
- An object that contradicts a value on the switch is refused with
  `ForeignConflict`, and the value stays. Change the object, or change the
  switch by hand first.
- Configuration that no object describes is left alone.

Start with one object that carries no traffic, as in [Manage one
object](/installation/first-switch#6-manage-one-object), and then take over the
rest step by step. [Ownership and
deletes](/usage/agent#ownership-and-deletes) has the details.
