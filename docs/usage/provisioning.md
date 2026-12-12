# Provisioning (ZTP + ONIE)

The provisioning server serves ZTP scripts and ONIE installer artifacts over HTTP so that new switches can install SONiC and receive their initial configuration. It can run as part of the controller manager or as a standalone binary.

When embedded in the manager, provisioning is not served while the manager runs with `--observe-only=true` (the default).

## Manager flags
- `--disable-static-config`: do not start the provisioning HTTP server (default `false`).
- `--http-server-address`: bind address for the provisioning server.
- `--ztp-config-file`: JSON file with ZTP parameters (default `/etc/ztp.json`).
- `--ztp-mode`: ZTP source: `templates` (default), `configmap`, or `generated`.
- `--bootstrap-control-kubeconfig-file`: optional control kubeconfig mounted into the operator and made available to opted-in generated containers.
- `--onie-installer-dir`: directory containing ONIE installer files (default `/var/lib/sonic-operator/onie`).
- `--http-server-tls-cert-file`, `--http-server-tls-key-file`: serve ZTP, ONIE and enrollment over HTTPS, for switches whose ONIE supports it.
- Enrollment flags: see [Enrollment](#enrollment).

## ZTP
- `templates` renders the static scripts in `internal/ztp/templates` from the JSON ZTP configuration.
- `configmap` serves the selected ConfigMap key verbatim.
- `generated` renders one complete script from the matching `Switch` object.
- The ZTP script is served at `GET /ztp`.

## ConfigMap ZTP mode

Set `--ztp-mode=configmap` to select a full ZTP script from a ConfigMap. The provisioning server matches the source address of `GET /ztp` to `spec.ztp.sourceAddress` on a `Switch`, then returns the configured ConfigMap key verbatim. A missing switch, ConfigMap, or key is an error; no generated commands are appended and the leaf/spine templates are never used in this mode.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  ztp:
    sourceAddress: "2001:db8:100::11"
    scriptRef:
      namespace: sonic-operator-system
      name: leaf-01-ztp
      key: ztp.sh
```

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: leaf-01-ztp
  namespace: sonic-operator-system
data:
  ztp.sh: |
    #!/bin/bash
    set -euo pipefail
    hostnamectl set-hostname leaf-01
```

## Generated ZTP mode

Set `--ztp-mode=generated` to render the entire ZTP script from the matching
`Switch` object. No ConfigMap script is read in this mode. The generated script
configures the hostname, saves SONiC configuration, writes any requested global
credential, and starts declared Docker containers.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: switch-1
spec:
  hostname: switch-1
  ztp:
    sourceAddress: "2001:db8:100::11"
  containers:
  - name: wirelet
    image: ghcr.io/ironcore-dev/wirelet:fixed-1
    securityContext:
      runAsUser: 65532
      runAsGroup: 65532
    args:
    - --name=switch-1
    - --interface=Ethernet0
    injectControlKubeconfig: true
```

Each container is pulled and started with host networking and Docker's
`unless-stopped` restart policy. `command` overrides the image entrypoint;
`args` are appended after `command` or the image entrypoint. `hostname`
defaults to the `Switch` object name when omitted. Containers are
best effort: a failure to prepare or start one is logged and does not prevent
other containers from being attempted.

### Volumes

Generated ZTP follows the Kubernetes Pod volume model: define named volumes in
`spec.volumes`, then refer to them from a container's `volumeMounts`. The
current generated Docker runtime supports `hostPath` volumes only:

```yaml
spec:
  volumes:
  - name: dbus
    hostPath:
      path: /var/run/dbus
      type: Directory
  containers:
  - name: sonic-agent
    image: ghcr.io/giluerre/sonic-agent:latest
    command: ["/switch-agent-server"]
    args: ["-port", "57400"]
    securityContext:
      runAsUser: 0
    volumeMounts:
    - name: dbus
      mountPath: /var/run/dbus
```

This renders a Docker mount before the image, for example
`-v /var/run/dbus:/var/run/dbus:rw`. The volume and mount names must match;
host paths and mount paths must be absolute.

### ONIE boot discovery

Generated ZTP can persistently configure the next SONiC reboot to enter ONIE
install discovery:

```yaml
spec:
  nextBootMode: InstallOS
```

The generated script creates an `onieboot.mount` unit for the `ONIE-BOOT`
partition and a `sonic-operator-onie-install.service` unit. The latter runs on
every SONiC boot and sets `next_entry=ONIE` plus `onie_mode=install`. It does
not reboot the switch immediately; the next reboot enters ONIE install mode.
`None` (or omitting `nextBootMode`) leaves the normal boot path unchanged.
This boot-lifecycle setup is rendered before hostname and bootstrap-container
steps, and remains strict: a failure to configure it stops the script.

### Global control kubeconfig

`injectControlKubeconfig: true` is an explicit opt-in to the operator's global
control kubeconfig. The default manager manifest mounts a Secret named
`control-kubeconfig` in the operator namespace at
`/etc/sonic-operator/control-kubeconfig/kubeconfig` and passes that path with
`--bootstrap-control-kubeconfig-file`.

Create the Secret before provisioning a switch that requests injection:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: control-kubeconfig
  namespace: sonic-operator-system
type: Opaque
stringData:
  kubeconfig: |
    # a deliberately restricted control-cluster kubeconfig
```

Containers use `securityContext.runAsUser` and `securityContext.runAsGroup`,
which map to Docker's `--user` option. The generated ZTP script writes a
private credential file per opted-in container, owned by that container's
configured user/group with mode `0600`, bind-mounts it read-only at
`/var/run/sonic-operator/control-kubeconfig`, and sets `KUBECONFIG` to that
path in the opted-in container. `injectControlKubeconfig: true` requires
`securityContext.runAsUser`.

This is a shared bootstrap credential. Use a restricted identity only; do not
mount an administrator kubeconfig. The current ZTP endpoint is HTTP, so this
mechanism is appropriate for controlled lab networks only until credential
delivery is protected by HTTPS and a short-lived bootstrap flow.

## Enrollment

With `--enable-enrollment` (off by default) a switch proves who it is once,
with a single-use join token, and gets a client certificate for a key it
generated itself. The ZTP script carries the token but no Kubernetes
credential. This is the cluster side of the switchlet design
(`docs/design/target-architecture-revised.md`, "Enrollment and switch
identity"). The approver and the per-switch RBAC are not part of it yet, so
every enrollment request currently waits for an operator.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  macAddress: "aa:bb:cc:00:00:01"
  serialNumber: "ABC1234567"
  provisioningGeneration: 1
  enrollment:
    approval: Manual   # default Automatic
  ztp:
    sourceAddress: "2001:db8:100::11"
```

1. Setting `spec.provisioningGeneration` to a positive value, or increasing
   it, opens a provisioning window (`--provisioning-window`, default 30
   minutes). The Switch reports it in `status.enrollment` and the
   `ProvisioningWindowOpen` condition. Zero leaves the switch out of
   enrollment. The generation cannot decrease.
2. While the window is open, `GET /ztp` in generated mode issues a random join
   token, stores its SHA-256 in a Secret named after the switch in
   `sonic-enrollment` (bound to `spec.serialNumber`, `spec.macAddress` and the
   window), and writes `/etc/sonic-operator/enrollment/bootstrap.json` on the
   switch (mode `0600`). The bootstrap holds the token, the kube-apiserver URL
   and CA bundle, the enrollment URLs and, if configured, the switchlet
   artifact URL, digest and signing key. Fetching the script again before the
   token is redeemed replaces the token and raises a `JoinTokenReissued`
   event.
3. The switch posts its serial number, MAC address, join token and a PKCS#10
   request for `CN=switch:<name>:<tag>:<provisioningGeneration>,
   O=sonic-operator:switches` to `POST /enroll`; the bootstrap's `username`
   carries the exact CN. `<tag>` is the first 12 hex characters of the
   SHA-256 of the Switch's UID, so a Switch deleted and created again under
   the same name has a different identity. The provisioning server checks
   the token, the binding and the request, consumes the token and creates a
   `CertificateSigningRequest` for the `kubernetes.io/kube-apiserver-client`
   signer with a 30-day lifetime. It can create requests but not approve
   them. The `sonic.k8c.io/enrollment-approval` annotation carries
   `spec.enrollment.approval`.
4. The switch polls `GET /enroll/certificate/<name>` until the certificate is
   issued (`202` pending, `200` issued, `403` denied or failed).

A token can be redeemed once. Each of the following means that a second
party holds a token of the window. It is refused with `409`, sets the
`EnrollmentConflict` condition on the Switch, raises an event and increments
`sonic_enrollment_conflicts_total`:

- the redeemed token is presented again with a different request;
- a token that a later `GET /ztp` of the same window replaced is presented,
  before or after the window's token was redeemed. The provisioning server
  keeps the hashes of replaced tokens for the rest of the window. If this
  happens before redemption, the window's current token is refused as well,
  so neither party enrolls until a new window opens;
- `GET /ztp` is requested again after the window's token was redeemed.

A switch uses the token of its latest ZTP run, so a plain ZTP retry before
redemption (fetch again, then enroll with the new token) raises no conflict.
Two ZTP runs of the same switch that overlap, or a ZTP rerun after the switch
enrolled, do raise one: the provisioning server cannot tell them from a
second device. Either the switch lost its key or ran ZTP twice, or someone
else tried to enroll in its place; check which device holds the identity and
bump `spec.provisioningGeneration` (or reopen the window) to replace it. Once
redeemed, the window serves no further token, so a captured ZTP script is
useless. A window issues at most 33 tokens. Refused requests are counted in
`sonic_enrollment_rejections_total` by reason.

To re-enroll after the certificate expired, without an ONIE reinstall, set
`spec.enrollment.reopenWindow` to a new value (for example a timestamp). This
opens a new window for the same generation and identity; the switch fetches a
new token and enrolls with its existing key.

Enrollment flags:

- `--enable-enrollment`: run the provisioning window controller and the
  enrollment endpoint. Requires `--ztp-mode=generated`.
- `--enrollment-namespace`: namespace of the join token Secrets (default
  `sonic-enrollment`). `kubectl apply -k config/enrollment` creates it and the
  manager's Role there.
- `--provisioning-window`: window length (default `30m`).
- `--enrollment-apiserver-url` (required): kube-apiserver `https` URL as
  switches reach it.
- `--enrollment-apiserver-ca-file`: CA bundle for that URL; defaults to the CA
  of the manager's own connection.
- `--enrollment-server-url`: provisioning server URL as switches reach it;
  defaults to the scheme and host of the ZTP request.
- `--switchlet-artifact-url`, `--switchlet-artifact-digest`,
  `--switchlet-artifact-signing-key-file`: the switchlet artifact written into
  the bootstrap. A digest (`sha256:<hex>`) is required when any of them is set.

The provisioning network is still trusted on first use: an attacker on it
during an open window can race the switch. Keep windows short, use
`approval: Manual` where the network is not trusted, and serve over HTTPS
where ONIE supports it. Generated mode and `injectControlKubeconfig` keep
working unchanged; a switch that also injects the control kubeconfig still
receives that credential.

## ONIE
- Files are served from the installer directory at HTTP root (`/`).
- This supports ONIE discovery workflows for delivering SONiC or other OS installers.
