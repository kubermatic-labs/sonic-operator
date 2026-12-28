#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# cluster.sh up|down: create or delete the kind cluster ${CLUSTER_NAME}
# (default "switchlet-spike"), with ${CONTROL_PLANES} control-plane nodes
# (default 1). The admin kubeconfig is written to
# .work/<cluster>/admin.kubeconfig, never to ~/.kube. Neither command touches
# a cluster of that name that this script did not create.

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

CONTROL_PLANES="${CONTROL_PLANES:-1}"
# Written before kind starts, so that a cluster whose creation failed halfway
# can still be deleted.
STARTED="${WORK}/creation-started"

exists() { [[ $'\n'"$(kind get clusters 2>/dev/null)"$'\n' == *$'\n'"${CLUSTER_NAME}"$'\n'* ]]; }

case "${1:-}" in
up)
  if exists; then
    require_own_cluster
    exit 0
  fi
  touch "${STARTED}"
  rm -f "${WORK}/cluster-uid" "${KUBECONFIG}"
  {
    printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n'
    for _ in $(seq 1 "${CONTROL_PLANES}"); do echo '- role: control-plane'; done
  } | kind create cluster --name "${CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}" --config - --wait 180s
  kubectl --kubeconfig "${KUBECONFIG}" get namespace kube-system -o jsonpath='{.metadata.uid}' >"${WORK}/cluster-uid"
  ;;
down)
  if [[ ! -e "${STARTED}" ]]; then
    exists || exit 0
    echo "refusing to delete the kind cluster \"${CLUSTER_NAME}\": this script did not create it" >&2
    exit 1
  fi
  kind delete cluster --name "${CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}"
  rm -f "${KUBECONFIG}" "${WORK}/cluster-uid" "${STARTED}"
  ;;
*)
  echo "usage: $0 up|down" >&2
  exit 2
  ;;
esac
