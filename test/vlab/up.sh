#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Brings up the virtual lab:
#   1. a kind cluster that serves the API (CRDs only, no in-cluster manager),
#   2. the SONiC-VS topology from test/emulation/clos on containerlab,
#   3. mTLS material for the agent and the manager,
#   4. the agent built from this checkout, on every SONiC node,
#   5. the manager built from this checkout, as a process on this host,
#   6. one Switch object per SONiC node.
#
# The manager runs on the host rather than in kind because the host can reach
# the containerlab management network directly, while pods in kind cannot.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

vlab::require docker kind kubectl containerlab sshpass openssl go make

mkdir -p "${VLAB_WORK_DIR}" "${VLAB_ARTIFACTS_DIR}"

create_cluster() {
  if grep -qx "${VLAB_KIND_CLUSTER}" <<<"$(kind get clusters 2>/dev/null)"; then
    vlab::log "kind cluster ${VLAB_KIND_CLUSTER} exists"
  else
    vlab::log "creating kind cluster ${VLAB_KIND_CLUSTER}"
    kind create cluster --name "${VLAB_KIND_CLUSTER}" --kubeconfig "${KUBECONFIG}" --wait 120s
  fi
  kind get kubeconfig --name "${VLAB_KIND_CLUSTER}" >"${KUBECONFIG}"

  vlab::log "installing CRDs"
  make -C "${REPO_ROOT}" install
}

deploy_topology() {
  local topo="${VLAB_WORK_DIR}/topology.clab.yml"
  cp "${VLAB_TOPOLOGY}" "${topo}"
  if [[ -n "${VLAB_SONIC_IMAGE}" ]]; then
    vlab::log "using SONiC image ${VLAB_SONIC_IMAGE}"
    # Replace the image of every sonic-vm node; other nodes keep theirs.
    awk -v img="${VLAB_SONIC_IMAGE}" '
      /^[[:space:]]+kind:[[:space:]]*sonic-vm[[:space:]]*$/ { sonic = 1; print; next }
      /^[[:space:]]+kind:/ { sonic = 0 }
      sonic && /^[[:space:]]+image:/ { sub(/image:.*/, "image: " img); sonic = 0 }
      { print }
    ' "${VLAB_TOPOLOGY}" >"${topo}"
  fi

  vlab::log "deploying topology ${VLAB_TOPOLOGY} as lab ${VLAB_NAME}"
  # shellcheck disable=SC2086 # VLAB_CLAB may carry a sudo prefix.
  ${VLAB_CLAB} deploy --topo "${topo}" --name "${VLAB_NAME}" --reconfigure
}

generate_pki() {
  local dir="${VLAB_PKI_DIR}"
  if [[ -s "${dir}/ca.crt" && -s "${dir}/agent.crt" && -s "${dir}/manager.crt" ]]; then
    vlab::log "reusing PKI in ${dir}"
    return
  fi
  vlab::log "generating PKI in ${dir}"
  rm -rf "${dir}"
  mkdir -p "${dir}"
  chmod 0700 "${dir}"

  openssl ecparam -name prime256v1 -genkey -noout -out "${dir}/ca.key"
  openssl req -x509 -new -sha256 -days 7 -key "${dir}/ca.key" \
    -subj "/CN=sonic-vlab-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -out "${dir}/ca.crt"

  issue_leaf "${dir}" agent "sonic-vlab-agent" serverAuth "DNS:${VLAB_TLS_SERVER_NAME}"
  issue_leaf "${dir}" manager "sonic-vlab-manager" clientAuth ""
}

# issue_leaf DIR NAME CN EXTENDED_KEY_USAGE SUBJECT_ALT_NAME
issue_leaf() {
  local dir="$1" name="$2" cn="$3" eku="$4" san="$5"
  openssl ecparam -name prime256v1 -genkey -noout -out "${dir}/${name}.key"
  openssl req -new -sha256 -key "${dir}/${name}.key" -subj "/CN=${cn}" -out "${dir}/${name}.csr"
  {
    echo "basicConstraints=critical,CA:FALSE"
    echo "keyUsage=critical,digitalSignature"
    echo "extendedKeyUsage=${eku}"
    if [[ -n "${san}" ]]; then
      echo "subjectAltName=${san}"
    fi
  } >"${dir}/${name}.ext"
  openssl x509 -req -sha256 -days 7 -in "${dir}/${name}.csr" \
    -CA "${dir}/ca.crt" -CAkey "${dir}/ca.key" -CAcreateserial \
    -extfile "${dir}/${name}.ext" -out "${dir}/${name}.crt"
}

build_agent_image() {
  vlab::log "building agent image ${VLAB_AGENT_IMAGE}"
  docker build -f "${REPO_ROOT}/Dockerfile" --target sonic-agent -t "${VLAB_AGENT_IMAGE}" "${REPO_ROOT}"
  docker save "${VLAB_AGENT_IMAGE}" -o "${VLAB_WORK_DIR}/agent-image.tar"
}

node_booted() {
  local node="$1" ip="$2" health
  health="$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$(vlab::container "${node}")" 2>/dev/null || true)"
  if [[ -n "${health}" && "${health}" != "healthy" ]]; then
    return 1
  fi
  # SONiC is usable once its Redis database answers.
  grep -q PONG <<<"$(vlab::ssh "${ip}" 'sudo docker exec database redis-cli ping' 2>/dev/null)"
}

agent_listening() {
  local ip="$1"
  grep -q LISTEN <<<"$(vlab::ssh "${ip}" "sudo ss -Hltn 'sport = :${VLAB_AGENT_PORT}'" 2>/dev/null)"
}

install_agent() {
  local node="$1" ip
  ip="$(vlab::mgmt_ip "${node}")"
  [[ -n "${ip}" ]] || vlab::die "no management address for ${node}"

  vlab::log "${node} (${ip}): waiting for SONiC to boot"
  vlab::wait_for "${VLAB_BOOT_TIMEOUT}" 10 "${node} to boot" node_booted "${node}" "${ip}"

  vlab::log "${node}: installing agent"
  vlab::scp "${VLAB_WORK_DIR}/agent-image.tar" "${ip}" /tmp/sonic-agent-vlab.tar
  vlab::ssh "${ip}" "sudo install -d -m 0700 '${VLAB_AGENT_TLS_DIR}'"
  local f
  for f in ca.crt agent.crt agent.key; do
    vlab::ssh "${ip}" "sudo sh -c 'umask 077 && cat >\"${VLAB_AGENT_TLS_DIR}/${f}\"'" <"${VLAB_PKI_DIR}/${f}"
  done

  vlab::ssh "${ip}" bash -s -- "${VLAB_AGENT_CONTAINER}" "${VLAB_AGENT_IMAGE}" "${VLAB_AGENT_TLS_DIR}" "${VLAB_AGENT_PORT}" <<'EOF'
set -euo pipefail
name="$1" image="$2" tls="$3" port="$4"
sudo docker load -i /tmp/sonic-agent-vlab.tar
rm -f /tmp/sonic-agent-vlab.tar
sudo docker rm -f "${name}" >/dev/null 2>&1 || true
# Root is needed to publish the TLS load evidence under /run. The agent
# runs with its defaults otherwise, which means read-only.
sudo docker run -d --name "${name}" --user 0 --network host --restart unless-stopped \
  -v /var/run/dbus:/var/run/dbus:rw \
  -v "${tls}:${tls}:ro" \
  "${image}" \
  -port "${port}" \
  -bind-address 0.0.0.0 \
  -tls-cert-file "${tls}/agent.crt" \
  -tls-key-file "${tls}/agent.key" \
  -tls-client-ca-file "${tls}/ca.crt"
EOF

  vlab::wait_for 120 5 "${node} agent to listen" agent_listening "${ip}" ||
    { vlab::ssh "${ip}" "sudo docker logs ${VLAB_AGENT_CONTAINER}" >&2 || true; return 1; }
  vlab::log "${node}: agent listening on ${ip}:${VLAB_AGENT_PORT}"
}

manager_healthy() {
  curl -fsS http://127.0.0.1:18081/healthz >/dev/null 2>&1
}

start_manager() {
  if [[ -s "${VLAB_MANAGER_PID}" ]] && kill -0 "$(cat "${VLAB_MANAGER_PID}")" 2>/dev/null; then
    vlab::log "stopping previous manager"
    kill "$(cat "${VLAB_MANAGER_PID}")" || true
    sleep 2
  fi

  vlab::log "building manager"
  (cd "${REPO_ROOT}" && go build -o "${VLAB_WORK_DIR}/manager" ./cmd/main.go)

  vlab::log "starting manager, log in ${VLAB_MANAGER_LOG}"
  SONIC_AGENT_TLS_CERT_FILE="${VLAB_PKI_DIR}/manager.crt" \
    SONIC_AGENT_TLS_KEY_FILE="${VLAB_PKI_DIR}/manager.key" \
    SONIC_AGENT_TLS_CA_FILE="${VLAB_PKI_DIR}/ca.crt" \
    SONIC_AGENT_TLS_SERVER_NAME="${VLAB_TLS_SERVER_NAME}" \
    nohup "${VLAB_WORK_DIR}/manager" \
    --leader-elect=false \
    --metrics-bind-address=0 \
    --health-probe-bind-address=127.0.0.1:18081 \
    >"${VLAB_MANAGER_LOG}" 2>&1 &
  echo $! >"${VLAB_MANAGER_PID}"

  vlab::wait_for 120 2 "manager to become healthy" manager_healthy ||
    { tail -n 50 "${VLAB_MANAGER_LOG}" >&2; return 1; }
}

create_switches() {
  vlab::log "creating SwitchCredentials and Switch objects"
  kubectl apply -f - <<EOF
apiVersion: sonic.networking.metal.ironcore.dev/v1alpha1
kind: SwitchCredentials
metadata:
  name: vlab
stringData:
  username: ${VLAB_SSH_USER}
  password: ${VLAB_SSH_PASSWORD}
EOF

  local node ip mac
  while read -r node; do
    ip="$(vlab::mgmt_ip "${node}")"
    mac="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.MacAddress}}{{end}}' "$(vlab::container "${node}")")"
    kubectl apply -f - <<EOF
apiVersion: sonic.networking.metal.ironcore.dev/v1alpha1
kind: Switch
metadata:
  name: ${node}
  labels:
    vlab.sonic.k8c.io/lab: ${VLAB_NAME}
spec:
  hostname: ${node}
  macAddress: "${mac:-aa:bb:cc:dd:ee:ff}"
  management:
    host: "${ip}"
    port: "${VLAB_AGENT_PORT}"
    credentials:
      name: vlab
EOF
  done < <(vlab::sonic_nodes)
}

create_cluster
deploy_topology

mapfile -t nodes < <(vlab::sonic_nodes)
((${#nodes[@]} > 0)) || vlab::die "the topology has no sonic-vm nodes"
vlab::log "SONiC nodes: ${nodes[*]}"

generate_pki
build_agent_image
for node in "${nodes[@]}"; do
  install_agent "${node}"
done

start_manager
create_switches

vlab::log "lab is up"
