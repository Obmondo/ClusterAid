# How ClusterAid uses Cluster API

Cluster API already creates, upgrades and repairs clusters on most clouds, so
ClusterAid doesn't try to. On AWS, Azure, Hetzner and BYOH it writes the
Cluster API objects and lets Cluster API create the machines.

That leaves the work around it, which Cluster API doesn't do: asking what you
want, preparing the network at Hetzner, writing everything to Git, and
installing Argo CD and the platform apps. ClusterAid is that part.

If you have a management cluster already and only want machines from it, you
don't need ClusterAid. Use `clusterctl`.

Two providers don't use Cluster API. Generic bare metal goes through KubeOne
over SSH, and with Local the K3D or k0s cluster is your cluster.

This page is about where the line between the tools is, and why it's there. For
the whole system, read [How clusteraid works](architecture.md).

## Who does what

| Layer | What it owns |
| --- | --- |
| Cluster API | Creates and updates the machines behind the `Cluster`, control plane, `MachineDeployment`, `MachinePool` and provider-specific objects. |
| `clusterctl` | Sets up management clusters, installs and upgrades providers, renders cluster templates, and moves the objects from one management cluster to another. |
| ClusterAid | Writes the configuration, creates what Cluster API needs to exist first, runs the steps in order, fills the Git repository, and installs the KubeAid apps. |

In the code:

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
   includes network, SSH key, NAT gateway, vSwitch and control-plane load-balancer
   work, and booting Robot servers into the rescue system to plan their storage.
2. Clone the user's `kubeaid-config` repository and create a local K3D
   management cluster.
3. Render the CAPI and Argo CD configuration into `kubeaid-config` and push it.
4. Install Argo CD in the K3D cluster, and through it the Cluster API core and
   provider controllers.
5. Let the CAPI provider provision the target cluster.
6. Set up the target cluster, including the Argo CD applications needed before
   the pivot.
7. Call `clusterctl move` to transfer the CAPI resources to the target
   cluster. The target then runs the CAPI controllers that manage those
   resources.

The local K3D management cluster can then be removed.

`clusterctl move` also works in the other direction. ClusterAid uses this in
`clusteraid cluster delete main`: it moves the CAPI resources back into K3D,
and the K3D CAPI controllers then delete the target cluster. An operator can do
the same with `clusterctl move` to manage a cluster from a K3D management
cluster again. Do that only while the cluster is healthy: Cluster API expects
that no upgrade, scaling or machine replacement is running during a move.
ClusterAid has no separate command for it.

## Why this stays outside `clusterctl`

`clusterctl` needs to work for Cluster API users in general. ClusterAid makes
choices that `clusterctl` does not make:

| ClusterAid behavior | Why ClusterAid owns it |
| --- | --- |
| `general.yaml`, `secrets.yaml`, prompts, defaults, validation, and resume behavior | This is ClusterAid's configuration API. |
| Hetzner networks, NAT gateway, vSwitch, Robot server preparation, and load-balancer preparation | Another CAPH user may use Terraform, Crossplane, existing network infrastructure, or a different bootstrap design. |
| `kubeaid-config` cloning, rendering, commits, pushes, and Git authentication | Cluster API does not require Git or prescribe a repository layout. |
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

If a change makes sense for an operator without a `kubeaid-config` repository or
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
