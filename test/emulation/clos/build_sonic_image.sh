#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Builds the SONiC VM container image the lab runs and pushes it to a local
# registry on the kind Docker network, where the Clabernetes launchers can pull
# it. Nothing is rebuilt when the registry already holds the image.
#
# The image is the official SONiC virtual switch (sonic-vs.img.gz) wrapped by
# vrnetlab, as described at https://containerlab.dev/manual/kinds/sonic-vm/.
#
#   build_sonic_image.sh                 build the image for the local lab
#   build_sonic_image.sh --publish REF   build it and push it to REF instead;
#                                        needs no kind cluster
#   build_sonic_image.sh --print-tag     print the tag under which CI keeps it:
#                                        the SONiC branch and a hash of this
#                                        script, so that a changed build never
#                                        gets the image of another one

set -euo pipefail

SONIC_BRANCH="${SONIC_BRANCH:-202511}"
CACHE_DIR="${SONIC_LAB_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/sonic-operator-lab}"
REGISTRY_NAME="${REGISTRY_NAME:-clos-lab-registry}"
REGISTRY_HOST_PORT="${REGISTRY_HOST_PORT:-5001}"
VRNETLAB_REPO="https://github.com/srl-labs/vrnetlab"
VRNETLAB_COMMIT="0bcfaad6bc32f4dd33b491de8c9355d5a4e89d89"
IMAGE_REPO="vrnetlab/sonic_sonic-vs"
IMAGE_URL="https://sonic-build.azurewebsites.net/api/sonic/artifacts?branchName=${SONIC_BRANCH}&platform=vs&target=target/sonic-vs.img.gz"

PUSH_REF="localhost:${REGISTRY_HOST_PORT}/${IMAGE_REPO}:${SONIC_BRANCH}"

case "${1:-}" in
  "") PUBLISH="" ;;
  --publish)
    PUBLISH="${2:?--publish needs an image reference}"
    PUSH_REF="${PUBLISH}"
    ;;
  --print-tag)
    echo "${SONIC_BRANCH}-$(sha256sum "${BASH_SOURCE[0]}" | cut -c 1-12)"
    exit 0
    ;;
  *)
    echo "Unknown option: $1"
    exit 1
    ;;
esac

if [ -z "${PUBLISH}" ]; then
  if ! docker network inspect kind > /dev/null 2>&1; then
    echo "The 'kind' Docker network does not exist. Create the kind cluster first (deploy.sh does)."
    exit 1
  fi

  # The registry listens on the kind network for the cluster and on localhost for
  # the push below; Docker accepts a plain-HTTP registry on localhost.
  if [ -z "$(docker ps -q --filter "name=^${REGISTRY_NAME}$")" ]; then
    echo "Starting local registry '${REGISTRY_NAME}'..."
    docker rm -f "${REGISTRY_NAME}" > /dev/null 2>&1 || true
    docker run -d --restart unless-stopped --name "${REGISTRY_NAME}" --network kind \
      -p "127.0.0.1:${REGISTRY_HOST_PORT}:5000" registry:2 > /dev/null
    until curl -fsS "http://localhost:${REGISTRY_HOST_PORT}/v2/" > /dev/null 2>&1; do sleep 1; done
  elif [ "$(docker inspect -f '{{if index .NetworkSettings.Networks "kind"}}yes{{end}}' "${REGISTRY_NAME}")" != yes ]; then
    # CI starts it, with the image CI keeps, before there is a kind network.
    docker network connect kind "${REGISTRY_NAME}"
  fi

  TAGS=$(curl -fsS "http://localhost:${REGISTRY_HOST_PORT}/v2/${IMAGE_REPO}/tags/list" 2> /dev/null || true)
  if [[ "${TAGS}" == *"\"${SONIC_BRANCH}\""* ]]; then
    echo "Registry already holds ${IMAGE_REPO}:${SONIC_BRANCH}. Nothing to build."
    exit 0
  fi
fi

mkdir -p "${CACHE_DIR}"
VRNETLAB_DIR="${CACHE_DIR}/vrnetlab"
if [ ! -d "${VRNETLAB_DIR}/.git" ]; then
  echo "Fetching vrnetlab..."
  git clone --quiet "${VRNETLAB_REPO}" "${VRNETLAB_DIR}"
fi
if [ "$(git -C "${VRNETLAB_DIR}" rev-parse HEAD)" != "${VRNETLAB_COMMIT}" ]; then
  git -C "${VRNETLAB_DIR}" fetch --quiet origin "${VRNETLAB_COMMIT}"
  git -C "${VRNETLAB_DIR}" checkout --quiet "${VRNETLAB_COMMIT}"
fi

DISK="${VRNETLAB_DIR}/sonic/sonic-vs-${SONIC_BRANCH}.qcow2"
if [ ! -f "${DISK}" ]; then
  echo "Downloading the SONiC ${SONIC_BRANCH} virtual switch image (about 2 GB)..."
  # --retry alone gives up when the server resets the connection.
  curl -fL --retry 3 --retry-all-errors -o "${CACHE_DIR}/sonic-vs.img.gz" "${IMAGE_URL}"
  gunzip -c "${CACHE_DIR}/sonic-vs.img.gz" > "${DISK}.raw"
  rm -f "${CACHE_DIR}/sonic-vs.img.gz"

  # A compressed disk is about a third of the size. qemu-img comes from the
  # vrnetlab base image, so the host does not need QEMU installed.
  echo "Compressing the VM disk..."
  BASE_IMAGE=$(awk '/^FROM/{print $2; exit}' "${VRNETLAB_DIR}/sonic/docker/Dockerfile")
  docker run --rm --user "$(id -u):$(id -g)" -v "${VRNETLAB_DIR}/sonic:/work" \
    --entrypoint qemu-img "${BASE_IMAGE}" \
    convert -c -O qcow2 "/work/$(basename "${DISK}").raw" "/work/$(basename "${DISK}")"
  rm -f "${DISK}.raw"
fi

# Only this branch's disk: the cache may hold those of other branches, and make
# builds an image from every disk it finds.
echo "Building the vrnetlab image..."
make -C "${VRNETLAB_DIR}/sonic" IMAGE_GLOB="$(basename "${DISK}")" > "${CACHE_DIR}/vrnetlab-build.log" 2>&1 || {
  tail -n 40 "${CACHE_DIR}/vrnetlab-build.log"
  exit 1
}

# One layer instead of a dozen: less to pull and unpack in every launcher.
# Without provenance the image is a single manifest, so that CI can delete old
# images without looking for the parts of newer ones.
echo "Flattening and pushing ${PUSH_REF}..."
docker build --quiet --provenance=false -t "${PUSH_REF}" - << EOF > /dev/null
FROM ${IMAGE_REPO}:${SONIC_BRANCH} AS src
FROM scratch
COPY --from=src / /
ENV PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
EXPOSE 22 443 5000 8080
HEALTHCHECK CMD ["uv", "run", "/healthcheck.py"]
ENTRYPOINT ["uv", "run", "/launch.py"]
EOF
docker push --quiet "${PUSH_REF}" > /dev/null

# The registry keeps the image; the host copies only take up disk space.
docker rmi "${PUSH_REF}" "${IMAGE_REPO}:${SONIC_BRANCH}" > /dev/null 2>&1 || true

echo "Pushed ${PUSH_REF}."
