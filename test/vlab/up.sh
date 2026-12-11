#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Brings up the virtual lab:
#   1. the CLOS lab from test/emulation/clos, through its deploy.sh: the kind
#      cluster, the SONiC image, Clabernetes, the switches, the agent on every
#      switch with mutual TLS, the CRDs and one Switch object per switch;
#   2. the agent again (redeploy_agent.sh) when the running agents do not
#      present a certificate from this checkout's lab CA, for example because
#      the lab was deployed from another checkout;
#   3. the CRDs of this checkout;
#   4. the manager built from this checkout, as a process on this host, with
#      the lab's client certificate.
#
# Running it against a lab that is already up only does what is missing, so it
# can also be used to restart the manager after a code change.
#
# The manager runs on the host because the switches' load-balancer addresses
# are on the kind Docker network, which the host reaches directly.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

vlab::require docker kind kubectl sshpass openssl jq curl git make go

mkdir -p "${VLAB_WORK_DIR}"

# deploy.sh and redeploy_agent.sh use the current kubectl context.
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

# deploy.sh only starts the agents when it changes the topology. On a lab that
# was already running they may come from another checkout, with another CA.
redeploy=""
for sw in "${switches[@]}"; do
  if ! vlab::agent_tls_ok "${switch_ips[${sw}]}"; then
    vlab::log "${sw}: agent does not present a certificate from ${VLAB_TLS_DIR}/ca.crt"
    redeploy=yes
  fi
done
if [[ -n "${redeploy}" ]]; then
  vlab::log "redeploying the agent with redeploy_agent.sh"
  (cd "${VLAB_LAB_DIR}" && ./redeploy_agent.sh </dev/null)
  for sw in "${switches[@]}"; do
    vlab::wait_for 120 5 "${sw} agent TLS" vlab::agent_tls_ok "${switch_ips[${sw}]}" ||
      vlab::die "${sw}: agent still does not answer with the lab certificate"
  done
fi
vlab::log "every agent answers with the lab certificate"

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
vlab::log "building the manager"
(cd "${REPO_ROOT}" && go build -o "${VLAB_MANAGER_BIN}" ./cmd/main.go)
kind get kubeconfig --name "${VLAB_KIND_CLUSTER}" >"${VLAB_KUBECONFIG}"

vlab::log "starting the manager, log in ${VLAB_MANAGER_LOG}"
# VLAB_MANAGER_ARGS is a list of flags.
# shellcheck disable=SC2086
KUBECONFIG="${VLAB_KUBECONFIG}" \
  SONIC_AGENT_TLS_CERT_FILE="${VLAB_TLS_DIR}/client.crt" \
  SONIC_AGENT_TLS_KEY_FILE="${VLAB_TLS_DIR}/client.key" \
  SONIC_AGENT_TLS_CA_FILE="${VLAB_TLS_DIR}/ca.crt" \
  SONIC_AGENT_TLS_SERVER_NAME="${VLAB_TLS_SERVER_NAME}" \
  nohup "${VLAB_MANAGER_BIN}" \
  --leader-elect=false \
  --metrics-bind-address=0 \
  --health-probe-bind-address="${VLAB_MANAGER_HEALTH_ADDR}" \
  ${VLAB_MANAGER_ARGS} \
  >"${VLAB_MANAGER_LOG}" 2>&1 </dev/null &
echo $! >"${VLAB_MANAGER_PID}"

manager_healthy() {
  curl -fsS "http://${VLAB_MANAGER_HEALTH_ADDR}/healthz" >/dev/null 2>&1
}
if ! vlab::wait_for 120 2 "the manager to become healthy" manager_healthy; then
  tail -n 50 "${VLAB_MANAGER_LOG}" >&2
  vlab::die "the manager did not become healthy"
fi

vlab::log "lab is up: ${#switches[@]} switches, manager pid $(cat "${VLAB_MANAGER_PID}")"
