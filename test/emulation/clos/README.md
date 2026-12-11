# SONiC Lab Topology (CLOS)

A containerized network lab environment running SONiC switches in a CLOS topology, orchestrated on Kubernetes using Clabernetes.

## Overview

This project sets up a complete network topology with:
- **2 Spine switches** (SONiC VMs)
- **2 Leaf switches** (SONiC VMs)
- **2 Client nodes** (Linux multitool containers)

The topology implements a standard data center CLOS architecture.

### Topology Diagram

![CLOS Topology](clos_topology.svg)

## Prerequisites

The following tools must be installed on the host:

- **kind** - Kubernetes in Docker (for local Kubernetes cluster)
- **kubectl** - Kubernetes command-line tool
- **sshpass** - SSH password automation utility
- **docker**, **git**, **make**, **curl**, **openssl**, **jq**

The host needs KVM (`/dev/kvm`): every switch is a SONiC virtual machine. Plan
for about 4 GB of RAM per switch and about 25 GB of free disk for the first
deployment.

## Project Structure

```
clos/
├── clos.clab.yml      - Network topology definition (YAML)
├── deploy.sh             - Deployment automation script
├── build_sonic_image.sh  - Builds the SONiC VM image and pushes it to a local registry
├── init_setup.sh         - Node initialization
├── redeploy_agent.sh     - Builds the agent from this checkout and starts it on every switch
├── destroy.sh            - Infrastructure cleanup script
└── README.md          - This file
```

## Dependencies


### Software Packages
```
docker          - Container runtime
kubernetes      - Container orchestration
helm            - Package manager
kubectl         - Kubernetes CLI
sshpass         - SSH password utility
jq              - JSON processor
```

### Kubernetes Services
- Clabernetes - Deployed via Helm in `c9s` namespace
- kube-vip - RBAC and manifests applied to cluster
- kube-vip Cloud Controller - Deployed in `kube-vip` namespace


## Configuration Details

### IP Management
- kube-vip External IP Range: `.1.10 - .1.250` inside the `kind` Docker network
  (for example `172.18.1.10 - 172.18.1.250`). The subnet depends on which Docker
  networks already exist on the host, so `deploy.sh` reads it from the network.
- Services exposed via kube-vip ARP mode on eth0

### SONiC image
`build_sonic_image.sh` downloads the official SONiC virtual switch image
(`sonic-vs.img.gz`, branch `202511` by default, override with `SONIC_BRANCH`),
wraps it with [vrnetlab](https://github.com/srl-labs/vrnetlab) as described in
the [containerlab documentation](https://containerlab.dev/manual/kinds/sonic-vm/)
and pushes it to a local registry container (`clos-lab-registry`) on the `kind`
Docker network. The download and build happen once; the result is cached in
`~/.cache/sonic-operator-lab` and reused by later deployments.

### Agent and TLS
The agent only serves gRPC over mutual TLS. `redeploy_agent.sh` builds the agent
from this checkout, creates a throwaway CA with a server and a client
certificate in `.lab-tls/` (not committed) and starts the agent on every switch.
By default the agent accepts network configuration writes; run the script with
`AGENT_ARGS=""` for a read-only agent. Run it again after changing agent code.

The operator needs the client certificate to reach the agents:
```bash
export SONIC_AGENT_TLS_CERT_FILE=$PWD/.lab-tls/client.crt
export SONIC_AGENT_TLS_KEY_FILE=$PWD/.lab-tls/client.key
export SONIC_AGENT_TLS_CA_FILE=$PWD/.lab-tls/ca.crt
export SONIC_AGENT_TLS_SERVER_NAME=sonic-agent
```

## Setup Steps

### 1. Prerequisites
Ensure all dependencies are installed and Kubernetes cluster is ready:

### 2. Deploy the Lab Environment
Deploy the full topology to Kubernetes:
```bash
./deploy.sh
```

**What it does**:
- Creates Kind Cluster `clos-lab-kind`
- Builds the SONiC image and starts the local registry (first run only)
- Install CRDs
- Installs Clabernetes via Helm in `c9s` namespace
- Applies kube-vip RBAC policies
- Deploys kube-vip cloud controller
- Creates kube-vip configmap with IP range
- Deploys kube-vip ARP daemonset
- Converts containerlab topology to Kubernetes resources
- Applies topology configuration to cluster
- Waits for services to be ready (180 seconds)
- Configures DNS on each SONiC node via SSH
- Builds the agent and starts it with TLS on port 57400 on each SONiC node
- Creates CRs for the switches
- Displays external IPs for all services

### 4. Access the Lab
After successful deployment, retrieve external IPs:
```bash
# View all services with external IPs
kubectl get -n c9s-clos svc

# SSH into a specific SONiC node (default credentials: admin/admin)
ssh admin@<external-ip>

# Example
ssh admin@172.18.1.15
```

### 5. Cleanup
Tear down the entire lab environment:
```bash
./destroy.sh
```

**What it does**:
- Deletes the `c9s-clos` namespace (all topology resources)
- Deletes the `c9s` namespace (Clabernetes)
- Removes kube-vip configmap, daemonset, and cloud controller
- Cleans up kube-vip RBAC resources
- Removes all related Kubernetes objects
- Removes the local image registry and the lab TLS material (the image build cache stays)
