# How ClusterAid uses Cluster API

ClusterAid uses Cluster API to create and manage AWS, Azure, Hetzner, and
BYOH clusters. During bootstrap, it uses the upstream `clusterctl` Go client to run
`clusterctl move` and transfer management to the target cluster.

The CLI also handles work that Cluster API does not provide: generating KubeAid
configuration, preparing provider infrastructure, rendering a KubeAid Config
repository, bootstrapping the platform, and provisioning generic SSH-only bare
metal through KubeOne. The Local provider does not use Cluster API at all: its
K3D cluster is the user's cluster. That is why it is a separate tool.

## Responsibilities

| Layer | What it owns |
| --- | --- |
| Cluster API | Reconciliation of `Cluster`, control-plane, `MachineDeployment`, `MachinePool`, and provider-specific resources. |
| `clusterctl` | Management-cluster setup, provider lifecycle operations, CAPI template and configuration operations, and moving CAPI resources between management clusters. |
| ClusterAid | Configuration generation, prerequisite infrastructure, bootstrap sequencing, GitOps repository rendering, and the KubeAid platform installation. |

This is reflected in the code:

- `BootstrapCluster` creates the management environment, provisions the target,
  configures the target, and syncs the remaining Argo CD applications.
- `CreateDevEnv` clones `kubeaid-config`, creates the local K3D management
  cluster for CAPI providers, and runs the ClusterAid setup for that cluster.
- `pivotCluster` waits until all CAPI machines are running, then
  `moveClusterAPIObjects` creates the upstream `clusterctl` client and calls
  `Move`.

ClusterAid does not reimplement CAPI reconciliation or `clusterctl move`.

## The K3D pivot

For Cluster API providers, bootstrap works like this:

1. Prepare any prerequisites that CAPI cannot create itself. The Hetzner path
   includes network, SSH, bastion host, VSwitch, Robot operating-system installation,
   storage-plan, and control-plane load-balancer work.
2. Clone the user's KubeAid Config repository and create a local K3D
   management cluster.
3. Install the Cluster API core and provider controllers through ClusterAid's
   management-cluster setup.
4. Render the CAPI and Argo CD configuration into the KubeAid Config
   repository.
5. Let the CAPI provider provision the target cluster.
6. Set up the target cluster, including the Argo CD applications needed before
   the pivot.
7. Call `clusterctl move` to transfer the CAPI resources to the target
   cluster. The target then runs the CAPI controllers that manage those
   resources.

After the move, the target runs the CAPI controllers. The local K3D management
cluster can be removed.

`clusterctl move` also works in the other direction. ClusterAid uses this in
`clusteraid cluster delete main`: it moves the CAPI resources back into K3D,
and the K3D CAPI controllers then delete the target cluster. An operator can do
the same with `clusterctl move` to manage a cluster from a K3D management
cluster again, for example to recover or upgrade a cluster whose own CAPI
controllers are not healthy. ClusterAid has no separate command for that.

## Why this stays outside `clusterctl`

`clusterctl` needs to work for Cluster API users in general. ClusterAid makes
choices that `clusterctl` does not make:

| ClusterAid behavior | Why ClusterAid owns it |
| --- | --- |
| `general.yaml`, `secrets.yaml`, prompts, defaults, validation, and resume behavior | This is ClusterAid's configuration API. |
| Hetzner networks, bastion host, VSwitches, Robot provisioning, and load-balancer preparation | Another CAPH user may use Terraform, Crossplane, existing network infrastructure, or a different bootstrap design. |
| KubeAid Config repository cloning, rendering, commits, pushes, and Git authentication | Cluster API does not require Git or prescribe a repository layout. |
| Argo CD, Sealed Secrets, Cilium, cert-manager, monitoring, storage, backup, and application sync order | These are KubeAid platform components. Other CAPI users may use Flux, another CNI, different secret handling, or no platform layer. |
| KubeOne for generic SSH-only bare metal | This path is intentionally outside Cluster API. |

Putting this in `clusterctl` would make it a ClusterAid installer. Cluster API
maintainers would then have to support ClusterAid's chart selection, GitOps
layout, provider setup, and compatibility rules.

An extension would not change that. ClusterAid would still maintain the
extension, configuration schema, templates, and tests. It makes sense only if
it also solves a problem for Cluster API users who do not use ClusterAid.

## Worker capacity is configured by ClusterAid

Cluster API creates the worker capacity it is given. It does not decide whether
a cluster needs workers. ClusterAid declares that capacity in `general.yaml`.
For Hetzner, each entry in `nodeGroups.hcloud` is one HCloud worker group, and
the KubeAid `capi-cluster` chart renders one `MachineDeployment` per entry.

ClusterAid fills in the HCloud worker groups like this:

- a new pure-HCloud configuration gets a default worker group when no HCloud
  group is configured, so the cluster has workers and not only a control
  plane;
- a hybrid configuration gets no default HCloud worker group, because its
  workers are the bare-metal node group; and
- a resumed configuration keeps every HCloud worker group saved in
  `general.yaml`, so rendering it again does not drop any of them.

Render tests pin the `nodeGroups.hcloud` output with no group and with several
groups. Resume tests cover the hybrid topology and restoring saved HCloud
worker groups. Cluster API owns the next step: reconciling the rendered
`MachineDeployment` resources.

## Upstream work

ClusterAid configuration, chart selection, and bootstrap flow do not belong
in `clusterctl`. A change belongs upstream when it is useful without
ClusterAid:

- defects or unclear behavior in Cluster API, `clusterctl`, or a provider;
- provider validation, readiness, lifecycle, or move behavior with a
general-purpose use case;
- provider templates that do not depend on ClusterAid configuration or chart
  stack; and
- documentation for the disposable management-cluster pattern where it applies
  to more than ClusterAid.

If a change makes sense for an operator without a KubeAid Config repository or
the KubeAid platform, it is an upstream candidate. If it depends on ClusterAid
configuration, GitOps layout, or chart composition, it belongs in ClusterAid.

## Source references

- [`pkg/core/bootstrap_cluster.go`](../../pkg/core/bootstrap_cluster.go)
- [`pkg/core/create_dev_env.go`](../../pkg/core/create_dev_env.go)
- [`pkg/core/setup_cluster.go`](../../pkg/core/setup_cluster.go)
- [`pkg/core/pivot.go`](../../pkg/core/pivot.go)
- [`pkg/core/delete_cluster.go`](../../pkg/core/delete_cluster.go)
- [Recovering from a `clusterctl move` that didn't finish](../operations/clusterctl-move-recovery.md)
- [`pkg/config/prompt/provider_hetzner.go`](../../pkg/config/prompt/provider_hetzner.go)
- [`pkg/config/prompt/resume.go`](../../pkg/config/prompt/resume.go)
- [`pkg/config/prompt/resume_test.go`](../../pkg/config/prompt/resume_test.go)
- [Cluster API: `clusterctl init`](https://cluster-api.sigs.k8s.io/reference/clusterctl/commands/init)
- [Cluster API: `clusterctl move`](https://cluster-api.sigs.k8s.io/reference/clusterctl/commands/move)
