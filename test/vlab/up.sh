#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Brings up the virtual lab:
#   1. the CLOS lab from test/emulation/clos, through its deploy.sh: the kind
#      cluster, the SONiC image, Clabernetes, the switches, the CRDs and one
#      Switch object per switch;
#   2. the CRDs of this checkout, and the RBAC of the manager and the CSR
#      approver (config/default, config/switchconfig, config/enrollment,
#      config/switch-access);
#   3. the CSR approver built from this checkout, as a process on this host
#      under its own ServiceAccount;
#   4. the manager, the same way, with enrollment, generated ZTP and the
#      provisioning server on the kind network's gateway address;
#   5. the switchlet and the rollback watchdog on every switch, installed by
#      its generated ZTP script, as 095-ztp-install does it. A switch whose
#      installed switchlet is enrolled and connected is left as it is; to
#      install a switchlet built from changed code, bring the lab up again.
#
# Running it against a lab that is already up only does what is missing, so it
# can also be used to restart the manager after a code change.
#
# The manager runs on the host because the switches' load-balancer addresses
# are on the kind Docker network, which the host reaches directly.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

vlab::require docker kind kubectl sshpass jq curl git make go

mkdir -p "${VLAB_WORK_DIR}"

# deploy.sh uses the current kubectl context.
if vlab::cluster_exists; then
  command kubectl config use-context "${VLAB_KUBE_CONTEXT}" >/dev/null
fi

vlab::log "deploying the lab with ${VLAB_LAB_DIR}/deploy.sh (topology ${VLAB_TOPOLOGY})"
start=${SECONDS}
(cd "${VLAB_LAB_DIR}" && CLOS_TOPOLOGY="${VLAB_TOPOLOGY}" ./deploy.sh </dev/null)
vlab::log "deploy.sh finished in $((SECONDS - start))s"

mapfile -t switches < <(vlab::switch_services)
((${#switches[@]} > 0)) || vlab::die "the lab has no SONiC switches"
vlab::log "switches: ${switches[*]}"

declare -A switch_ips
for sw in "${switches[@]}"; do
  ip="$(vlab::switch_ip "${sw}")"
  [[ -n "${ip}" ]] || vlab::die "${sw} has no load-balancer address"
  switch_ips["${sw}"]="${ip}"
done

# A lab of an older checkout runs the switchlet in a container, whose journals a
# switchlet does not take over.
for sw in "${switches[@]}"; do
  container="$(vlab::ssh "${switch_ips[${sw}]}" "docker ps -aq -f name='^switch-operator-agent\$'")" ||
    vlab::die "${sw}: cannot tell which switchlet it runs"
  [[ -z "${container}" ]] || vlab::die "${sw} runs the agent container of an older lab; tear the lab down first (down.sh)"
done

# deploy.sh installs the CRDs too, but only through its own path; installing
# them here keeps a reused lab in step with this checkout.
vlab::log "installing CRDs"
command kubectl config use-context "${VLAB_KUBE_CONTEXT}" >/dev/null
make -C "${REPO_ROOT}" install

for sw in "${switches[@]}"; do
  kubectl get switch "${sw}" >/dev/null 2>&1 || vlab::die "deploy.sh did not create Switch ${sw}"
  kubectl label switch "${sw}" --overwrite "${VLAB_SWITCH_LABEL}" >/dev/null
done

vlab::stop_manager
vlab::stop_approver
vlab::stop_artifact_server
vlab::log "building the manager"
(cd "${REPO_ROOT}" && go build -o "${VLAB_MANAGER_BIN}" ./cmd)
kind get kubeconfig --name "${VLAB_KIND_CLUSTER}" >"${VLAB_KUBECONFIG}"

# VLAB_MANAGER_ARGS is a list of flags.
# shellcheck disable=SC2206
manager_args=(${VLAB_MANAGER_ARGS})
rm -f "${VLAB_ENROLLMENT_ENV}"

# sa_kubeconfig NAMESPACE SERVICEACCOUNT FILE writes a kubeconfig for the
# ServiceAccount with a bound token that outlives a lab run (12 hours). The
# file holds a credential: it is private and stays out of the artifacts.
sa_kubeconfig() {
  local ns="$1" sa="$2" file="$3" server ca token
  server="$(command kubectl --kubeconfig "${VLAB_KUBECONFIG}" config view --raw --minify -o jsonpath='{.clusters[0].cluster.server}')"
  ca="$(command kubectl --kubeconfig "${VLAB_KUBECONFIG}" config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')"
  token="$(kubectl create token "${sa}" -n "${ns}" --duration=12h)"
  (
    umask 077
    cat >"${file}" <<KUBECONFIG
apiVersion: v1
kind: Config
clusters:
- name: lab
  cluster:
    server: ${server}
    certificate-authority-data: ${ca}
users:
- name: ${sa}
  user:
    token: ${token}
contexts:
- name: ${sa}
  context:
    cluster: lab
    user: ${sa}
current-context: ${sa}
KUBECONFIG
  )
}

# apply_kustomization DIR applies the RBAC, namespaces and admission policies
# of a kustomization, without its Deployments (the manager and the approver
# run on this host instead), Services and CRDs (installed above).
apply_kustomization() {
  kubectl kustomize "${REPO_ROOT}/$1" |
    kubectl create --dry-run=client -o json -f - |
    jq -s '{apiVersion: "v1", kind: "List", items: [.[] | if .kind == "List" then .items[] else . end |
      select(.kind != "Deployment" and .kind != "Service" and .kind != "CustomResourceDefinition")]}' |
    kubectl apply -f - >/dev/null
}

[[ " ${VLAB_MANAGER_ARGS} " == *" --observe-only=false "* ]] ||
  vlab::die "the lab needs --observe-only=false in VLAB_MANAGER_ARGS: observe-only disables the provisioning server"
vlab::log "enrollment: applying the manager's and the CSR approver's RBAC"
kubectl create namespace sonic-operator-system --dry-run=client -o yaml | kubectl apply -f - >/dev/null
for k in config/default config/switchconfig config/enrollment config/switch-access; do
  apply_kustomization "${k}"
done
sa_kubeconfig sonic-operator-system sonic-operator-controller-manager "${VLAB_MANAGER_SA_KUBECONFIG}"
sa_kubeconfig sonic-operator-system sonic-operator-csr-approver "${VLAB_APPROVER_KUBECONFIG}"

gateway="$(vlab::kind_gateway)" || vlab::die "cannot find the kind network's gateway address"
apiserver="$(vlab::apiserver_address)"
[[ -n "${apiserver}" ]] || vlab::die "cannot find the kind control plane's address"
mkdir -p "${VLAB_WORK_DIR}/onie"
echo '{"onieImages": []}' >"${VLAB_WORK_DIR}/onie.json"
manager_args+=(
  --enable-enrollment
  --ztp-mode=generated
  --http-server-address="${gateway}:${VLAB_PROVISIONING_PORT}"
  --onie-config-file="${VLAB_WORK_DIR}/onie.json"
  --onie-images-dir="${VLAB_WORK_DIR}/onie"
  --enrollment-apiserver-url="https://${apiserver}:6443"
  --enrollment-certificate-lifetime="${VLAB_CERT_LIFETIME}"
)
vlab::log "building the switchlet and the rollback watchdog for the generated ZTP script"
artifacts="${VLAB_WORK_DIR}/ztp-artifacts"
mkdir -p "${artifacts}"
(cd "${REPO_ROOT}" &&
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "${artifacts}/switchlet" ./cmd/switchlet &&
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "${artifacts}/watchdog" ./cmd/host-recovery)
nohup python3 -m http.server --bind "${gateway}" --directory "${artifacts}" "${VLAB_ARTIFACT_PORT}" \
  >"${VLAB_WORK_DIR}/ztp-artifacts.log" 2>&1 </dev/null &
echo $! >"${VLAB_ARTIFACT_PID}"
binaries=(switchlet watchdog)
if [[ "${VLAB_SWITCHLET_UPGRADE}" == 1 ]]; then
  vlab::log "building the artifact supervisor and two releases each of the switchlet and the watchdog, one of them broken"
  binaries+=(supervisor)
  (cd "${REPO_ROOT}" &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "${artifacts}/supervisor" ./cmd/artifact-supervisor &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X github.com/kubermatic-labs/sonic-operator/internal/version.version=vlab-next" \
      -o "${artifacts}/switchlet-next" ./cmd/switchlet &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "${artifacts}/switchlet-bad" ./test/vlab/badswitchlet &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X github.com/kubermatic-labs/sonic-operator/internal/version.version=vlab-next" \
      -o "${artifacts}/watchdog-next" ./cmd/host-recovery &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "${artifacts}/watchdog-bad" ./test/vlab/badwatchdog)
fi
for a in "${binaries[@]}"; do
  manager_args+=(
    "--${a}-artifact-url=http://${gateway}:${VLAB_ARTIFACT_PORT}/${a}"
    "--${a}-artifact-digest=sha256:$(sha256sum "${artifacts}/${a}" | cut -d ' ' -f 1)"
  )
done
if [[ "${VLAB_SWITCHLET_UPGRADE}" == 1 ]]; then
  manager_args+=(--allow-switchlet-upgrades --allow-watchdog-upgrades)
fi
{
  echo "VLAB_PROVISIONING_URL=http://${gateway}:${VLAB_PROVISIONING_PORT}"
  echo "VLAB_APISERVER_URL=https://${apiserver}:6443"
  echo "VLAB_ARTIFACT_URL=http://${gateway}:${VLAB_ARTIFACT_PORT}"
} >"${VLAB_ENROLLMENT_ENV}"

vlab::log "starting the CSR approver, log in ${VLAB_APPROVER_LOG}"
KUBECONFIG="${VLAB_APPROVER_KUBECONFIG}" nohup "${VLAB_MANAGER_BIN}" \
  --enable-csr-approver \
  --csr-approver-enrollment-requester=system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager \
  --leader-elect=false \
  --metrics-bind-address=0 \
  --health-probe-bind-address="${VLAB_APPROVER_HEALTH_ADDR}" \
  >"${VLAB_APPROVER_LOG}" 2>&1 </dev/null &
echo $! >"${VLAB_APPROVER_PID}"
approver_healthy() {
  curl -fsS "http://${VLAB_APPROVER_HEALTH_ADDR}/healthz" >/dev/null 2>&1
}
if ! vlab::wait_for 120 2 "the CSR approver to become healthy" approver_healthy; then
  tail -n 50 "${VLAB_APPROVER_LOG}" >&2
  vlab::die "the CSR approver did not become healthy"
fi

vlab::log "starting the manager, log in ${VLAB_MANAGER_LOG}"
KUBECONFIG="${VLAB_MANAGER_SA_KUBECONFIG}" nohup "${VLAB_MANAGER_BIN}" \
  --leader-elect=false \
  --metrics-bind-address=0 \
  --health-probe-bind-address="${VLAB_MANAGER_HEALTH_ADDR}" \
  "${manager_args[@]}" \
  >"${VLAB_MANAGER_LOG}" 2>&1 </dev/null &
echo $! >"${VLAB_MANAGER_PID}"

manager_healthy() {
  curl -fsS "http://${VLAB_MANAGER_HEALTH_ADDR}/healthz" >/dev/null 2>&1
}
if ! vlab::wait_for 120 2 "the manager to become healthy" manager_healthy; then
  tail -n 50 "${VLAB_MANAGER_LOG}" >&2
  vlab::die "the manager did not become healthy"
fi

# The leaf of the switchlet scenarios enrolls last: only the switch that
# provisioned last keeps spec.ztp (see sl::open_window), and they run its ZTP
# script again.
rm -f "${VLAB_WORK_DIR}"/ztp-source-*
sl::require
sl::pick
leaf="${SL_SW}"
for sw in "${SL_OTHERS[@]}" "${leaf}"; do
  sl::use "${sw}"
  start=${SECONDS}
  sl::ensure_switchlet
  # The report also brings the SwitchInterface objects the scenarios use.
  vlab::wait_for 180 5 "${sw}: the switchlet to report the device" sl::device_reported ||
    vlab::die "${sw}: no device facts from the switchlet: $(sl::condition "${sw}" DeviceReported message)"
  vlab::log "${sw}: runs the switchlet its ZTP script installed ($((SECONDS - start))s)"
done

vlab::log "lab is up: ${#switches[@]} switches, manager pid $(cat "${VLAB_MANAGER_PID}")"
