# capi-k3k

A Cluster API provider for [K3k](https://github.com/rancher/k3k).

## Description

This project allows the provisioning and management of K3k clusters using [CAPI](https://cluster-api.sigs.k8s.io).

## Getting Started

### Prerequisites

The following specify the minimum version requirement of each component:

- Go v1.27
- Docker v24
- Access to a Kubernetes cluster v1.25
- Tilt v0.33.11
- Helm v3.12.0

### Run from development branch

Follow the [upstream docs](https://cluster-api.sigs.k8s.io/developer/tilt) to run the project locally. The basic steps:

#### Install [Tilt](https://tilt.dev)

#### Deploy a Kubernetes cluster

Any cluster should work. For quick local tests, Kind and K3d are recommended.

#### Create a local Docker container registry

This is necessary to avoid pushing to a remote repo frequently.

For K3d:

```bash
k3d registry create --port 51111 # Or use a different port.
```

#### Create a cluster using the registry

```bash
k3d cluster create --registry-use $CONTAINER_NAME:$PORT
```


#### Clone the upstream [CAPI](https://github.com/kubernetes-sigs/cluster-api) project

In your local copy of the project, paste the following into `tilt-settings.yaml`:

```yaml
provider_repos:
  - ../cluster-api-provider-k3k
enable_providers:
  - k3k
allowed_contexts:
  - k3d-k3s-default
kustomize_substitutions:
  CLUSTER_TOPOLOGY: "true"
```

The last two lines are only necessary if testing using cluster classes.

Some notes:

- The above assumes that the upstream CAPI project is in the same folder as the cluster-api-provider-k3k project. If
  that isn't true, adjust the path in `provider_repos`.
- `allowed_contexts` controls which kubeconfig contexts Tilt is able to use to deploy resources.
  This needs to point to a context for an admin account on the cluster. You may need to change this value depending on
  your current kubeconfig contents.

#### In the local copy of the CAPI upstream project, run Tilt

```bash
export IMG="$CONTAINER_NAME:$PORT/controller:latest"
tilt up
```

Most code changes will cause Tilt to automatically rebuild the Go binary, rebuild the Docker image
and push it to the local registry.
However, if you are changing values related to RBAC configuration or CRD fields, you may need to do the following:

- Stop Tilt
- In this project's repo, regenerate the CRDs and manifests (`make generate && make manifests`)
- Start Tilt again

## Usage

The spec of a `K3kControlPlane` embeds the spec of a K3k [Cluster](https://github.com/rancher/k3k/blob/main/docs/crds/crds.md),
so all the K3k options are available: `mode`, `servers`, `expose`, `persistence`, `sync` and so on.
The [cluster templates](./templates) and the [samples](./config/samples) show how to use them.

If K3k is not installed in the host cluster, the provider installs the latest stable release of the
[K3k chart](https://github.com/rancher/k3k/tree/main/charts/k3k). The API follows the `main` branch of K3k, so a
field can be newer than the K3k release running in the host cluster: such a field is dropped by the host cluster.

### Hosted Control Plane (HCP) mode

In `hcp` mode K3k only runs the K3s servers in the host cluster. It does not create any agent: the worker nodes are
external machines that join the cluster with the K3s installer. This mode needs K3k v1.2.0 or later.

The external nodes have to reach the API server, so expose it with `expose.nodePort` and set an address of the host
cluster nodes in `tlsSANs`, or use `expose.loadBalancer`.

The `hcp` cluster template uses a NodePort:

```bash
export CONTROL_PLANE_ENDPOINT_HOST=<address of a node of the host cluster>

clusterctl generate cluster my-hcp --kubernetes-version v1.35.0 \
  --from templates/cluster-template-hcp.yaml | kubectl apply -f -
```

Once the cluster is provisioned you can join a worker node:

1. Get the URL of the API server from the management cluster:

    ```bash
    kubectl get clusters.cluster.x-k8s.io my-hcp \
      -o jsonpath='https://{.spec.controlPlaneEndpoint.host}:{.spec.controlPlaneEndpoint.port}'
    ```

2. Get the token from the host cluster. The K3k cluster is in the `k3k-<control plane name>` namespace, unless
   `hostTargetNamespace` is set:

    ```bash
    K3K_CLUSTER=$(kubectl get clusters.k3k.io -n k3k-my-hcp -o jsonpath='{.items[0].metadata.name}')
    kubectl get secret -n k3k-my-hcp "k3k-${K3K_CLUSTER}-token" -o jsonpath='{.data.token}' | base64 -d
    ```

3. On the worker node, install K3s with the version of the servers:

    ```bash
    curl -sfL https://get.k3s.io | INSTALL_K3S_VERSION=v1.35.0+k3s1 K3S_URL=<url> K3S_TOKEN=<token> sh -
    ```

## Project Distribution

TODO: This project is in an unreleased, alpha state. As of now, there are no releases, or a supported way to install the
project other than the dev setup documented above.

## Contributing

All changes should have an issue attached to them, and should have tests (where appropriate).

## License

Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
