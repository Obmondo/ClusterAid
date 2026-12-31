# Upgrading Kubernetes on cloud clusters

This page covers clusters that Cluster API runs: AWS, Azure, Hetzner and BYOH.
For the others:

| Cluster | How to upgrade |
|---|---|
| EKS (`cloud.aws.eks: true`) or AKS (`cloud.azure.aks: true`) | Through kubeaid-config, see [EKS and AKS](#eks-and-aks) |
| Bare metal (KubeOne) | [Upgrading a bare-metal cluster](upgrade-bare-metal.md) |
| Local k0s | `cluster upgrade` upgrades k0s in place, see [Local k0s: Upgrade](../setup/local-k0s.md#6-upgrade) |
| Local K3D | Not supported. Delete the cluster and bootstrap it again at the new version |

> [!IMPORTANT]
> On self-managed AWS and Azure, `cluster upgrade` needs a clusteraid release
> newer than `v0.35.0`. Upgrades on Hetzner are still in progress and not ready
> for general use.

## What you change

The upgrade is driven by `general.yaml`. `cluster upgrade` has no version flag:
it upgrades to `cluster.k8sVersion`, and to the machine image set for the
provider.

| Provider | Kubernetes version | Machine image |
|---|---|---|
| AWS | `cluster.k8sVersion` | `cloud.aws.controlPlane.ami.id`, and `ami.id` of each group in `cloud.aws.nodeGroups`. Build [AMIs with the new version](../setup/aws.md#machine-images) first |
| Azure | `cluster.k8sVersion` | `cloud.azure.canonicalUbuntuImage.offer` |
| Hetzner | `cluster.k8sVersion` | `cloud.hetzner.hcloud.imageName` for HCloud servers, `cloud.hetzner.bareMetal.installImage.imagePath` for a bare metal control plane |
| BYOH | `cluster.k8sVersion`, a version Platform9 has a bundle for | None. BYOH installs the version's bundle on each server |

Go up one minor version at a time, for example from `v1.35.6` to `v1.36.5`.
Patch upgrades within a minor are fine too. Cluster API refuses a jump of two
minors: the control plane sync fails with `cannot update Kubernetes version`.
Which versions clusteraid accepts is in
[Kubernetes version support](../reference/kubernetes-version-support.md).

## Before you start

Check the new configuration and the cluster:

```sh
clusteraid config check
clusteraid cluster status
```

`config check` validates `general.yaml` and both kubeaid-config keys without
changing anything. `cluster status` shows the nodes, the Argo CD apps and the
certificates. Start from a cluster whose nodes are `Ready` and whose apps are
`Synced` and `Healthy`, so that anything wrong afterwards comes from the upgrade.

If the cluster has disaster recovery, check that the last backups worked:

```sh
clusteraid backup status
```

If you bootstrapped with `--skip-clusterctl-move`, Cluster API still runs in the
K3D management cluster, and `cluster upgrade` talks to it. It has to be running.

## Run the upgrade

```sh
clusteraid cluster upgrade
```

> [!IMPORTANT]
> It starts at once, without a question. On AWS, Azure and Hetzner it doesn't
> compare versions either: run at the version the cluster already has, it still
> replaces every machine.

Its own flag is `--skip-pr-workflow`, which pushes the change straight to the
default branch instead of opening a pull request. All flags are in the
[CLI reference](../reference/cli-reference.md).

### 1. The values change goes through a pull request

clusteraid writes the new version, and the new machine image, into
`k8s/<cluster>/argocd-apps/values-capi-cluster.yaml` in kubeaid-config:
`global.kubernetes.version`, plus the image field for your provider. It commits
that on the branch `kubeaid-<folder>-upgrade`, where `<folder>` is the cluster's
folder under `k8s/`, and pushes it.

On GitHub, clusteraid logs in as the clusteraid GitHub App with a device code
(enter it at `github.com/login/device`), opens the pull request and merges it.
When it can't, for example when the branch needs a review, and on GitLab, Gitea
or another server, it prints a link: merge the pull request with a merge
commit, then press ENTER. It checks that its commit is on the default branch
and asks again if it isn't. A squash or rebase merge is found by comparing the
files instead, which fails if someone changed them on the default branch
since. Nothing changes in the cluster until the pull request is merged.

The upgrade doesn't update `clusteraid.general.yaml`, the copy of your
`general.yaml` in kubeaid-config. The next `cluster bootstrap` does. Until
then, keep your own `general.yaml`: the copy has the old version.

### 2. The control plane is replaced

Machine templates can't be changed in place, so clusteraid deletes the control
plane's machine template (`AWSMachineTemplate`, `AzureMachineTemplate`,
`HCloudMachineTemplate` or `HetznerBareMetalMachineTemplate`) and creates it
again with the new image. It then syncs the `KubeadmControlPlane` from the
`capi-cluster` Argo CD app, which carries the new version, and starts a
rollout. Cluster API replaces the control plane machines one at a time with
new ones at the new version.

BYOH has no machine template to recreate: the version change alone makes
Cluster API replace the machines, so clusteraid starts no rollout itself.

### 3. Each node group is replaced

For each node group in `general.yaml`, in order, clusteraid does the same: it
recreates the machine template, syncs the node group's `KubeadmConfigTemplate`
and `MachineDeployment`, and starts a rollout. Cluster API replaces the
group's machines with new ones.

On Hetzner this covers the HCloud groups, not the dedicated-server workers
(`nodeGroups.bareMetal`). Those are single `Machine` objects, with no
`MachineDeployment` to roll.

On AWS you upgrade the workers in kubeaid-config, once the control plane is
done. See [AWS workers](#aws-workers).

Every machine is replaced, not updated in place. On Hetzner bare metal that
means each control plane server is reinstalled with the image in `imagePath`.

### Waiting

What `cluster upgrade` waits for depends on the provider:

- Azure and Hetzner: it starts the control plane rollout and then each node
  group's rollout, and exits once they're started. It doesn't wait for the new
  machines.
- AWS: it starts the control plane rollout, then stops at the first node group
  after 30 minutes, with `ArgoCD App capi-cluster didn't get synced`. Don't run
  it again, because that replaces the control plane a second time. Go on with
  the [AWS workers](#aws-workers).
- BYOH: it waits for the control plane to finish before it starts the first
  node group, and for each node group before the next one, up to 90 minutes
  each. BYOH resets each server and installs the new version on it. A control
  plane with fewer than 3 nodes needs a spare server. See
  [BYOH setup](../setup/byoh.md#upgrading).

## Watch the rollout

Use the cluster's kubeconfig, or the management cluster's if you skipped the
pivot:

```sh
export KUBECONFIG=~/.config/clusteraid/<cluster>/kubeconfigs/main.yaml
kubectl -n capi-cluster get kubeadmcontrolplane,machinedeployments
kubectl -n capi-cluster get machines -w
```

The rollout is done when every Machine shows the new version and is `Running`,
and the old ones are gone. Then check the cluster again:

```sh
clusteraid cluster status
kubectl get nodes
```

Every node should be `Ready` at the new version. On AWS that's the control
plane first, and the workers after the next section.

## AWS workers

Do this on a self-managed AWS cluster when `cluster upgrade` has stopped and
every control plane machine is `Running` at the new version. Don't leave it for
later: until it's done, a new worker can start from the control plane's image.

1. In `k8s/<cluster>/argocd-apps/values-capi-cluster.yaml` in kubeaid-config, set
   `ami.id` of each group under `aws.nodeGroups` to the
   [AMI you built](../setup/aws.md#machine-images) for its machine type, and merge
   the change. `cluster upgrade` wrote the control plane's AMI there, which is an
   Arm image by default, while the workers are x86.
2. Delete the machine template of each group. It can't be changed in place:

   ```sh
   kubectl -n capi-cluster delete awsmachinetemplates <cluster>-<group>
   ```

3. In Argo CD, read the diff of the `capi-cluster` app and sync it. That creates
   the templates again with the new AMIs, and Cluster API replaces the workers.

Then [watch the rollout](#watch-the-rollout) as before.

## If it stops halfway

Find out how far it got:

- The machines are rolling: let Cluster API finish. It carries on without
  clusteraid. On Azure and Hetzner nothing needs running again once clusteraid
  has started the rollout of every node group. On AWS go on with the
  [AWS workers](#aws-workers) once the control plane is done. BYOH starts the node
  groups one after the other, so if clusteraid stopped before the last one, run
  `clusteraid cluster upgrade` again. Servers already at the new version are
  left alone.
- clusteraid stopped while it waited for the pull request, or before the
  rollouts started: merge the pull request if it isn't merged yet, then run
  `clusteraid cluster upgrade` again. The values file already has the new
  version, so nothing is pushed, and clusteraid goes on to the rollouts. On
  AWS, Azure and Hetzner a second run starts new rollouts, so machines already
  at the new version are replaced again.
- A run stops with `retrieving the current` and a machine template's name: an
  earlier run was interrupted after it deleted the template and before it
  created the new one. Sync the `capi-cluster` app in Argo CD, which creates it
  from kubeaid-config, then run the upgrade again.
- BYOH stopped waiting for a rollout after 90 minutes: Cluster API is still
  working on it. Check the machines and the agent log on the server
  (`/var/log/pf9/byoh/byoh-agent.log`). Once that rollout is done, run the
  upgrade again for the remaining node groups.

A machine that stays in `Provisioning` or `Deleting` is a Cluster API problem.
Its events say why:

```sh
kubectl -n capi-cluster describe machine <name>
```

## EKS and AKS

`cluster upgrade` refuses EKS and AKS clusters. The cloud runs their control
plane, and Cluster API upgrades it when the version changes:

1. In kubeaid-config, set `global.kubernetes.version` in
   `k8s/<cluster>/argocd-apps/values-capi-cluster.yaml` and merge the change.
2. Sync the `capi-cluster` app in Argo CD. It doesn't sync on its own.

AWS or Azure then upgrades the control plane, and Cluster API rolls the node
groups (EKS) or agent pools (AKS). Also set `cluster.k8sVersion` in
`general.yaml` to the same version, so later commands read the right one.
