# CBWS cloud controller manager

A Kubernetes [cloud controller manager](https://kubernetes.io/docs/concepts/architecture/cloud-controller/)
for [CBWS](https://cbws.cloud) compute machines.

Status: prototype. The CBWS APIs it uses are `v1alpha1` and can change.

## What it does

It implements the `InstancesV2` interface and runs two controllers:

- **cloud-node** initializes new nodes. It sets the provider ID, the node
  addresses and these labels, and removes the
  `node.cloudprovider.kubernetes.io/uninitialized` taint:
  - `node.kubernetes.io/instance-type`, such as `g4.2`
  - `topology.kubernetes.io/zone`, such as `nl-ein-1`
  - `topology.kubernetes.io/region`, derived from the zone (`nl-ein`) or set
    in the config
- **cloud-node-lifecycle** deletes the Node object when its machine is
  deleted, and marks nodes of stopped or suspended machines as shut down.

Node addresses come from the machine's VPC ports and from the machine itself.
The type depends on the address, not on where it comes from:

| Type | Addresses |
|---|---|
| `InternalIP` | Not routable on the internet: RFC 1918, `100.64.0.0/10`, IPv6 ULA (`fc00::/7`), link-local |
| `ExternalIP` | All other addresses, including a global IPv6 address on a VPC port |
| `Hostname` | The machine's hostname |

It does not implement load balancers or routes, because CBWS has no public API
for them. Use MetalLB, kube-vip or Cilium for `LoadBalancer` services, and a
CNI that does not need cloud routes.

## Provider IDs

Provider IDs have the form `cbws://<project>/<machine>`. Set it on the kubelet
with `--provider-id`, so that the controller finds the machine without
guessing. [`deploy/provider-id.sh`](deploy/provider-id.sh) prints it from the
[metadata service](https://docs.cbws.cloud/compute/metadata/):

```sh
k3s server --disable-cloud-controller \
  --kubelet-arg=cloud-provider=external \
  --kubelet-arg=provider-id=$(./provider-id.sh)
```

A node without a provider ID is looked up as a machine with the node's name in
the configured project, unless `disableNodeNameFallback` is set.

CBWS machines have no labels, so the controller cannot tell the machines of
two clusters apart. Use one project per cluster.

## Clusters with another cloud controller manager

The controller can run next to another cloud controller manager, for example
when only some nodes are CBWS compute machines. Set
`disableNodeNameFallback: true` and give every CBWS node its provider ID on the
kubelet. The controller then:

- initializes and removes only nodes with a `cbws://` provider ID;
- returns an error for nodes of other providers and for nodes without a
  provider ID, so it never changes or deletes them.

Each controller logs errors for the nodes of the other. That is expected.

## Requirements

- **Machine types:** `provider-id.sh` and metadata credentials need the
  [metadata service](https://docs.cbws.cloud/compute/metadata/). The e2e test
  runs on `s2` machine types.
- **Permissions:** the controller's service account needs these permissions
  on the project. `roles/viewer` includes them.
  - `compute.cbws.cloud/Machine/get`
  - `vpc.cbws.cloud/Port/list`

## Install

1. Give the control-plane machines a service account with the permissions
   above.
2. Run the kubelets with `--cloud-provider=external` and a provider ID.
3. Apply the manifest of a release. It uses the image of that release:

   ```sh
   kubectl apply -f https://raw.githubusercontent.com/Marlinc/cbws-cloud-controller-manager/v0.1.0/deploy/cbws-cloud-controller-manager.yaml
   ```

The image is in a public repository of the CBWS registry, so pulling needs no
login. CI publishes it as `:vX.Y.Z` for each release tag, and as `:main` and
`:<commit>` for each commit on `main`. A release tag is never moved.

### Releasing

1. Set the image tag in `deploy/cbws-cloud-controller-manager.yaml` to the new
   version, and merge that to `main`.
2. Tag the head of `main` with the version, such as `v0.1.0`, and push the
   tag.
3. Run the `e2e` workflow on `main` with that version.

The run does all end-to-end tests. Only when they pass, the `publish` job
checks that the tag points at the tested commit and that the manifest uses
the tag's image, and pushes it. Pushing the tag alone does not publish: a tag
push has its own OIDC subject, which the CI service account does not trust.

The controller authenticates through the metadata service of the machine it
runs on. To use a service account key instead, mount it and set
`CBWS_CREDENTIALS` to its path.

### Configuration

Pass a YAML file with `--cloud-config`. All fields are optional.

```yaml
project: my-project       # default: $CBWS_PROJECT, then the metadata service
region: nl-ein            # default: derived from the zone
credentialsFile: /etc/cbws/key.json
disableNodeNameFallback: false  # true: ignore nodes without a cbws:// provider ID
```

## Development

```sh
go test ./...
```

The end-to-end test creates a k3s cluster of two machines in a real CBWS
project, deploys the controller, checks that both nodes are initialized,
deletes the agent machine, and checks that its node is removed. See
[`e2e/k3s_test.go`](e2e/k3s_test.go) for how to run it.
[`TestKubeadm`](e2e/kubeadm_test.go) does the same with a kubeadm cluster: a
control plane from `kubeadm init` and a worker that joins with a bootstrap
token. Set `CBWS_KUBEADM_IMAGE` to an image with kubeadm and the kubelet
installed (`{version}` becomes the Kubernetes version) to skip their
installation.

The [e2e workflow](.github/workflows/e2e.yml) runs it with workload identity
federation. It needs these repository variables:

| Variable | Value |
|---|---|
| `CBWS_PROVIDER` | The workload identity provider |
| `CBWS_SERVICE_ACCOUNT` | The CI service account. It creates and deletes machines, and needs `actAs` on the e2e service account. |
| `CBWS_PROJECT` | The project for the test machines |
| `CBWS_E2E_SERVICE_ACCOUNT` | The service account of the server machine. The controller uses it, so it needs read access to machines and ports. |
| `CBWS_E2E_IMAGE` | The Ubuntu image or image family for the test machines, such as `projects/<project>/families/<family>` |

The `managed-join` job runs [`TestManagedJoin`](e2e/join_test.go). It joins a
machine to an existing kubeadm cluster whose other nodes belong to another
cloud controller manager, runs this controller next to it with
`disableNodeNameFallback`, and checks that it initializes and removes only its
own node. It reaches the cluster through a kubeconfig from
`cbws k8s clusters get-kubeconfig`. Runs are serialized, because they share
the cluster. The `publish` job pushes the image after both e2e jobs pass on
`main`. These jobs need:

| Variable | Value |
|---|---|
| `CBWS_JOIN_PROJECT` | The project of the cluster |
| `CBWS_JOIN_CLUSTER` | The cluster name |
| `CBWS_JOIN_CREATE_METADATA` | Optional `key=value[,key=value]` pairs sent with `CreateMachine` |
| `CBWS_JOIN_IMAGE` | Optional image with kubeadm and the kubelet installed. `{version}` becomes the cluster version, such as `v1.35.6`. Without it, the test installs them on `CBWS_E2E_IMAGE`. |
| `CBWS_REGISTRY_IMAGE` | Image to push, such as `<registry>/<project>/<repository>/cbws-cloud-controller-manager` |

On the join project, the CI service account needs `roles/owner`,
`services/k8s.cbws.cloud/roles/cluster-admin-access` and
`services/registry.cbws.cloud/roles/writer`.

## License

Apache-2.0
