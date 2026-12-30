# Install with Kustomize

The operator is installed from the kustomizations in this repository. There is
no Helm chart, and a release contains images and binaries but no install
manifest. This page installs the cluster side:
the manager, the CSR approver, their CRDs, RBAC and namespaces. The switches
install their side themselves at their first boot; see
[First switch](/installation/first-switch).

## The profile

`config/install/switchlet` installs everything with one command. Each switch
enrolls once, and its [switchlet](/usage/switchlet) then fetches its
configuration from kube-apiserver. The manager opens no connection to a switch.

| Part | What it is |
| --- | --- |
| `config/default` | The CRDs, the manager's ServiceAccount and RBAC, the Deployment `sonic-operator-controller-manager` in `sonic-operator-system`, its metrics Service (HTTPS, port 8443, token authentication) and the `ValidatingAdmissionPolicy` of `config/intent-products` |
| `config/switchconfig` | The namespace `sonic-switches`, and the Role with which the manager writes `SwitchConfig`s and per-switch Secrets there |
| `config/enrollment` | The namespace `sonic-enrollment` for the hashed join tokens |
| `config/switch-access` | The CSR approver, a Deployment of its own under its own ServiceAccount, and the RBAC and admission policies that confine a switch to its own objects |
| `components/provisioning-server` | The provisioning server over HTTPS on port 8082 (ZTP scripts, enrollment, ONIE installers), the `ClusterIP` Service `sonic-operator-provisioning` and an empty ONIE configuration |

It does not install `config/switchcommand-reboot`,
`config/switchcommand-release`, `config/switchcommand-claim` or `config/audit`; see
[SwitchCommand](/usage/switchcommand).

### Flags

| Flag | Why |
| --- | --- |
| `--leader-elect`, `--health-probe-bind-address=:8081`, `--metrics-bind-address=:8443` | One active manager, probes, metrics over HTTPS. |
| `--observe-only=false` | The provisioning server does not run with the default `true`. A switch is still changed only for objects in `managementPolicy: Manage`, and only within the write ceiling of its switchlet. |
| `--enable-switchconfig-compiler` | Compiles the objects of each switch into its `SwitchConfig`. |
| `--enable-enrollment` and the flags below | Opens provisioning windows, and issues join tokens in the ZTP script. |
| `--http-server-*`, `--ztp-mode`, `--onie-*` | The provisioning server. |

Left off on purpose:

| Flag | Why it is off |
| --- | --- |
| `--allow-switchlet-upgrades` | Lets a `SwitchArtifact` replace the switchlet of a switch. Whoever may create one then decides which program runs as root there. See [Switchlet upgrade](/site-artifacts#switchlet-upgrade). |
| `--allow-watchdog-upgrades` | Lets a `SwitchArtifact` replace the rollback watchdog, too. See [Watchdog upgrade](/site-artifacts#watchdog-upgrade). |
| `--switchlet-write-ceiling` | The default is `base,network`. Add `traffic-policy`, `redundancy` or `host` in your overlay before you install switches that need ACLs, QoS and buffers, MLAG and EVPN/VXLAN, or management and system settings, or `breakout` for [port breakouts on running switches](../usage/switchlet.md#port-breakouts). It is written at the installation of a switch. |
| `--switchlet-commands` | Installs switchlets that run the requests of their `SwitchCommand`, which `kubectl sonic show`, `diff`, `run`, `release`, `claim` and `reboot` need. Decide first [who may run commands](/usage/switchcommand#who-may-run-commands). |
| `--switchconfig-staged-rollout`, `--enable-intent-compiler` | [Fabric-wide rollout](/usage/staged-rollout) and the [tenant intent layer](/usage/intent). |

The manager requests `cpu: 100m` and `memory: 256Mi`, with a limit of
`memory: 1Gi`. These are not measured. The manager caches more than thirty
kinds cluster-wide, so memory grows with the number of objects. Check
`kubectl top pod -n sonic-operator-system` and adjust.

## Prerequisites

- Kubernetes 1.30 or later, and a cluster that meets the
  [cluster requirements](/usage/provisioning#cluster-requirements) of
  enrollment. Some managed control planes do not sign the client certificates;
  no switch can enroll there. Check it first with `kubectl sonic preflight`.
- `kubectl` with its built-in kustomize (kustomize v5; checked with kubectl
  1.34), and permission to create CRDs, ClusterRoles, namespaces and admission
  policies.
- One version for everything: the manifests, the manager image and the
  programs on the switches. Take a [release
  tag](https://github.com/kubermatic-labs/sonic-operator/releases) such as
  `v0.2.0-beta.2`, and read the documentation of that tag. All releases so far are
  pre-releases, for tests on bench switches. `main` can already contain breaking
  changes that no release has.
- The manager image
  `ghcr.io/kubermatic-labs/sonic-operator-controller-manager`. A release has the
  tag `<version>`, and its digest is in `images.txt` of the release. Every push to
  `main` that changes more than documentation publishes the tags `latest`, `main`
  and `sha-<short commit>`. The profile uses `latest`; pin a release or a `sha-`
  tag before you install. If your cluster cannot pull from there, build
  and push the image yourself: `make docker-build docker-push
  IMG=<registry>/sonic-operator:<tag>`.
- The switchlet and the rollback watchdog as files on an HTTP or HTTPS server
  that the switches reach while they run ZTP. They are the
  [release assets](/development/releasing) `host-artifact-switchlet-linux-amd64` and
  `host-artifact-watchdog-linux-amd64`; from a checkout, `make
  host-artifact-binaries` builds `switchlet` and `watchdog` in
  `bin/host-artifact-release`.
- The switches reach kube-apiserver and the provisioning server. The manager
  needs no route to the switches.

## The values of your site

```sh
kubectl create namespace sonic-operator-system --dry-run=client -o yaml | kubectl apply -f -
kubectl -n sonic-operator-system create configmap sonic-operator-switchlet-install \
  --from-literal=enrollment-apiserver-url=https://api.example.com:6443 \
  --from-literal=enrollment-server-url=https://provisioning.example.com:8082 \
  --from-literal=switchlet-artifact-url=https://files.example.com/host-artifact-switchlet-linux-amd64 \
  --from-literal=switchlet-artifact-digest=sha256:<hex> \
  --from-literal=watchdog-artifact-url=https://files.example.com/host-artifact-watchdog-linux-amd64 \
  --from-literal=watchdog-artifact-digest=sha256:<hex>
kubectl -n sonic-operator-system create secret tls sonic-operator-provisioning-tls \
  --cert=provisioning.crt --key=provisioning.key
```

| Key | Value |
| --- | --- |
| `enrollment-apiserver-url` | kube-apiserver as the switches reach it. Prefer a DNS name: the switches keep it for as long as they are installed. |
| `enrollment-server-url` | The provisioning server as the switches reach it. |
| `switchlet-artifact-url`, `switchlet-artifact-digest`, `watchdog-artifact-url`, `watchdog-artifact-digest` | The two programs that ZTP [installs](/usage/provisioning#installing-the-switchlet). The digests are in `SHA256SUMS` of the release. |

The certificate must be valid for the host in `enrollment-server-url`. If it comes
from a private CA, add the [component](#optional-components) `enrollment-ca`.

Expose the Service to the switches' network in an overlay of your own, outside
this repository or in a directory of your choice, and set the image there:

```yaml
# site/kustomization.yaml
resources:
- ../sonic-operator/config/install/switchlet
images:
- name: ghcr.io/kubermatic-labs/sonic-operator-controller-manager
  newTag: <version>   # or sha-<short commit>
patches:
- target:
    kind: Service
    name: sonic-operator-provisioning
  patch: |-
    - op: replace
      path: /spec/type
      value: LoadBalancer
```

A remote base works too, pinned to the same version:
`github.com/kubermatic-labs/sonic-operator//config/install/switchlet?ref=<version or commit>`.
DHCP, DNS and the file server are not part of the operator.

To serve SONiC installers, fill the ConfigMap `sonic-operator-provisioning-onie`
and mount the files at `/var/lib/sonic-operator/onie`; see
[Provisioning](/usage/provisioning).

## Install

```sh
kubectl apply --server-side -k site
```

### Verify

```sh
kubectl -n sonic-operator-system rollout status deploy/sonic-operator-controller-manager
kubectl -n sonic-operator-system rollout status deploy/sonic-operator-csr-approver
kubectl -n sonic-operator-system logs deploy/sonic-operator-controller-manager | grep -E 'starting (HTTP server|manager)'
kubectl get validatingadmissionpolicy
kubectl sonic preflight --switches 500 --enrollment-apiserver-url https://api.example.com:6443
```

If the manager's pod does not start, `kubectl -n sonic-operator-system describe
pod` names the missing Secret, ConfigMap or key.

Then install a switch: [First switch](/installation/first-switch), or [Install the
switchlet over SSH](/installation/existing-switch) if it runs SONiC already.

## Optional components

Add them under `components:` in your overlay, for example
`../sonic-operator/config/install/components/prometheus`.

| Component | Adds | Needs |
| --- | --- | --- |
| `prometheus` | `ServiceMonitor` for the metrics Service | The Prometheus Operator CRDs. Bind the ClusterRole `sonic-operator-metrics-reader` to Prometheus's ServiceAccount: the endpoint checks the scraper's token. The manager's metrics certificate is self-signed by controller-runtime, so the scrape does not verify it. |
| `enrollment-ca` | `--enrollment-server-ca-file`, so that the switches trust the provisioning server's [private CA](/usage/provisioning#private-ca-for-the-provisioning-server) | The ConfigMap `sonic-operator-enrollment-ca` with the PEM bundle in the key `ca.crt`: `kubectl -n sonic-operator-system create configmap sonic-operator-enrollment-ca --from-file=ca.crt`. Restart the manager after you change it. |
| `network-policy` | `NetworkPolicy` that admits only namespaces labelled `metrics: enabled` to port 8443 of the manager, and denies all other ingress to it | A CNI that enforces NetworkPolicy, and the rule below. Egress is not restricted. |

With `network-policy`, admit the switches to the provisioning server:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: sonic-operator-allow-provisioning
  namespace: sonic-operator-system
spec:
  podSelector:
    matchLabels:
      control-plane: controller-manager
      app.kubernetes.io/name: sonic-operator
  policyTypes: [Ingress]
  ingress:
  - from:
    - ipBlock:
        cidr: 192.0.2.0/24   # the switches' management network
    ports:
    - port: 8082
      protocol: TCP
```

## Upgrade

1. Read the notes of the new
   [release](https://github.com/kubermatic-labs/sonic-operator/releases).
2. Set the new version of the manifests and the image tag in your overlay, and
   the URLs and digests of the new switchlet and watchdog in the ConfigMap
   `sonic-operator-switchlet-install`.
   They are for switches that run ZTP from now on. Restart the manager if only
   the ConfigMap changed.
3. Apply the overlay again. This updates the CRDs, RBAC, the manager and the CSR
   approver together. With leader election only one manager acts at a time.
4. Check that `kubectl sonic status` shows every switch connected, and the
   manager's log for errors.
5. Upgrade the switchlets that already run: see
   [Switchlet upgrade](/site-artifacts#switchlet-upgrade). Switches that
   v0.2.0-beta.1 or earlier installed cannot be upgraded this way, nor by only
   running ZTP again. Migrate or reinstall them, see [Upgrading a
   switch with the old agent](/usage/provisioning#upgrading-a-switch-with-the-old-agent).

Switches keep their configuration while the manager is away, and a generation in
flight does not need it.

### Removed fields and flags

Take these out of your manifests and overlays before you apply a new version:

- `spec.configDelivery`, `spec.management.port` and `spec.management.credentials`
  of a `Switch`. `kubectl apply` rejects a manifest with an unknown field. The
  API server drops the fields from stored objects by itself, and a switch needs
  no change for this.
- The manager flags `--enable-switchlet-delivery`, `--deliver-switchconfig`,
  `--switchconfig-ownership`, `--switchconfig-recovery-on-switch` and
  `--allow-*` other than `--allow-switchlet-upgrades` and
  `--allow-watchdog-upgrades`. The manager does not start with a flag it does not know. What the switchlet may write is set with
  `--switchlet-write-ceiling`.

### The removed kind SwitchCredentials

`SwitchCredentials` is gone; nothing ever read its objects. Remove them from your
manifests. `kubectl apply` does not delete the old CRD, and its objects can hold
passwords. Look at what is there, then delete the CRD, which deletes the objects
too:

```sh
kubectl get switchcredentials
kubectl delete crd switchcredentials.sonic.k8c.io
```

## Uninstall

Uninstalling the cluster side changes no switch. Each keeps its last applied
configuration.

1. While the manager still runs, delete the operator's objects, so that it
   removes its finalizers. Delete the `Switch` objects first: it revokes the
   access of the switchlets, which would otherwise remove the configuration of
   the objects you delete next.

   ```sh
   kubectl delete switches --all --wait=true
   for r in $(kubectl api-resources --api-group=sonic.k8c.io -o name); do
     kubectl delete "$r" --all --all-namespaces --wait=true
   done
   ```

2. Delete the installation: `kubectl delete -k site --ignore-not-found`. This
   removes the CRDs, the namespaces `sonic-operator-system`, `sonic-switches` and
   `sonic-enrollment`, and the cluster-wide RBAC and admission policies.
3. On the switches, stop `sonic-operator-switchlet.service` if you no longer need
   it. Keep the journal directories under `/host` until you are sure: they
   record what the operator wrote.

If step 2 runs first, objects with a finalizer keep their CRD in deletion
until the finalizer is removed by hand.
