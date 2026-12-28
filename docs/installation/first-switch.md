# First switch

This walkthrough brings one switch under the operator: declare it, let it
install itself, and give it one object to configure. It erases the switch. If the
switch runs SONiC already and is to keep its configuration, see [Install the
switchlet over SSH](/installation/existing-switch).

This sequence runs in the virtual lab (scenarios `095-ztp-install` and
`096-first-boot` in `test/vlab`). The installation through ONIE and SONiC's own
ZTP service follows the sources of SONiC 202511 and has not run on hardware
yet, so start with a switch whose loss is harmless.

## 1. Install the cluster side

Follow [Install with Kustomize](/installation/kustomize) up to and including
[Verify](/installation/kustomize#verify).

## 2. Prepare the network

- The switch gets a fixed address on its management network. The provisioning
  server knows the switch by the source address of its requests.
- DHCP names a ZTP JSON file that points to the provisioning server's `/ztp`; see
  [First boot](/usage/provisioning#first-boot).
- The SONiC installer comes from your ONIE server or from the [provisioning
  server](/usage/provisioning#onie).

## 3. Declare the switch

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: bench-01
spec:
  macAddress: "aa:bb:cc:00:00:01"    # system MAC address, on the label or from ONIE
  serialNumber: "ABC1234567"         # as decode-syseeprom -s prints it
  configDelivery: Switchlet          # the default for a new Switch
  provisioningGeneration: 1
  ztp:
    sourceAddress: "2001:db8:100::11" # the address of step 2
  baseConfiguration:
    frrMode: Unified                  # needed for BGP; leave it out otherwise
```

```sh
kubectl apply -f bench-01.yaml
```

This opens the [provisioning window](/usage/provisioning#enrollment), 30 minutes
by default. FRR mode and [port breakouts](/usage/provisioning#port-breakouts)
are set at the first boot only; a later change needs another installation.

Do not set `nextBootMode: InstallOS`: every later reboot would install SONiC
again.

## 4. Install SONiC

Boot the switch into ONIE install mode from its boot menu. ONIE installs SONiC,
SONiC runs the ZTP script, and the script sets the base configuration, installs
the rollback watchdog and the switchlet, and saves the configuration. If a step
fails, nothing is saved and ZTP runs the script again. `ztp status -v` and
`/var/log/ztp.log` on the switch show the progress.

If the window closed before the switch enrolled, open a new one and let ZTP run
again (`sudo ztp run -y`):

```sh
kubectl patch switch bench-01 --type merge -p "{\"spec\":{\"enrollment\":{\"reopenWindow\":\"$(date +%s)\"}}}"
```

## 5. What you should see

```sh
kubectl sonic status bench-01
kubectl get switchinterfaces | grep bench-01
```

`SwitchletConnected` is `True`, `DeviceReported` is `True`, and the manager
created one `SwitchInterface` per port that the switchlet reported. The applied
generation is that of the switch's `SwitchConfig`, which is still empty.

| Condition of the `Switch` | What to look at |
| --- | --- |
| `SwitchletConnected` `Unknown`, `LeaseMissing` | The switch did not enroll. `kubectl describe switch bench-01` shows the window and its events, `ztp status -v` on the switch the script. |
| `SwitchletConnected` `False`, `LeaseExpired` | It enrolled and stopped renewing: `journalctl -u sonic-operator-agent` on the switch. |
| `DeviceReported` `Unknown`, `NotReported` | The report takes up to a minute after the enrollment. |

See [Switchlet mode](/usage/switchlet) for every reason.

## 6. Manage one object

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVRF
metadata:
  name: bench-01-vrfbench
spec:
  switchRef:
    name: bench-01
  managementPolicy: Manage
  name: VrfBench
```

```sh
kubectl apply -f vrf.yaml
kubectl get switchconfig -n sonic-switches bench-01 -w
```

`GENERATION` increases, then `CONFIGURED`, `RUNNING` and `PERSISTED` become
`True` and `APPLIED` equals `GENERATION`. The switchlet applied the generation
in one transaction, verified it, confirmed it over a new connection to
kube-apiserver and only then saved it to `config_db.json`
([Transactions](/usage/agent#transactions)).

```sh
kubectl get switchvrf bench-01-vrfbench -o wide     # Ready True
```

If the generation fails, `kubectl get switchconfig -n sonic-switches bench-01 -o
wide` shows `FAILED` and the reason, and the condition `Ready` of the object
names what broke. The switch rolled the generation back and does not try it
again until the `SwitchConfig` changes.

With `managementPolicy: Observe`, the default, the switchlet leaves the
configuration alone and does not report it.

## Going back

- Set the object to `Observe`: the switchlet stops managing the VRF, and it stays
  on the switch.
- Delete the object: the switchlet removes the VRF, because it created it.
- Delete the `Switch`: it loses its access to the cluster and keeps its
  configuration.
