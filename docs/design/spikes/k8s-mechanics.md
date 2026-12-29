# Spike: Kubernetes mechanics the switchlet relies on

Issues: #52 (Q1 to Q6) and #274 (Q7 and Q8). Design under test: [target-architecture-revised.md](../target-architecture-revised.md), sections "The switchlet", "Config delivery" and "Enrollment and switch identity".

Every answer below comes from an experiment on a local kind cluster. The scripts are in `hack/spikes/k8s-mechanics/` and can be rerun with `hack/spikes/k8s-mechanics/run-all.sh`; Q7 and Q8 have clusters of their own, see the README there. The output of Q1 to Q6 was recorded before the API group became `sonic.k8c.io`. Output below is trimmed; `…` marks cuts.

**Test environment of Q1 to Q6:** kind v0.30.0, single control-plane node, Kubernetes v1.34.0 (kubeadm defaults), kubectl v1.34.10, curl 8.18 (HTTP/2). Switch identities are client certificates with subject `CN=switch:<name>:1, O=sonic-operator:switches`, issued through the real `kubernetes.io/kube-apiserver-client` signer. The per-switch Role is the one from the design's RBAC table, plus `list`/`watch` on the Lease so that question could be answered too.

## Summary

| # | Question | Answer | Design |
| --- | --- | --- | --- |
| 1 | `resourceNames` + `metadata.name` field selector for `list`/`watch` | Works for a CR, a Secret and a Lease. Any other selector is denied. `create` cannot be scoped by name | Confirms; one gap (who creates the objects) |
| 2 | SA-created `kube-apiserver-client` CSRs, `expirationSeconds` | Signed; 30 days honoured exactly. Capped silently at the signer's maximum (1 year by default); minimum 600 s. The approver can get any identity signed except `system:masters`, including kubelet identities | Confirms, with a stronger approver requirement |
| 3 | Renewal with the current cert; requester/subject check | Works. `spec.username`/`spec.groups` are set by the API server and cannot be forged. But the switch cannot read its CSR back with `create` alone | Confirms the check; **gap**: CSR read permission |
| 4 | Watch after RoleBinding deletion | **Not cut.** New requests fail at once; open watches keep delivering, for 30 to 60 min by default and indefinitely if the client asks for a long `timeoutSeconds` | **Contradicts** "takes effect immediately" |
| 5 | What `system:authenticated` alone can do | Discovery, OpenAPI, version and health endpoints, self-reviews. Nothing else on kind | Confirms for kind; other clusters may bind more |
| 6 | APF flow schema for `sonic-operator:switches` | Matches certificate groups, rejects a flooding switch with 429, other switches and other clients unaffected, revoked switches still covered, watches hold no seats | Confirms |
| 7 | Seats for 500 switches | `switches / 5 × request time in seconds`. The shipped 24 seats were enough up to 208 ms per request, also after an outage | Confirms the shipped value |
| 8 | RBAC change across several kube-apiservers | At most 60 ms for a revocation with three replicas. **No limit** at a replica that is cut off from etcd | Confirms, while every replica is ready |

## Q1: `resourceNames` with `list` and `watch` via a `metadata.name` field selector

**Answer: yes, for all three kinds.** With a Role whose rules carry `resourceNames: [sw1]`, `list` and `watch` are allowed when the request has the field selector `metadata.name=sw1`, and denied otherwise. That includes no selector, a label selector, `metadata.name!=…` and `metadata.name=sw2`. A selector that adds `metadata.namespace=…` to the name is still allowed. The streaming list newer client-go informers use (`watch=1&sendInitialEvents=true`) is authorized the same way. `kubectl get <kind> sw1 --watch` and `kubectl get <kind> --field-selector metadata.name=sw1` work, so client-go issues requests of this shape.

Evidence (`01-rbac-resourcenames.sh`, identity `switch:sw1:1`; the same matrix for `switchconfigs`, `secrets` and `leases`):

```text
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1                       HTTP 200
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=2   HTTP 200 {"type":"ADDED",…
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1&watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan…  HTTP 200
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1,metadata.namespace%3Dsonic-switches   HTTP 200
GET …/switchconfigs                                       HTTP 403 … cannot list resource "switchconfigs" …
GET …/switchconfigs?labelSelector=switch%3Dsw1            HTTP 403
GET …/switchconfigs?fieldSelector=metadata.name%21%3Dsw2  HTTP 403
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw2     HTTP 403 … "sw2" is forbidden … cannot list …
GET …/switchconfigs?watch=1&timeoutSeconds=2              HTTP 403 … cannot watch …
(identical results for /api/v1/namespaces/sonic-switches/secrets and …/coordination.k8s.io/v1/…/leases)
```

Writes:

```text
$ kubectl patch switchconfig sw1 --subresource=status …        switchconfig…/sw1 patched
$ kubectl patch switchconfig sw2 --subresource=status …        Forbidden … cannot get resource "switchconfigs/status"
$ kubectl patch switchconfig sw1 --type=merge -p '{"spec":…}'  Forbidden … cannot patch resource "switchconfigs"
$ kubectl replace -f lease-sw1.json   (GET + PUT, as client-go renews)   lease…/sw1 replaced
$ kubectl patch lease sw1 …          Forbidden … cannot patch resource "leases"
```

`create` cannot be scoped by name. With a Role granting `create` on `leases` with `resourceNames: [sw1]`:

```text
$ kubectl auth can-i create leases/sw1 -n sonic-switches
yes
$ kubectl create -f lease-sw1.yaml
Error from server (Forbidden): … cannot create resource "leases" in API group "coordination.k8s.io" …
```

`auth can-i` says yes, but a real create is denied, because the name is not part of the request attributes at authorization time.

**Against the design:** confirms "every rule is restricted with `resourceNames`; the switchlet lists and watches with a `metadata.name` field selector". Two details the design should state:

- The manager must create all four per-switch objects (`SwitchConfig`, Secret, Lease, `SwitchCommand`) before it writes the RoleBinding. The switchlet can never create them. This matters for the Lease, which the table lists as `get, update` without saying who creates it.
- The Lease grant `get, update` is right for client-go's lease renewal, which uses update. `patch` is not covered.

## Q2: ServiceAccount-created `kube-apiserver-client` CSRs and `expirationSeconds`

**Answer: yes.** A CSR created by a ServiceAccount (the provisioning server's role) and approved by a second ServiceAccount (the approver's role) is signed by kube-controller-manager. A 30-day `expirationSeconds` is honoured exactly. The limits:

- The signer's `--cluster-signing-duration` caps the lifetime silently. Kubeadm and kind leave it at the 1-year default. A 2-year request got 365 days, and `spec.expirationSeconds` still shows the requested value.
- Values under 600 s are rejected at creation.
- `notBefore` is backdated by 5 minutes. For the 30-day certificate, `notAfter - notBefore` is exactly 30 days, so the certificate is valid for 30 days minus 5 minutes from issuance. For a 1-hour certificate `notAfter` was issuance + 1 h (lifetime 3900 s). The switchlet should compute its renewal point from `notBefore`/`notAfter`, not from the time it asked.

Evidence (`02-csr-signing.sh`):

```text
$ kube-controller-manager flags
--cluster-signing-cert-file=/etc/kubernetes/pki/ca.crt
--cluster-signing-key-file=/etc/kubernetes/pki/ca.key
# requested at Dec 10 22:37:45 2026 GMT
$ kubectl get csr enroll-sw1 (as provisioner)
requester=system:serviceaccount:sonic-operator-system:provisioner groups=["system:serviceaccounts",…,"system:authenticated"] expirationSeconds=2592000
$ kubectl certificate approve enroll-sw1 (as approver)       approved
subject=O=sonic-operator:switches, CN=switch:sw1:1
notBefore=Dec 10 22:32:46 2026 GMT
notAfter=Jan  9 22:32:46 2027 GMT
lifetime_seconds=2592000 (requested 2592000)
$ kubectl auth whoami (with the issued cert)
Username  switch:sw1:1
Groups    [sonic-operator:switches system:authenticated]

lifetime_seconds=31536000 (requested 63072000)
The CertificateSigningRequest "enroll-short" is invalid: spec.expirationSeconds: Invalid value: 300: may not specify a duration less than 600 seconds (10 minutes)
```

What the approver needs, and what it can do:

```text
# approver role: get/list/watch CSRs, update certificatesigningrequests/approval,
#                approve on signers, resourceNames [kubernetes.io/kube-apiserver-client]
# without the signers rule:
Error from server (Forbidden): … user not permitted to approve requests with signerName "kubernetes.io/kube-apiserver-client"

# subject O=system:masters:
Error from server (Forbidden): … use of kubernetes.io/kube-apiserver-client signer with system:masters group is not allowed

# subject CN=system:node:switchlet-spike-control-plane, O=system:nodes, created by the provisioner SA, approved by the approver SA:
subject=O=system:nodes, CN=system:node:switchlet-spike-control-plane
$ kubectl auth whoami (with that cert)
Username  system:node:switchlet-spike-control-plane
Groups    [system:nodes system:authenticated]
$ kubectl get nodes
… node 'switchlet-spike-control-plane' cannot read all nodes, only its own Node object
```

The last result means the node authorizer treats the certificate as that kubelet.

**Against the design:** confirms "the cluster must sign `kubernetes.io/kube-apiserver-client` CSRs with a configurable lifetime". "Configurable" means up to the signer's `--cluster-signing-duration`. The spike also shows that the approver plus anything that can create CSRs can mint any identity except `system:masters`, including kubelets and any user or group that has RBAC bindings in the cluster. The design must treat the approver's checks as a security boundary (see proposed changes).

## Q3: renewal with the current certificate, and the approver's check

**Answer: yes, and the check is reliable.** A switch with the design's group-wide `create` on `certificatesigningrequests` can submit a renewal CSR with its current certificate. The API server overwrites `spec.username`, `spec.groups`, `spec.uid` and `spec.extra` with the authenticated identity, whatever the client sends. `spec.extra` also carries the SHA-256 fingerprint of the certificate that made the request. The approver can therefore compare the requester with the subject of the PKCS#10 request.

Evidence (`03-csr-renewal.sh`):

```text
$ kubectl create -f renew-sw1.yaml  (as switch:sw1:1, CN=switch:sw1:1)    created
spec.username=switch:sw1:1 spec.groups=["sonic-operator:switches","system:authenticated"]
subject=CN=switch:sw1:1, O=sonic-operator:switches

# submitted with spec.username "switch:sw2:1", spec.uid "forged-uid", spec.extra {forged: [yes]} and CN=switch:sw2:1
spec.username=switch:sw1:1 spec.groups=["sonic-operator:switches","system:authenticated"]
uid= extra={"authentication.kubernetes.io/credential-id":["X509SHA256=4a791f…"]}
subject=CN=switch:sw2:1, O=sonic-operator:switches

# approver check: spec.username == CN, CN starts with switch:, O is exactly sonic-operator:switches
renew-sw1:             requester switch:sw1:1 == CN switch:sw1:1, groups [O=sonic-operator:switches] -> approve
renew-sw1-forged:      requester switch:sw1:1, CN switch:sw2:1, groups [O=sonic-operator:switches] -> deny
renew-sw1-extra-group: requester switch:sw1:1, CN switch:sw1:1, groups [O=sonic-operator:admins O=sonic-operator:switches] -> deny

$ kubectl auth whoami (renewed cert)   Username switch:sw1:1
$ kubectl get switchconfig sw1 (renewed cert)   sw1  2m43s
$ kubectl get switchconfig sw1 (old cert)       sw1  2m43s     # the old certificate keeps working until it expires
```

**Gap: the switch cannot collect its certificate.** `create` alone does not let the creator read the CSR back:

```text
$ kubectl get csr renew-sw1  (as switch:sw1:1)
Error from server (Forbidden): … cannot get resource "certificatesigningrequests" … at the cluster scope
```

With a per-switch ClusterRole granting `get, list, watch, delete` on `certificatesigningrequests` with `resourceNames: [renew-sw1]`, the switch can get and field-selector-watch its own CSR and nothing else:

```text
$ kubectl get csr renew-sw1    renew-sw1 … switch:sw1:1  30d  Pending
$ kubectl get csr enroll-sw1   Forbidden
GET /apis/certificates.k8s.io/v1/certificatesigningrequests?fieldSelector=metadata.name%3Drenew-sw1&watch=1  HTTP 200
```

Because CSRs are cluster-scoped, this is a ClusterRole and ClusterRoleBinding per switch, not part of the namespaced Role. It also needs a fixed, predictable CSR name per switch. Kubelets solve this with cluster-wide `get/list/watch` on all CSRs. Here that would show every switch every other switch's CSR. Certificates are not secret, but there is no need to expose them.

**Revoked switches can still create CSRs.** With the RoleBinding deleted, the group-wide grant remains:

```text
$ kubectl get switchconfig sw1   Forbidden
$ kubectl create -f renew-sw1-revoked.yaml   certificatesigningrequest…/renew-sw1-revoked created
```

The design's rule that "the approver approves a renewal only if … its RoleBinding still exists" is therefore required, not optional. A switch can also create a CSR under another switch's fixed renewal name to block it. The approver denies it (requester mismatch), and it should delete denied CSRs at once so the name is freed.

## Q4: how quickly is an open watch cut off after the RoleBinding is deleted?

**Answer: it is not cut off.** Authorization runs once, when the watch starts. After the RoleBinding is deleted, every new request from the switch is denied immediately. Watches that are already open keep delivering every change to the switch's objects until the watch ends for another reason. A watch ends when:

- the server's timeout expires. Without `timeoutSeconds`, kube-apiserver picks a random value between `--min-request-timeout` and twice that: 30 to 60 minutes with the default of 1800 s;
- the client's own `timeoutSeconds` expires. The server honours the value even when it is far above `--min-request-timeout`, so a compromised switch can keep a watch for as long as it likes;
- the connection breaks, or kube-apiserver restarts.

Evidence, part A, default flags (`04-watch-revocation.sh`). Watches on `switchconfigs` and `secrets` with `fieldSelector=metadata.name=sw1`; the RoleBinding is deleted at t=0, and both objects are changed after that:

```text
$ kubectl delete rolebinding switch-sw1        deleted
GET …/switchconfigs/sw1                                      HTTP 403
GET …/secrets/sw1                                            HTTP 403
GET …/secrets?fieldSelector=metadata.name%3Dsw1&watch=1…     HTTP 403
$ kubectl patch switchconfig sw1 --subresource=status …      Forbidden

t+3s:   watches open/open; SwitchConfig watch saw after-revoke-1: yes; Secret watch saw after-revoke-1: yes
t+15s:  watches open/open; … yes … yes
t+90s:  watches open/open; … yes … yes
t+214s: watches open/open; … yes … yes
t+276s: watches open/open; SwitchConfig watch saw after-revoke-7: yes; Secret watch saw after-revoke-7: yes

# delete the Secret and create it again under the same name with new content (what reprovisioning with fixed names does)
Secret watch saw generation-2-secret: yes
event types: ADDED MODIFIED ×8 DELETED ADDED
# create the new Secret under a different name (sw1-g2) instead
Secret watch saw generation-2-renamed: no
```

Part B: kube-apiserver restarted with `--min-request-timeout=60`, so the server bound can be measured. The watch is opened without `timeoutSeconds`, then the RoleBinding is deleted:

```text
watch closed by server after 106s   (curl exit: HTTP 200)
watch closed by server after 121s   (polled every 5 s)
watch closed by server after 69s
watch closed by server after 84s
reconnect: GET …?fieldSelector=metadata.name%3Dsw1&watch=1   HTTP 403
```

The same watch with a client-chosen `timeoutSeconds=86400`:

```text
after 242s the watch is open (server min-request-timeout=60); last event received: "hostname":"long-1796943774", 5 s ago
```

A second full run (`run-all.sh` on a fresh cluster) reproduced part A exactly. Part B gave 111 s, 74 s and 85 s for the server-bounded watches, and the client-bounded watch was still open and receiving events after 304 s.

Restarting kube-apiserver closes all watches. On the single-node kind control plane it also cost kube-controller-manager and kube-scheduler their leader election: both went into CrashLoopBackOff for several minutes. It is not a revocation tool.

**Against the design: contradicts.** "Deleting the switch's RoleBinding takes effect immediately" and "Credential revocation: Delete the RoleBinding: immediate" hold for writes (status, Lease, command results) and for any new connection. They do not hold for reads on watches that are already open. A revoked or compromised switch keeps receiving every change to its `SwitchConfig`, Secret and `SwitchCommand`, including a new generation written under the same names. The window is up to 60 minutes by default, and unbounded if the switch is malicious.

What we need to do (see proposed changes):

1. Do not reuse object names across provisioning generations. If the per-switch objects carry the generation in their name (for example `<switch>-g<provisioningGeneration>`), revocation deletes the old objects. The old watch then sees one `DELETED` event and never sees the next generation's content (shown above). The certificate identity already contains the generation, so the Role's `resourceNames` change with it anyway.
2. On revocation, rotate every secret value that was in the switch's Secret. It was readable until the revocation and may still be cached on the device.
3. Bound connection lifetime on the switch-facing API endpoint, independently of the client. The design already has a separate load-balancer address for the management network. Give it a maximum connection or stream age (for example 10 to 15 minutes, well above the switchlet's normal re-watch interval), so that even a malicious client's watch ends. This spike did not test this; it depends on the load balancer.
4. Do not rely on `--min-request-timeout`. It only bounds clients that do not set `timeoutSeconds`.

## Q5: what can a client in no group but `system:authenticated` do?

**Answer (kind / kubeadm v1.34 defaults):** only discovery, OpenAPI, version, health and self-reviews. The only bindings for `system:authenticated` are the three default ones:

```text
ClusterRoleBinding system:basic-user        -> ClusterRole/system:basic-user        (system:authenticated)
ClusterRoleBinding system:discovery         -> ClusterRole/system:discovery         (system:authenticated)
ClusterRoleBinding system:public-info-viewer -> ClusterRole/system:public-info-viewer (system:authenticated, system:unauthenticated)
RoleBinding kube-public/kubeadm:bootstrap-signer-clusterinfo -> Role/… (system:anonymous)

system:basic-user:   create selfsubjectaccessreviews, selfsubjectrulesreviews, selfsubjectreviews
system:discovery:    get /api /api/* /apis /apis/* /healthz /livez /openapi /openapi/* /readyz /version
```

Probes as `CN=lone-client` (no O):

```text
200: /version /healthz /livez /readyz /api /apis /openapi/v2 /openapi/v3, /apis/sonic.networking.metal.ironcore.dev/v1alpha1
403: /.well-known/openid-configuration /openid/v1/jwks /metrics /api/v1/namespaces /api/v1/nodes
     default/configmaps/kube-root-ca.crt  kube-public/configmaps/cluster-info  certificatesigningrequests  switchconfigs/sw1
/openapi/v3 lists 42 group-version paths, including the CRD schemas.
```

So an authenticated client learns the server version and every API group, CRD and schema in the cluster, and nothing about objects.

A revoked switch (still in group `sonic-operator:switches`) has the same rights plus `create` on `certificatesigningrequests`:

```text
$ kubectl auth can-i --list -n sonic-switches   (as revoked switch:sw7:1)
selfsubjectreviews…, selfsubjectaccessreviews…, selfsubjectrulesreviews…  [create]
certificatesigningrequests.certificates.k8s.io                            [create]
[/api/*] [/apis/*] [/healthz] [/livez] [/openapi/*] [/readyz] [/version]  [get]
```

**Against the design:** confirms "plus what any authenticated client may do (discovery, self-review)" for kind. It slightly understates what a revoked switch keeps: CSR creation and membership in the switch flow schema. Both are harmless if the approver checks the RoleBinding.

**What kind cannot tell us:** the answer depends on the cluster's own bindings. K8s clusters can get extra RBAC from addons and from whatever operators the user installs. Some managed distributions bind `system:service-account-issuer-discovery` or other roles to `system:authenticated`. The `authn_bindings` query in `05-authenticated-baseline.sh` lists every such binding.

## Q6: does an APF flow schema for `sonic-operator:switches` limit those clients?

**Answer: yes.** A FlowSchema with subject `Group sonic-operator:switches` matches the `O=` group of the client certificates. It also matches revoked switches, whose requests all end in 403: APF runs before authorization. With its own PriorityLevelConfiguration (`nominalConcurrencyShares: 2`, no lending or borrowing, `Queue` with `ByUser`), one flooding switch is cut to its share and receives 429s. Another switch and a non-switch client running at the same time see no errors. Open watches hold no seats.

Evidence (`06-apf-flowschema.sh`; sw1 sends 3000 GETs with 300 in flight over one HTTP/2 connection; sw2 and lone-client each send 200 GETs with 20 in flight at the same time):

```text
# baseline, no switch flow schema: switches fall into global-default
x-kubernetes-pf-flowschema-uid: a1490702…  (global-default)
sw1 (flooding switch):  3000 CODE 200
sw2 (other switch):      200 CODE 200
lone-client:             200 CODE 200
apiserver_flowcontrol_current_limit_seats{priority_level="global-default"} 172

# FlowSchema sonic-operator-switches, matchingPrecedence 500, ByUser; PL nominalConcurrencyShares 2, Queue 64/4/10
pf_headers sw1:      HTTP/2 200  x-kubernetes-pf-flowschema-uid: 4b3b8fb8… (sonic-operator-switches)
pf_headers revoked:  HTTP/2 403  x-kubernetes-pf-flowschema-uid: 4b3b8fb8… (sonic-operator-switches)
pf_headers lone:     HTTP/2 403  x-kubernetes-pf-flowschema-uid: a1490702… (global-default)
apiserver_flowcontrol_nominal_limit_seats{priority_level="sonic-operator-switches"} 5

sw1 (flooding switch):   817 CODE 200   2183 CODE 429
sw2 (other switch):      200 CODE 200
lone-client:             200 CODE 200
apiserver_flowcontrol_rejected_requests_total{flow_schema="sonic-operator-switches",…,reason="queue-full"} 2183

revoked:  2320 CODE 403   680 CODE 429
# a second full run gave 944/2056 for sw1 and 2366/634 for revoked; sw2 and lone-client again saw no errors

50 open watches from sw1; sw2 meanwhile: 200 CODE 200
apiserver_flowcontrol_current_executing_seats{…priority_level="sonic-operator-switches"} 0
```

Without the flow schema, a single switch can borrow up to 172 seats of `global-default` and compete with every other non-system client.

**Against the design:** confirms "an API Priority and Fairness flow schema for the switch group caps what all switches together can consume". Details the design should fix:

- Use `distinguisherMethod: ByUser` and `limitResponse: Queue`, so that one switch cannot starve the other switches inside the switch priority level. Each switch has its own user name, so shuffle-sharding works per switch.
- `matchingPrecedence` must be below `global-default` (9900) and below `service-accounts` (9000). The spike used 500.
- Set `lendablePercent: 0` and `borrowingLimitPercent: 0`, otherwise the level borrows from others under load and the cap is not a cap.
- Seats are per kube-apiserver replica and are a share of that replica's `--max-requests-inflight` + `--max-mutating-requests-inflight`. NCS 2 gave 5 seats on kind (600 total). On a K8s cluster with several replicas the absolute numbers differ. Size the level against 500 switches renewing Leases and re-listing after an outage, not against kind.

## Q7: how large must the switch priority level be for 500 switches?

**Answer:** at least `switches / 5 × average request time in seconds` seats on each kube-apiserver. A switch sends two requests every 10 seconds, and each holds one seat for as long as it takes. Reconnecting after an outage did not need more seats than that. The shipped `nominalConcurrencyShares: 10` gives 24 seats with the default inflight limits. That was enough for 500 switches in every case we ran with it, up to 208 ms per request.

**Setup** (`07-apf-scale.sh`, December 28, 2026):

- 500 real switchlets (the code of `internal/switchlet`) in one process, each with its own client certificate, connection, Lease and three watches (`SwitchConfig`, `SwitchCommand`, `SwitchArtifact`). Only the switch behind them is a stub. The `Role` and `ClusterRole` pairs per switch, the CRDs, the admission policies, the flow schema and the priority level are those of the product.
- One kube-apiserver v1.34.0 with kubeadm defaults (600 inflight requests in total) on kind v0.30.0, etcd 3.6.4 on ext4.
- One laptop (Intel i5-1235U, 10 cores of two kinds, 30 GiB, Linux 7.0) for everything: the node was limited to CPUs 0-5, the switchlets to 6-8. Host load average between 1.4 and 7.2.
- Request time was a setting: `tc netem` delayed the packets from kube-apiserver to etcd by 0, 100 or 200 ms. Every Lease GET and PUT took one such delay.
- "Lapsed" counts the switches that the manager would report as `LeaseExpired`: no change of the Lease for 40 s, seen by an observer on its own clock. The manager itself did not run.
- Every row is one run. Nothing was repeated.

**Steady state,** 75 s per row after 45 s of settling. "Needed" is 100 requests per second times the measured request time.

| Request time | Shares | Seats | Seats needed | Requests/s served | Mean wait in the queue | 429s | Time between renewals, median / max | Lapsed |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 6.6 ms | 10 | 24 | 0.7 | 100 | 0.1 ms | 0 | 10.0 / 10.1 s | 0 |
| 5.8 ms | 1 | 3 | 0.6 | 102 | 0.4 ms | 0 | 10.0 / 10.1 s | 0 |
| 107 ms | 10 | 24 | 10.7 | 104 | 0.4 ms | 0 | 10.2 / 10.4 s | 0 |
| 106 ms | 4 | 10 | 10.6 | 98 | 0.23 s | 0 | 10.6 / 11.8 s | 0 |
| 106 ms | 2 | 5 | 10.6 | 48 | 6.6 s | 125 | 20.9 / 27.1 s | 0 |
| 106 ms | 1 | 3 | 10.6 | 31 | 11.0 s | 126 | 31.9 / 72.7 s | 54 |
| 208 ms | 10 | 24 | 20.8 | 100 | 8.5 ms | 0 | 10.4 / 10.7 s | 0 |
| 206 ms | 5 | 12 | 20.6 | 61 | 3.4 s | 0 | 17.4 / 23.1 s | 0 |
| 207 ms | 2 | 5 | 20.7 | 27 | 10.0 s | 362 | 28.8 / 72.4 s | 145 |
| 207 ms | 1 | 3 | 20.7 | 17 | 12.9 s | 1220 | 32.6 / 72.2 s | 330 |

In the rows with lapsed switches the time between renewals is understated: it has only pairs of renewals within the 75 s. Switches that did not renew at all in that time count as lapsed.

What follows from the mechanism, and holds on other clusters:

- One switch costs 0.2 requests per second. Every request was one seat wide, and an open watch holds no seat.
- Undersizing degrades in steps. Requests queue once the seats needed reach the seats there are. The switchlet then renews more slowly by itself, because it waits 10 s after each renewal. 429s came at about twice too few seats, when requests waited more than 15 s in the queue (`time-out`; the queue was never full). Switches lapsed at 3.5 times too few seats, not yet at 2.1 times.
- `seats = ceil(inflight limit × shares / (245 + shares))`, where 245 is the sum of the shares of the default levels. Another level added to the cluster makes the result smaller.

What is only this machine: the 6 ms per request without an added delay, and 0.7 cores of kube-apiserver CPU for 500 idle switches.

**Reconnecting,** 24 seats. Outages lasted 60 s or more, so every switch lapsed in the first three rows.

| Event | Request time | Peak queue | Longest waits | 429s from the level | Lease renewed again, median / max | All watches open again |
| --- | --- | --- | --- | --- | --- | --- |
| kube-apiserver killed, back after 63 s | 8 ms | 29 | under 0.2 s | 0 | 7.4 / 10.0 s | after 107 s |
| kube-apiserver killed, back after 84 s | 107 ms | 105 | 2 to 5 s | 0 | 6.5 / 10.3 s | after 83 s |
| Packets from the switches dropped for 60 s | 10 ms | 8 | under 0.5 s | 816, see below | 51 / 65 s | they were never closed |
| All 500 switchlets restarted in the same instant | 9 ms | 1511 | 2 to 5 s | 0 | 4.0 / 4.6 s | 5 s |
| The same | 108 ms | 1938 | over 10 s (169 requests) | 0 | 12.9 / 15.7 s | 15 s |

- kube-apiserver being away is not a thundering herd: each switchlet tries its Lease every 10 s at its own phase, so all of them are back within about 10 s. The informers back off up to 30 to 60 s, so **a new configuration can reach a switch more than a minute after its Lease is renewed again**, although it shows as connected.
- Only the simultaneous restart filled the queue. It drained without a 429, and no Lease lapsed. The heartbeat has no jitter, so switches that started together keep sending their renewals in the same two seconds of every 10.
- After silently dropped packets, seats were not the limit. The switchlets kept their old connections (none was dialled again), and TCP resends at growing intervals, so recovery took about as long as the outage. client-go's own transports check idle HTTP/2 connections with pings; the switchlet's transport did not when this was measured and does since [#338](https://github.com/kubermatic-labs/sonic-operator/pull/338). The 816 rejections are requests that the clients had already given up when they arrived; this reading is inferred from their short waits, not traced.
- TLS handshakes and authentication run before APF. No priority level limits their CPU cost.

**Not measured:**

- A configuration change for all 500 switches at once. The first start comes closest (each switch also read its Secret, confirmed a generation over new connections and reported status, spread over 10 s): 24 seats were busy for about 10 s, with 70 requests queued at most and no 429.
- Several kube-apiservers. Seats count per replica, and after a failure one replica can get every switch, so each needs the seats for all of them.
- kube-apiserver short of CPU, memory or disk throughput. An added delay makes requests slow without making them expensive.
- More than 500 switches. The formula is linear in the number of switches; the CPU cost may not be, because the RBAC authorizer walks the bindings for every request.
- An outage with fewer than 24 seats: that run was stopped before it finished.

## Q8: how long does an RBAC change take to reach every kube-apiserver?

**Answer:** milliseconds while every kube-apiserver follows etcd, and there is no upper bound while one does not. In 100 rounds on a cluster with three kube-apiservers, all of them denied the switch at most 38 ms after the RoleBinding's deletion was answered, and at most 60 ms while about 550 other RoleBindings per second were written. A kube-apiserver cut off from etcd went on allowing the revoked switch for as long as it was cut off.

**Setup** (`08-rbac-propagation.sh`, December 29, 2026): kind with three control-plane nodes, Kubernetes v1.34.0, each kube-apiserver with its own etcd member, on the machine of Q7. One switch identity asked for its Lease at every kube-apiserver all the time, at the address of the node and not through the load balancer. The RoleBinding was created and deleted through each kube-apiserver in turn. The host load average rose from 3 to 15 during the run.

Time from the response to the write until a replica gave its first answer under the new rule, in ms. There are 100 values for the replica that took the write and 200 for the two others:

| Change | Other writes | Replica | Median | 99 % | Max |
| --- | --- | --- | --- | --- | --- |
| Grant | none | writing | 2.6 | 14.1 | 14.1 |
| Grant | none | others | 2.8 | 12.4 | 14.4 |
| Revoke | none | writing | 1.3 | 36.1 | 36.1 |
| Revoke | none | others | 1.4 | 16.9 | 37.9 |
| Grant | 555/s | writing | 25.2 | 48.0 | 48.0 |
| Grant | 555/s | others | 26.2 | 58.1 | 242.6 |
| Revoke | 555/s | writing | 11.9 | 59.7 | 59.7 |
| Revoke | 555/s | others | 15.1 | 59.8 | 60.4 |

- These are upper limits: they include the time of the request that brought the answer. The last request that a replica still allowed was sent at most 18 ms after the response to the deletion with other writes, and before that response without them.
- The replica that took the write is not ahead of the others. Each one learns of the change from its own watch on etcd.
- No replica went back to the old answer after its first new one.

**With one replica cut off.** The etcd member of the third node was frozen for 20 s (`SIGSTOP`) before the RoleBinding was deleted through the first node, in three rounds:

| | Result |
| --- | --- |
| The two other kube-apiservers | denied within 4.2 ms |
| Reads from the cache at the third (`resourceVersion=0`) | **allowed** in every one of 29 tries per round, until etcd ran again |
| Normal reads and `/readyz` at the third | no answer within 0.5 s |
| After etcd ran again | first denial after 71 to 150 ms |

The authorizer decides from its own copy of the RBAC objects, so it keeps allowing a revoked switch while that copy is stale. What such a switch still gets is limited to what kube-apiserver serves from its cache, and that is old as well. A load balancer that checks `/readyz` sends no new connections there, but does not have to close open ones.

**Against the design:** confirms that revocation reaches all replicas at once for practical purposes. The open watches of Q4 stay the far larger window. A revocation is complete only when every kube-apiserver is ready.

**Not measured:** networks with latency between the control-plane nodes, clusters whose kube-apiservers share an external etcd, and authorization webhooks, which kube-apiserver can cache for minutes.

## What kind cannot tell us about other K8s clusters

None of the following was tested on kind. The design turns them into requirements for any cluster ("Cluster requirements").

- **Signer configuration.** Whether a cluster's kube-controller-manager signs `kubernetes.io/kube-apiserver-client` CSRs, and its `--cluster-signing-duration`. This spike only shows that kubeadm does.
- **Admission.** That `CertificateSubjectRestriction` (which blocked `system:masters`) is enabled. It is on by default.
- **Extra RBAC** for `system:authenticated` from addons (Q5).
- **Multiple kube-apiserver replicas.** RBAC changes reach each replica through its own informer. Q8 measured this on three replicas on one machine; other networks can be slower. APF seats are per replica.
- **The network path.** A cluster may expose its API through a proxy layer (for example a load balancer or a tunnel). Whether that layer can enforce a maximum connection lifetime, which Q4's mitigation uses, and how it treats long watches and HTTP/2 is unverified.
- **Server concurrency.** The `--max-requests-inflight` values that set APF seat counts.

### Results on a kubeadm cluster

Checked on December 26, 2026 (issue #274) on a kubeadm cluster with Kubernetes v1.36.4 and one control-plane node. Switches would connect directly to kube-apiserver.

| Point | Result |
| --- | --- |
| Signs client CSRs for 30 days | Yes. A request with the subject of a switch and `expirationSeconds: 2592000` was signed within seconds of its approval, for exactly 2592000 s. kube-apiserver accepted the certificate with the expected user and group; it could not read `Switch` objects or Secrets |
| `CertificateSubjectRestriction` | Listed in `--enable-admission-plugins`; no `system:masters` request was made |
| Bindings of `system:authenticated` | Only the three defaults |
| Maximum connection age | None: there is no proxy in front, and kube-apiserver has no setting for it |
| RBAC changes across replicas | Not testable with one replica; measured on kind, see Q8 |
| Priority level for 500 switches | Not installed there. With `nominalConcurrencyShares: 10` and the default inflight limits it gets 24 of 600 seats (measured on kind). Load test: Q7 |

A cluster admin created and approved the request, so the operator's own ServiceAccounts were not part of this test.

Do not run the scripts of this spike on a cluster that is in use. They use the real namespaces, request certificates for privileged subjects, restart kube-apiserver and replace the `sonic-operator-switches` flow schema.

## Proposed changes to target-architecture-revised.md

These were proposals when the spike was written. They have since been applied to the design doc; its section "Changed after the spike" lists each edit.

1. **Revocation (Enrollment and switch identity → Revocation; comparison table row "Credential revocation"; Security list).** Replace "takes effect immediately" with: deleting the RoleBinding denies every new request and every write at once. Watches that are already open keep delivering changes until they end, which takes up to 2 × `--min-request-timeout` (60 min by default), or longer if the client chooses. Add the mitigations:
   - per-switch objects are named per provisioning generation and deleted on revocation;
   - secret values in a revoked switch's Secret are rotated;
   - the switch-facing API endpoint enforces a maximum connection age.
2. **Per-switch RBAC table.**
   - Add `CertificateSigningRequest` (`get, list, watch, delete`, `resourceNames: [<fixed per-switch CSR name>]`), granted through a per-switch ClusterRole and ClusterRoleBinding because CSRs are cluster-scoped.
   - State that the manager creates the `SwitchConfig`, Secret, Lease and `SwitchCommand` before writing the RoleBinding, because `create` cannot be restricted by `resourceNames`.
   - If proposal 1 is adopted, the "name = switch name" header becomes "name = switch name and provisioning generation". The fleet view `kubectl get switchconfigs` then uses a label for the switch name.
3. **Approver rules (Lifetime and renewal).** Spell out the checks, because the approver can get any identity except `system:masters` signed, including kubelet identities:
   - The CN is `switch:<name>:<generation>` for an existing `Switch` at that generation, and the O set is exactly `{sonic-operator:switches}`. (Adopted as `switch:<name>:<tag>:<generation>`, where `<tag>` comes from the `Switch` UID, so that an identity of a deleted `Switch` never matches a re-created one; see the target architecture.)
   - Usages are exactly `client auth` (and `digital signature`), and `expirationSeconds` stays within policy.
   - For enrollment, `spec.username` is the provisioning server's ServiceAccount and the request matches a redeemed join token.
   - For renewal, `spec.username` equals the CN and the RoleBinding exists. The `credential-id` in `spec.extra` can optionally be recorded or checked.
   - Denied CSRs are deleted at once.
   - The approver's `approve` permission on the signer, and the provisioning server's `create` on CSRs, are cluster-admin-adjacent and should be called out under Security.
4. **"the certificate then authenticates but can do nothing beyond what every authenticated client can".** Add: plus `create` on CSRs through the group grant, and it stays subject to the switch flow schema.
5. **Cluster requirements.** "Configurable lifetime" means `expirationSeconds` is honoured up to the signer's `--cluster-signing-duration` (1 year by default; shorter values are silently capped) and is at least 600 s. `notBefore` is backdated 5 minutes. List the target-cluster items above as open until verified.
6. **Scale / Security (flow schema).** Record the flow schema shape: group subject, `ByUser`, `Queue`, precedence below 9000, no lending or borrowing. Note that seats are per kube-apiserver replica.
