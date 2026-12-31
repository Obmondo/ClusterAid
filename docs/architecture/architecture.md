# How clusteraid works

clusteraid is a command-line tool that builds a Kubernetes cluster and then
leaves. What stays behind is an ordinary cluster and a folder in your own Git
repository that describes it. Argo CD, in the cluster, compares the two and
installs the difference when you sync.

This page explains how that works and why it was built this way. It's for
people who operate clusteraid and want to know what it does to their cloud
account, and for people who change its code. To use the CLI, start with the
[README](../../README.md) and the [setup guides](../setup/README.md).
For the boundary between ClusterAid, Cluster API, and `clusterctl`, see
[How ClusterAid uses Cluster API](why-clusteraid-builds-on-cluster-api.md).

## Contents

1. [The short version](#the-short-version)
2. [Why it works this way](#why-it-works-this-way)
3. [What happens when something goes wrong](#what-happens-when-something-goes-wrong)
4. [Terms used here](#terms-used-here)
5. [What runs where](#what-runs-where)
6. [Bootstrap, step by step](#bootstrap-step-by-step)
7. [The pull request workflow](#the-pull-request-workflow)
8. [Providers](#providers)
9. [Configuration](#configuration)
10. [What clusteraid writes to kubeaid-config](#what-clusteraid-writes-to-kubeaid-config)
11. [Secrets and cloud access](#secrets-and-cloud-access)
12. [Commands after bootstrap](#commands-after-bootstrap)
13. [Code map](#code-map)
14. [Related documents](#related-documents)

## The short version

You run `clusteraid config generate`, answer some questions, and get
`general.yaml` and `secrets.yaml`. You run `clusteraid cluster bootstrap`.
clusteraid then:

1. Starts a small temporary Kubernetes cluster in Docker on your machine, the
   management cluster.
2. Writes the description of your cluster into your `kubeaid-config` Git
   repository.
3. Lets [Cluster API](https://cluster-api.sigs.k8s.io/), running in the
   management cluster, create the real cluster in your cloud.
4. Installs Argo CD in the new cluster, pointed at `kubeaid-config`.
5. Moves the Cluster API objects into the new cluster, so it manages itself
   and the temporary cluster is no longer needed, then waits until every
   Argo CD application is in sync.

From then on you change the cluster in `kubeaid-config` and sync the app in
Argo CD. If `general.yaml` has a field for a setting, change it there and run
bootstrap again. Bootstrap writes these files from `general.yaml`, so its next
run overwrites edits you made to them by hand.

```mermaid
flowchart TB
  cli["clusteraid<br/>on your machine"]:::cli
  mgmt["Management cluster<br/>K3D in Docker, temporary"]
  config[("kubeaid-config<br/>your repository")]:::repo
  kubeaid[("KubeAid<br/>Helm charts")]:::repo
  main["Main cluster, in your cloud<br/>Argo CD, Cilium, cert-manager, ..."]:::good

  cli -->|"1. starts"| mgmt
  cli -->|"2. commits the config"| config
  mgmt -->|"3. Cluster API creates it"| main
  config -->|"4. Argo CD syncs"| main
  kubeaid -->|"charts"| main
  mgmt -.->|"5. Cluster API moves in"| main
  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef repo fill:#fffbeb,stroke:#d97706,color:#451a03
  classDef good fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,color:#052e16
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
```

Some providers skip parts of this. Local has no separate cluster to create:
the K3D cluster, or k0s on your Linux machine, is the cluster. Bare metal with
KubeOne has no management cluster. See [Providers](#providers).

## Why it works this way

Most of the design follows from a few choices. Each one costs something.

### Git holds the configuration

clusteraid could install the apps straight into the cluster, which would be
quicker. It writes them to `kubeaid-config` first and lets Argo CD install
them. You can then review a change before it happens, see who made it, and
read what a cluster runs without having access to it.

The price is a slower first run and more to set up: a repository, two deploy
keys and a pull request before there's a cluster to look at.

### Merging doesn't change the cluster

After bootstrap, only the `secrets` app syncs by itself. For every other app,
Argo CD shows what a merged change would do and waits for you to sync it. You
pick the moment a CNI upgrade or a new control plane version rolls out.

It also means that a merged change can sit there unapplied. `cluster status`
lists the apps that are out of sync.

### The first cluster is temporary

Cluster API creates clusters, but it has to run in one. Many setups keep a
permanent management cluster for that, which then needs its own upgrades,
backups and access control. clusteraid starts one in Docker, uses it to create
yours, and moves Cluster API across. Once you
[delete that first cluster](#the-pivot), nothing is left over to look after.

In exchange, each cluster looks after itself. If its own Cluster API breaks,
there is no second cluster to repair it from. While the cluster is healthy, you
can move Cluster API back to a K3D cluster, see
[How ClusterAid uses Cluster API](why-clusteraid-builds-on-cluster-api.md#the-k3d-pivot).

### Existing tools do the hard parts

Cluster API creates the machines, `clusterctl` moves the objects, KubeOne
handles generic bare metal, k0sctl installs k0s and Argo CD installs apps.
clusteraid puts them in order and writes their configuration. After bootstrap
their own documentation applies to your cluster, and you can use `kubectl`,
`clusterctl` and the Argo CD UI on it.

They're compiled into the binary, so there's nothing to install and everyone
on the same release runs the same versions. A fix in one of them reaches you with a new clusteraid
release.

### A run can be repeated

Creating a cluster depends on cloud quotas, DNS and somebody else's API, so a
bootstrap will stop halfway sometimes. A second run looks at what's already
there and goes on from it, so after you fix the cause you run the same command
again. [Before you run bootstrap again](#before-you-run-bootstrap-again) on a
cluster that already works, check a few things.

### Rules the code keeps

If you change clusteraid, keep these true:

- The Git keys are checked before anything is created.
- Secrets never go to Git unencrypted.
- clusteraid only writes to `k8s/<cluster>/` in kubeaid-config, so clusters can
  share a repository.
- It doesn't push to the default branch unless `--skip-pr-workflow` is set. The
  one exception is an empty first commit in an empty repository.
- It never gives Argo CD's deploy key write access.
- A half-finished pivot stops the run. clusteraid doesn't guess which cluster
  owns the machines.

## What happens when something goes wrong

| If | Then |
|---|---|
| Bootstrap stops partway | Fix the cause and run it again. Until you do, or delete the cluster, the cloud resources it made are still there and cost money |
| Your machine dies before the pivot | The temporary cluster was on it, and with it the Cluster API objects. If Docker brings the K3D cluster back, run bootstrap again. If the machine is gone, remove the cloud resources by hand. The guides for [Hetzner](../setup/hetzner.md#delete-the-cluster), [AWS](../setup/aws.md#delete-the-cluster) and [Azure](../setup/azure.md#delete-the-cluster) list them |
| Your machine dies after the pivot | The cluster doesn't notice. What you need from the machine is `secrets.yaml`, `kubeconfigs/main.yaml` and the SSH keys, so keep a copy in a password store. Without `main.yaml`, the next bootstrap builds a new cluster, and on Hetzner bare metal it wipes your servers for that |
| Your Git server is down | The cluster keeps running what it has. Argo CD can't fetch new changes until it's back |
| Someone changes an app with `kubectl` | Argo CD shows the app as out of sync, and the next sync of it puts the version from Git back. In the `secrets` app that happens by itself |
| You lose the Sealed Secrets private key | Nobody can decrypt the files in Git. Restore the key from [its backup](#secrets-and-cloud-access), or seal the secrets again from `secrets.yaml` |
| etcd loses its quorum | On Hetzner, `cluster recover --kind control-plane` [restores it from a snapshot](../operations/recover-control-plane.md). The snapshots come from KubeAid's [`etcd-backup`](https://github.com/Obmondo/KubeAid/tree/master/argocd-helm-charts/etcd-backup) chart, which you add yourself, so do that early |
| The whole cluster is lost | `cluster recover` [builds it again](../operations/rebuild-a-cluster.md) from kubeaid-config and the backups, on AWS, EKS, self-managed Azure and Hetzner. It needs `cloud.disasterRecovery` to have been set up before |
| You stop using clusteraid | The cluster keeps working. Argo CD still reads your repository, and you make changes there by hand |

## Terms used here

| Term | Meaning |
|---|---|
| KubeAid | Obmondo's [repository of Helm charts](https://github.com/Obmondo/KubeAid) and Argo CD apps. clusteraid installs a pinned version of it, set in `forkURLs.kubeaid.version`. |
| kubeaid-config | Your own Git repository. clusteraid writes each cluster's configuration to `k8s/<cluster>/` in it, and Argo CD reads it from there. |
| Management cluster | A K3D cluster (K3s in Docker) that clusteraid starts on your machine. It runs Cluster API, which creates the real cluster. |
| Main cluster | The cluster you asked for, the one that runs your workloads. |
| Cluster API (CAPI) | A Kubernetes project that creates and upgrades clusters from Kubernetes objects. Each cloud has its own provider: CAPA for AWS, CAPZ for Azure, CAPH for Hetzner. |
| Pivot | Moving the Cluster API objects from the management cluster into the main cluster with `clusterctl move`. After it, the main cluster manages its own machines. |
| App of apps | One Argo CD Application, `root`, whose job is to create the other Applications. |
| Sealed Secret | A Kubernetes Secret encrypted with the public key of the cluster's [Sealed Secrets](https://github.com/bitnami/sealed-secrets) controller, so it's safe to commit to Git. Only that controller can decrypt it. |
| Deploy key | An SSH key that gives access to one Git repository. clusteraid uses two for kubeaid-config: a read-only one for Argo CD and one that can push. |

## What runs where

clusteraid is one Go binary. Cluster API, `clusterctl`, Helm, KubeOne,
k0sctl, the Argo CD client and the cloud SDKs are compiled into it, so there's
nothing else to install except Docker, which runs the K3D cluster and the
kube-prometheus build. Only bare metal and Local k0s run without Docker, and
only with `--skip-monitoring-setup`.
`cluster test` also needs the Cilium CLI in your `PATH`, under the name
`cilium-cli`. It installs as `cilium`, so add a symlink.

| Component | Where it runs | What it does |
|---|---|---|
| `clusteraid` | Your machine | Asks the setup questions, renders the cluster's configuration, pushes it to kubeaid-config, and drives the management cluster, Cluster API and Argo CD. |
| Management cluster | Docker on your machine | Runs Argo CD, Cluster API and its cloud provider for the length of a bootstrap. On Local it's your actual cluster, and with k0s it isn't in Docker but on the machine itself. |
| `kubeaid-storagectl` | Each Hetzner bare metal server | Partitions disks and creates the ZFS pool and Ceph partition, following a storage plan it makes on the server itself. A second, small binary. |
| Argo CD | The management cluster, then the main cluster | Compares kubeaid-config with the cluster it runs in, and installs the difference when an app is synced. |

A run keeps its files in the cluster's config directory, by default
`~/.config/clusteraid/<cluster>/`:

| Path | Contents |
|---|---|
| `configs/general.yaml`, `configs/secrets.yaml` | The two config files |
| `kubeconfigs/management/host.yaml` | Kubeconfig of the management cluster (on Local, of your cluster) |
| `k3d.config.yaml`, `k0sctl.yaml` | The K3D config, or on Local k0s the k0sctl config |
| `kubeconfigs/main.yaml` | Kubeconfig of the main cluster |
| `workspace/` | Clones of KubeAid and kubeaid-config, and the SSH `known_hosts` file |
| `logs/` | One log file per run |

With `--configs-directory`, the config files sit directly in that directory
and the rest of the layout goes under it.

## Bootstrap, step by step

`clusteraid cluster bootstrap` runs
[`BootstrapCluster`](../../pkg/core/bootstrap_cluster.go). The CLI numbers
each step, like `[3/6] Creating management cluster`. How many there are
depends on the provider and the options; this is what each one does.

```mermaid
flowchart LR
  subgraph prepare ["Prepare"]
    direction TB
    s1["1 · Check access<br/>to kubeaid-config and<br/>the KubeAid version"]
    hz["Hetzner only:<br/>network, NAT gateway,<br/>scan bare metal disks"]:::opt
    s1 --> hz
  end

  subgraph build ["Build"]
    direction TB
    s2["2 · Start the<br/>management cluster"]
    s3["3 · Cluster API creates<br/>the main cluster"]
    s4["4 · Sealed Secrets and<br/>Argo CD on the main cluster"]
    s2 --> s3 --> s4
  end

  subgraph handover ["Hand over"]
    direction TB
    pv["Pivot:<br/>clusterctl move"]:::cli
    s5["5 · Sync every<br/>Argo CD app"]
    bk["With backups set up:<br/>first backups"]:::opt
    pv --> s5 --> bk
  end

  prepare --> build --> handover
  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef opt fill:#ffffff,stroke:#94a3b8,stroke-dasharray:5 4,color:#334155
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
  classDef group fill:transparent,stroke:#94a3b8
  class prepare,build,handover group
```

### 1. Check access to kubeaid-config

Before it creates anything, clusteraid checks that Argo CD's deploy key can
read kubeaid-config and that the push key (or your SSH agent) can push to it.
Nothing is pushed by this check. It runs first because every later step depends
on Git, and finding a missing key after the cloud resources exist leaves you
paying for half a cluster. Argo CD's key is stored in the cluster, so it
should be read-only. On github.com, clusteraid fixes what it can through the
GitHub App: it adds a key the repository refuses and checks again, and makes
an Argo CD key that can push read-only. Elsewhere, or when that fails,
bootstrap stops with the key to add, or warns that Argo CD's key can push. See
[Git and SSH keys](../setup/git-ssh-keys.md).

It then clones KubeAid at the version in `forkURLs.kubeaid.version`, and stops
if this clusteraid can't work with that version.

`clusteraid config check` runs the key check, the config validation and the
Docker check on their own, without creating anything. Run it before you
bootstrap: on Hetzner, bootstrap gets to the Docker check only after it has
created what the next section lists. It works in CI too.

### Hetzner infrastructure

Only Hetzner has this step. AWS and Azure resources are created by Cluster API
(and Crossplane on Azure) once the management cluster runs. Hetzner's bare
metal servers can't be created that way, and there is no Crossplane provider
for the Robot API, so clusteraid creates the pieces itself: SSH keys, the
HCloud network or vSwitch, and a NAT gateway (not for a single public control
plane node). For a VPN cluster, or one joining a VPN cluster's network, it
also creates the control plane load balancer and waits for you to add its DNS
records; otherwise Cluster API creates the load balancer later. Bare metal
servers are booted into rescue mode so clusteraid can scan their disks, pick
the ones for the OS and show you the storage layout to approve. Cluster API
installs the OS later, and each server then plans its own ZFS pool and Ceph
partition. See [Bare metal provisioning](bare-metal-provisioning.md).

### 2. Create the management cluster

[`CreateDevEnv`](../../pkg/core/create_dev_env.go) checks Docker, clones
kubeaid-config, starts the K3D cluster and calls
[`SetupCluster`](../../pkg/core/setup_cluster.go) on it. On AWS it first
creates the IAM roles with a CloudFormation stack.

`SetupCluster` does the same work on any cluster it's given:

1. Clones KubeAid at the version in `forkURLs.kubeaid.version`.
2. Installs the Sealed Secrets controller.
3. Renders the cluster's configuration into the kubeaid-config clone and
   pushes it, through a pull request unless `--skip-pr-workflow` is set. See
   [The pull request workflow](#the-pull-request-workflow).
4. Installs Argo CD and syncs the `root`, `secrets` and `cert-manager` apps.
5. On Azure (not AKS), installs Crossplane, which creates the resource group, the
   storage account that serves the OIDC issuer documents for Workload Identity,
   and the `capi` identity with its role assignments. CAPZ creates the network
   later.
6. Syncs the Cluster API operator and the cloud's Cluster API provider.
7. On the management cluster only, syncs the `capi-cluster` app.

That last step is what starts the real cluster. The `capi-cluster` app holds
the Cluster API objects (a `Cluster`, its control plane and machine
deployments), and Cluster API reacts to them by creating machines in the cloud.

### 3. Provision the main cluster

On Hetzner with a bare metal control plane behind a failover IP, clusteraid
first points the failover IP at the first control plane server. Then it
waits until Cluster API reports a reachable control plane and at
least one worker, then saves the new cluster's kubeconfig. It waits for the
control plane nodes' networking (Cilium) and, if the cluster has worker
groups, for a worker to become ready.

On EKS and AKS the cloud runs the control plane and its own network plugin is
turned off, so clusteraid installs Cilium directly with Helm
(`installCiliumOnManagedCluster`). Argo CD takes over that install later.

### 4. Set up the main cluster

`SetupCluster` runs again, this time on the main cluster. One difference
matters: before Sealed Secrets starts there, clusteraid copies the
management cluster's Sealed Secrets keys into it. The Sealed Secrets in
kubeaid-config were encrypted for the management cluster, so the main cluster
needs the same keys to decrypt them.

### The pivot

Until now the management cluster owns the Cluster API objects. If your laptop
went away, nothing would manage the main cluster's machines. The pivot moves
those objects into the main cluster with `clusterctl move`, so the cluster
manages its own machines from then on.

```mermaid
flowchart LR
  subgraph before ["Before the pivot"]
    direction TB
    b1["<b>Management cluster</b><br/>Cluster API<br/>Cluster objects"]:::cli
    b2["<b>Main cluster</b><br/>nodes and workloads"]
    b1 -->|manages| b2
  end

  subgraph after ["After the pivot"]
    direction TB
    a1["<b>Management cluster</b><br/>not needed any more"]:::muted
    a2["<b>Main cluster</b><br/>Cluster API, Cluster objects,<br/>nodes and workloads"]:::cli
    a1 ~~~ a2
  end

  before ==>|"clusterctl move"| after
  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef muted fill:#f8fafc,stroke:#cbd5e1,color:#64748b
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
  classDef group fill:transparent,stroke:#94a3b8
  class before,after group
```

Before the move, on AWS (not EKS), clusteraid replaces the static
credentials the Cluster API AWS controller started with: from then on the
controller uses the control plane nodes' IAM instance profile from the
CloudFormation stack. EKS has no control plane nodes to take that role, so
there the controller keeps the credentials. Then it
waits for every machine to be running, and moves.

The K3D cluster keeps running on your machine, with a copy of the main
cluster's Sealed Secrets keys in it. When bootstrap is done, delete it with
`clusteraid cluster delete management`. If you need one later, for example for
`cluster delete main`, `clusteraid devenv create` makes a new one.

### Before you run bootstrap again

A bootstrap that stopped halfway can be run again. clusteraid checks where
the Cluster API objects are and goes on from there. It stops with an
explanation when a pivot is half done (the cluster is paused in the main
cluster, or active in both clusters), or when a cluster that could hold the
objects doesn't answer. See
[Recovering from a clusterctl move that didn't finish](../operations/clusterctl-move-recovery.md).

You also run it again on a working cluster, to apply a change in `general.yaml`
or a new credential. Check these first:

- On Hetzner bare metal, that you can log in to every server in `general.yaml`
  over SSH from this machine, with the key in `cloud.hetzner.sshKeyPair`. If
  `allowSshFrom` is set, your address has to be in it.
- That this machine reaches the API. On a VPN cluster, or one with
  `hcloudVPNCluster` set, first
  [turn the load balancer's public interface on](../setup/post-bootstrap.md#path-3-turn-the-load-balancers-public-interface-back-on).
  The API is then public until the last step of the run closes it again. On a
  bare metal cluster that is locked down,
  [take the lockdown off for the run](../operations/add-bare-metal-worker.md#on-a-locked-down-cluster).

> [!CAUTION]
> Bootstrap restarts every bare metal server it can't log in to into the
> rescue system, also one that is running your cluster.

### 5. Sync every Argo CD app

clusteraid syncs the `root` app, then Sealed Secrets, the storage driver and
kube-prometheus, then every other app, and waits until each one is synced.
For VPN clusters on Hetzner the order is fixed, because each app needs the one
before it: the cloud controller gives the ingress load balancer an IP, you
point DNS at it, cert-manager issues certificates, then Keycloak and NetBird
come up. See [Hetzner VPN cluster](hetzner-hcloud-vpn-cluster.md).

If `cloud.disasterRecovery` is set, clusteraid sets it up before this sync.
On AWS it creates the two S3 buckets and the IAM roles for Velero and the
Sealed Secrets backup, then syncs kube2iam, Velero and Sealed Secrets. On
Azure, Crossplane already created the storage, so it syncs the Workload
Identity webhook, Velero and Sealed Secrets. Velero runs only on AWS and
self-managed Azure. The Sealed Secrets key backup runs on Hetzner too. On
AWS and Hetzner it needs keys for an S3 bucket under `disasterRecovery.sealedSecretsBackups` in
`secrets.yaml`, and the backups of the Keycloak and NetBird databases need
keys under `disasterRecovery.databaseBackups`.

After the sync, clusteraid starts the first of each backup the cluster has: a
Velero backup, the Sealed Secrets keys, and a base backup and a dump of each
database. A recovery then has something to restore before the first nightly
run.

### After the apps

These steps only apply to some clusters:

- A managed-Keycloak VPN cluster has its Keycloak and NetBird endpoints
  checked. See [Keycloak bootstrap](keycloak-bootstrap.md).
- A cluster that runs the NetBird operator (a VPN cluster, or a workload
  cluster in the mesh) needs its API key. If `secrets.yaml` doesn't have it,
  clusteraid asks for it. If you skip the question, clusteraid also skips the
  next two steps, and the API stays public until you run bootstrap again with
  the key.
- A Hetzner bare metal cluster gets a lockdown, which you can decline: a
  Cilium host firewall policy that limits what the nodes' public IPs accept.
  clusteraid applies it, then opens a pull request for it in kubeaid-config
  and leaves the merge to you. Every bootstrap writes the policy as off to
  kubeaid-config and ends with the lockdown, so accept it and merge its pull
  request each time. `cluster.lockdown: true` applies it without asking,
  `false` skips it. If the lockdown fails, bootstrap goes on and only the log
  says so, so [check that the policy is there](hetzner-bare-metal-network-surface.md#check-the-lockdown).
- A Hetzner VPN cluster, or one joining a VPN cluster's network, has the
  control plane load balancer's public interface turned off, last, because
  clusteraid needs it until then. The nodes keep a public IPv4 of their own,
  where 6443 and 22 stay open until you
  [add a firewall](hetzner-hcloud-vpn-cluster.md#close-the-nodes-public-ports).

Bootstrap ends with a box of next steps: the kubeconfig, the Argo CD
dashboard, and how to change or upgrade the cluster.

### The whole run

```mermaid
sequenceDiagram
  actor You
  participant CLI as clusteraid
  participant Git as kubeaid-config
  participant Mgmt as Management cluster
  participant Cloud as Cloud API
  participant Main as Main cluster

  You->>CLI: cluster bootstrap
  CLI->>Git: check both deploy keys
  CLI->>CLI: check the KubeAid version

  rect rgba(99, 102, 241, 0.08)
    Note over CLI,Mgmt: Management cluster
    CLI->>Mgmt: start K3D, install Sealed Secrets
    CLI->>Git: push a branch, open the pull request
    Git-->>CLI: merged, by the GitHub App or by you
    CLI->>Mgmt: install Argo CD and Cluster API
    Mgmt->>Git: read capi-cluster
  end

  rect rgba(22, 163, 74, 0.08)
    Note over Mgmt,Main: Main cluster
    Mgmt->>Cloud: create machines
    Cloud-->>Main: nodes join
    CLI->>Main: copy Sealed Secrets keys, install Argo CD
    CLI->>Main: clusterctl move
    Main->>Git: Argo CD syncs every app
  end

  CLI-->>You: kubeconfig and next steps
```

## The pull request workflow

clusteraid doesn't push to kubeaid-config's default branch unless you pass
`--skip-pr-workflow`, or the repository is empty and needs a first commit. When it has changes to push, it:

1. Commits them to the cluster's branch for that command, such as
   `kubeaid-<folder>-setup` for bootstrap or `kubeaid-<folder>-upgrade`, and
   pushes it over SSH, with the push key or your SSH agent. A rerun adds to the
   same branch, so an open pull request is reused. If someone else made the last
   commit there, clusteraid asks before it replaces their changes.
   `cluster recover` starts a new branch for each of its changes.
2. On github.com, opens the pull request as the clusteraid GitHub App and
   merges it, with a merge commit, or a squash merge when the repository allows
   no merge commits.
3. Otherwise, prints a link to the pull request, or to open one, and waits:
   merge it, then press ENTER. Each ENTER fetches the default branch once, so
   a YubiKey asks for one touch per press, not one every few seconds.
4. Carries on once its change is on the default branch.

It falls back to the link when the repository isn't on github.com,
`git.disableGitHubApp: true` is set, the build has no GitHub App, or the run
has no GitHub login. It also does when GitHub won't merge yet, for example
when the branch needs a review: GitHub's reason is shown above the link.

Merge with a merge commit if you can. A squash or rebase merge also works: it
puts new commits on the default branch, so the pushed commit never shows up
there, and clusteraid then counts the branch as merged when every file the
commit changed has the same content on the default branch. That fails if
someone changed those files on the default branch since.

The GitHub login is a device code you enter at `github.com/login/device`, the
first time a run needs it. The token stays in memory and ends with the run.
`config generate` uses it to pick or create the repository and to add both
deploy keys, and its last question, "Bootstrap the cluster now?", reuses it.
A bootstrap you start later asks for a new code. On GitLab, Gitea or another
server you add the deploy keys by hand. See
[GitHub App login](github-app-login.md).

Every change is in kubeaid-config's history. To review each one before
it reaches a cluster, require a review on the default branch: the app then
leaves the merge to you. Bootstrap, `cluster upgrade`, `cluster sync`,
`cluster recover` and `devenv create` all work this way. The Hetzner bare
metal lockdown opens its pull request but doesn't merge it, so you review the
firewall change first.

A bootstrap can open more than one pull request: one when it sets up the
management cluster, and another when the main cluster's setup changes files.
Self-managed Azure adds one, because some values are only known once Crossplane
has created the infrastructure. Obmondo monitoring adds one with the Argo CD
token of its agent.

A re-run that renders the same files commits nothing. Even with the same
`general.yaml`, there is something to commit when:

- the Sealed Secrets controller has a new key, which seals every secret again.
  It makes one every 30 days, and a new K3D cluster starts with a new one;
- the cluster is locked down, because bootstrap writes the host firewall policy
  as off until the lockdown at its end.

## Providers

The provider is set by which block is present under `cloud` in
`general.yaml`. Each one creates the cluster differently.

| Provider | Creates the cluster with | Management cluster | Pivot |
|---|---|---|---|
| AWS | Cluster API (CAPA), EC2 instances | Yes | Yes |
| AWS with `eks: true` | Cluster API (CAPA), EKS control plane | Yes | Yes |
| Azure | Cluster API (CAPZ) and Crossplane | Yes | Yes |
| Azure with `aks: true` | Cluster API (CAPZ), AKS control plane | Yes | Yes |
| Hetzner | Cluster API (CAPH), on HCloud, bare metal or both | Yes | Yes |
| BYOH (experimental) | Cluster API (Platform9 BYOH) on Ubuntu servers you already have | Yes | Optional |
| Bare metal (deprecated) | KubeOne, over SSH | No | No |
| Local (`local-k3d`) | K3D on your machine | It's your cluster | No |
| Local with `distribution: k0s` (`local-k0s`) | k0sctl, which installs k0s on this Linux machine | No | No |

```mermaid
flowchart TB
  subgraph capi ["AWS, Azure, Hetzner, BYOH"]
    direction LR
    c1["Management cluster<br/>K3D"] -->|"Cluster API creates it,<br/>then pivots"| c2["Main cluster"]:::good
  end

  subgraph kubeone ["Bare metal"]
    direction LR
    k1["clusteraid"]:::cli -->|"kubeone apply<br/>over SSH"| k2["Main cluster<br/>on your servers"]:::good
  end

  subgraph local ["Local"]
    direction LR
    l1["clusteraid"]:::cli -->|starts| l2["K3D cluster,<br/>which is the main cluster"]:::good
    l1 -->|"k0sctl installs"| l3["k0s on this Linux machine,<br/>which is the main cluster"]:::good
  end

  capi ~~~ kubeone ~~~ local
  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef good fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,color:#052e16
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
  classDef group fill:transparent,stroke:#94a3b8
  class capi,kubeone,local group
```

Code for each provider lives under [`pkg/cloud`](../../pkg/cloud). AWS, Azure,
Hetzner and BYOH implement the
[`CloudProvider`](../../pkg/cloud/cloud_provider.go) interface, which covers
the few things that differ per cloud: VM sizes, disaster recovery setup, and
changing the Cluster API values and machine templates during an upgrade.
Bare metal and Local don't use Cluster API, so they don't implement it.

### EKS and AKS

With `cloud.aws.eks: true` or `cloud.azure.aks: true`, the cloud runs the
control plane instead of kubeadm. Workers stay self-managed machine
deployments on EKS and become AKS agent pools. The cloud's own network plugin
is turned off and clusteraid installs Cilium, as described in
[step 3](#3-provision-the-main-cluster).

`cluster upgrade` refuses managed control planes: you upgrade them by changing
`global.kubernetes.version` in `k8s/<cluster>/argocd-apps/values-capi-cluster.yaml`
and merging it, then syncing the `capi-cluster` app. AWS or Azure does the rest.
Set `cluster.k8sVersion` in `general.yaml` to the same version, or the next
bootstrap writes the old one back. See
[EKS and AKS](../operations/upgrade-cloud.md#eks-and-aks).

`cluster recover` can rebuild an EKS cluster. It can't rebuild an AKS one,
because clusteraid can't set up backups there yet. On both it can restore the
databases of a running cluster.

In the code, `config.ManagedControlPlaneEnabled()` picks the managed paths,
and `validateAWSEKSConfig` and `validateAzureAKSConfig` in
[`validate.go`](../../pkg/config/parser/validate.go) reject fields that don't
apply to them.

### Hetzner

Hetzner has three modes: `hcloud` (cloud servers), `bare-metal` (dedicated
servers through the Robot API) and `hybrid` (control plane on HCloud, workers
on bare metal). It can also build a VPN cluster, which runs Keycloak and a
NetBird mesh that other clusters join. These are covered in
[Hetzner VPN cluster](hetzner-hcloud-vpn-cluster.md),
[NetBird VPN architecture](netbird-vpn-architecture.md) and
[Hetzner bare metal network surface](hetzner-bare-metal-network-surface.md).

### BYOH

BYOH (bring your own host) uses Ubuntu servers you already run. clusteraid
checks the hosts over SSH, installs Platform9's BYOH agent on each one, and
Cluster API turns them into nodes. After the pivot, clusteraid points every
agent at the main cluster. With `--skip-clusterctl-move`, the agents keep
talking to the management cluster, so your machine has to stay up.
`cluster sync` adds and removes hosts. See
[BYOH provisioning](byoh-provisioning.md).

### Bare metal (KubeOne)

clusteraid renders a KubeOne manifest and runs `kubeone apply` against your
servers over SSH. There's no management cluster and no Cluster API. This
provider is deprecated and stays on Kubernetes 1.35 and 1.36. See
[Upgrading bare metal](../operations/upgrade-bare-metal.md).

### Local

Local has no Cluster API and no pivot. The cluster it creates is your
cluster, with Sealed Secrets and Argo CD like any other. `config generate`
offers it in two ways:

- `local-k3d`: the K3D cluster clusteraid starts is your cluster. It runs the
  K3s image clusteraid carries for the Kubernetes version you chose. See
  [Local K3D](../setup/local-k3d.md).
- `local-k0s`, on Linux only, writes `distribution: k0s` under `cloud.local`.
  clusteraid installs k0s on the machine it runs on with the built-in k0sctl,
  as a service that starts with the machine, with no Docker and no K3D. It
  needs sudo, and Docker only to build kube-prometheus. A new install stops
  when a kernel update removed the running kernel's modules and the machine
  wasn't rebooted. `cluster upgrade` upgrades k0s in place, one minor
  version at a time, and `cluster delete` removes it from the machine. See
  [Local k0s](../setup/local-k0s.md) and
  [`local_k0s.go`](../../pkg/core/local_k0s.go).

## Configuration

Two files describe a cluster:

- `general.yaml` holds everything that isn't secret: the provider, sizes,
  versions, Git URLs.
- `secrets.yaml` holds the cloud credentials and other secrets. It stays on
  your machine. What the cluster needs from it goes into kubeaid-config as
  Sealed Secrets.

`config generate` writes both from your answers. Every field is described in
the [config reference](../reference/config-reference.md).

```mermaid
flowchart LR
  g["general.yaml"]:::repo --> read
  s["secrets.yaml"]:::repo --> read
  read["Read"] --> defaults["Fill defaults"] --> derive["Derive values"] --> validate["Validate"]
  validate --> parsed["Parsed config,<br/>used by every command"]:::good
  classDef repo fill:#fffbeb,stroke:#d97706,color:#451a03
  classDef good fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,color:#052e16
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
```

The parser lives in [`pkg/config/parser`](../../pkg/config/parser). The
parsed configs are package-level globals that the rest of the run reads. A
config that fails validation stops every command, not only bootstrap, so a
broken file is caught before anything is created.

`general.yaml` has these sections:

| Section | Contents |
|---|---|
| `git` | How clusteraid reaches Git: SSH username, push key or SSH agent, known hosts, CA bundle, and `disableGitHubApp` |
| `forkURLs` | The KubeAid repository and version to install, and your kubeaid-config repository and the folder in it |
| `cluster` | Name, Kubernetes version, cluster type, Argo CD deploy key, NetBird, Keycloak, security apps |
| `cloud` | Exactly one provider block (`aws`, `azure`, `hetzner`, `byoh`, `bare-metal` or `local`), plus `disasterRecovery` |
| `kubePrometheus` | The kube-prometheus version and Grafana URL |
| `kubeaidStoragectl` | The `kubeaid-storagectl` release bare metal servers download |
| `obmondo` | Obmondo support: customer ID, monitoring, client certificate |

### AWS credentials

`secrets.yaml` can name a profile from `~/.aws` instead of carrying keys, so
one machine can manage clusters in several AWS accounts:

```yaml
aws:
  profile: acme-prod
```

Without a profile, the AWS SDK's usual lookup applies: `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY`, then `AWS_PROFILE`, the `[default]` profile and an
instance role. Every AWS client in clusteraid is built with the chosen profile,
and `AWS_PROFILE` is exported too, so the embedded `clusterawsadm` reads the
same one.

If you write keys in `secrets.yaml`, export the same ones in your shell.
Cluster API and `clusterawsadm` get the keys from the file, and clusteraid's own
AWS calls take them from the environment. See
[AWS credentials](../setup/aws.md#aws-credentials). The lookup is
`hydrateAWSCredentials` in [`parse.go`](../../pkg/config/parser/parse.go).

`clusterawsadm` still gets its credentials from the static keys exported next
to `AWS_PROFILE`: in the AWS SDK, `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY` win over an `AWS_PROFILE` environment variable. Only a
profile set in code (`WithSharedConfigProfile`, in `LoadSDKConfig` in
[`aws.go`](../../pkg/cloud/aws/aws.go)) wins over them.

`config generate` asks which profile to use when `~/.aws` has more than one.
A single profile is recorded without asking, unless it's `default`. With no
profile, or when you choose to type keys, it fills the inputs from
`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` for you to
confirm, because environment variables are gone in the next shell and later
runs need the keys in `secrets.yaml`. A config never holds both a profile and
keys: the keys would win, and the profile would be misleading.

## What clusteraid writes to kubeaid-config

clusteraid renders Go templates from
[`pkg/core/templates`](../../pkg/core/templates) with the parsed config, and
writes the result to `k8s/<cluster>/` in your kubeaid-config clone (the
folder name is `forkURLs.kubeaidConfig.directory`, which defaults to the
cluster name). Only that folder is touched, so one repository can hold many
clusters.

```text
k8s/<cluster>/
├── clusteraid.general.yaml     your general.yaml, the source the rest is rendered from
├── argocd-apps/
│   ├── Chart.yaml
│   ├── templates/               one Argo CD Application per app, plus root
│   └── values-<app>.yaml        values for each app's KubeAid chart
├── sealed-secrets/<namespace>/  encrypted secrets: cloud credentials, repo keys, ...
├── k8s-configs/                 plain manifests: namespaces, CoreDNS, Argo CD TLS
├── infrastructure/              Crossplane resources (Azure)
├── kubeone/                     the KubeOne manifest (bare metal)
├── <cluster>-vars.jsonnet       settings for the kube-prometheus build
└── kube-prometheus/             manifests built by KubeAid's build script, run in Docker
```

Every cluster gets `root`, `argocd`, `sealed-secrets`, `secrets` and
`cert-manager`, and `kube-prometheus` unless you pass
`--skip-monitoring-setup`. The provider adds its own apps:

| Provider | Apps |
|---|---|
| AWS, Azure, Hetzner and BYOH | `cilium`, `cluster-api-operator`, `capi-cluster`, plus the rows below |
| AWS | `ccm-aws`, `cluster-autoscaler`, `snapshot-controller`. No CSI driver: add one before you create volumes |
| AWS with `eks: true` | `aws-ebs-csi-driver`, `cluster-autoscaler`, `snapshot-controller` |
| Azure | `crossplane`, `crossplane-provider`, `infrastructure`, `ccm-azure`, `azuredisk-csi-driver`, `azure-workload-identity-webhook`, `cluster-autoscaler`, `snapshot-controller` |
| Azure with `aks: true` | None |
| Hetzner `hcloud` | `ccm-hcloud`, `hcloud-csi-driver`, `cluster-autoscaler` |
| Hetzner `bare-metal` | `ccm-hetzner`, `kubelet-csr-approver`; `rook-ceph` and `snapshot-controller` with three or more bare metal workers; `hetzner-robot` when the control plane has a failover IP |
| Hetzner `hybrid` | Both of the rows above |
| BYOH | `localpv-provisioner` |
| Bare metal (KubeOne) | `cilium`, `localpv-provisioner` |
| Local | K3D: none. k0s: `localpv-provisioner` |

Options add more:

| Option | Apps |
|---|---|
| `cloud.disasterRecovery` | AWS: `velero`, `kube2iam`, `k8s-configs`. Azure: `velero` |
| A VPN cluster (`cluster.type: vpn`) | `traefik`, `cloudnative-pg`, `netbird`, `netbird-operator`; `traefik-internal` once there's a NetBird API key; `keycloakx` when clusteraid manages Keycloak; `hcloud-fip-controller` with more than one control plane node |
| A workload cluster with `cluster.netbird.dns` | `netbird-operator` |
| `cluster.security.vulnerabilityScanning` | `trivy-operator`, `version-checker` |
| `cluster.security.runtimeDetection` | `tetragon` |
| `obmondo.monitoring`, with the client certificate in `obmondo.certPath` and `obmondo.keyPath` | `kubeaid-agent` |
| A Git CA bundle, or a hostname for an HCloud control plane load balancer that clusteraid creates | `k8s-configs` |

The lists are in [`pkg/constants/templates.go`](../../pkg/constants/templates.go),
and `getEmbeddedNonSecretTemplateNames` in
[`templates.go`](../../pkg/core/templates.go) picks from them.

Argo CD reads this folder through one app, `root`. `root` creates an
Application for every app, and each Application installs its chart from the
pinned KubeAid version with its `values-<app>.yaml`.

```mermaid
%%{init: {'flowchart': {'htmlLabels': false}}}%%
flowchart LR
  root["root (app-of-apps)"]

  subgraph core["Core"]
    direction LR
    argocd["argocd"]
    sealed["sealed-secrets"]
    cert["cert-manager"]
    secrets["secrets"]
    cilium["cilium"]
    capiop["cluster-api-operator"]
    capi["capi-cluster"]
    prom["kube-prometheus"]
    k8scfg["k8s-configs"]
    argocd ~~~ sealed ~~~ cert ~~~ secrets ~~~ cilium ~~~ capiop ~~~ capi ~~~ prom ~~~ k8scfg
  end

  subgraph aws["AWS"]
    direction LR
    ccmaws["ccm-aws"]
    ebs["aws-ebs-csi-driver"]
    kube2iam["kube2iam"]
    ccmaws ~~~ ebs ~~~ kube2iam
  end

  subgraph azure["Azure"]
    direction LR
    ccmazure["ccm-azure"]
    azdisk["azuredisk-csi-driver"]
    azwi["azure-workload-identity-webhook"]
    xp["crossplane"]
    xpprov["crossplane-provider"]
    infra["infrastructure"]
    ccmazure ~~~ azdisk ~~~ azwi ~~~ xp ~~~ xpprov ~~~ infra
  end

  subgraph hetzner["Hetzner"]
    direction LR
    ccmhcloud["ccm-hcloud"]
    ccmhetzner["ccm-hetzner"]
    hcsi["hcloud-csi-driver"]
    robot["hetzner-robot"]
    fip["hcloud-fip-controller"]
    csrapprover["kubelet-csr-approver"]
    ccmhcloud ~~~ ccmhetzner ~~~ hcsi ~~~ robot ~~~ fip ~~~ csrapprover
  end

  subgraph storage["Storage, scaling & backup"]
    direction LR
    autoscaler["cluster-autoscaler"]
    snap["snapshot-controller"]
    velero["velero"]
    rook["rook-ceph"]
    localpv["localpv-provisioner"]
    autoscaler ~~~ snap ~~~ velero ~~~ rook ~~~ localpv
  end

  subgraph security["Security & fleet"]
    direction LR
    agent["kubeaid-agent"]
    trivy["trivy-operator"]
    vchecker["version-checker"]
    tetragon["tetragon"]
    agent ~~~ trivy ~~~ vchecker ~~~ tetragon
  end

  subgraph edge["Ingress, identity & VPN"]
    direction LR
    traefik["traefik"]
    traefikint["traefik-internal"]
    cnpg["cloudnative-pg"]
    keycloak["keycloakx"]
    netbird["netbird"]
    nbop["netbird-operator"]
    traefik ~~~ traefikint ~~~ cnpg ~~~ keycloak ~~~ netbird ~~~ nbop
  end

  root --> core
  root --> aws
  root --> azure
  root --> hetzner
  root --> storage
  root --> security
  root --> edge

  classDef rootNode fill:#eef2ff,stroke:#4f46e5,color:#1e1b4b;
  classDef app fill:#ecfeff,stroke:#0891b2,stroke-width:2px,color:#083344;
  classDef optional fill:#ffffff,stroke:#64748b,stroke-width:1.5px,stroke-dasharray:6 4,color:#334155;

  class root rootNode;
  class argocd,sealed,cert,secrets app;
  class cilium,capiop,capi,prom,k8scfg,ccmaws,ebs,kube2iam,ccmazure,azdisk,azwi,xp,xpprov,infra,ccmhcloud,ccmhetzner,hcsi,robot,fip,csrapprover,autoscaler,snap,velero,rook,localpv,agent,trivy,vchecker,tetragon,traefik,traefikint,cnpg,keycloak,netbird,nbop optional;
```

Solid apps run on every cluster. Dashed ones depend on the provider or your
options, as in the tables above.

Running bootstrap again re-renders the folder from `general.yaml`, so edits made
to these files by hand are lost. Set what you can in `general.yaml`, and put
the rest back after the run. Sealed Secrets are encrypted with a
random nonce, so the same secret encrypts differently every time; clusteraid
stores a hash of the plaintext and the controller's certificate in each file and
leaves the file alone while the hash matches.

## Secrets and cloud access

No secret is committed to kubeaid-config in plain text. Secrets reach the
cluster in one of two ways.

```mermaid
flowchart LR
  subgraph you ["Your machine"]
    s["secrets.yaml"]
  end
  subgraph git ["kubeaid-config"]
    ss[("SealedSecret<br/>encrypted")]:::repo
  end
  subgraph cluster ["Cluster"]
    direction LR
    ctrl["Sealed Secrets controller<br/>holds the private key"]:::cli
    secret["Secret"]:::good
    ctrl -->|decrypts| secret
  end

  s -->|"clusteraid encrypts<br/>with the public key"| ss
  ss -->|"Argo CD applies"| ctrl
  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef repo fill:#fffbeb,stroke:#d97706,color:#451a03
  classDef good fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,color:#052e16
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
  classDef group fill:transparent,stroke:#94a3b8
  class you,git,cluster group
```

The first way is Sealed Secrets. clusteraid fetches the Sealed Secrets
controller's public certificate from the cluster and encrypts each secret with
it, using the `kubeseal` Go library. The encrypted files go into
kubeaid-config, and only the controller holding the private key can decrypt
them. The repository can be shared with anyone who should see the cluster's
configuration without exposing a credential.

The second way is the cloud's own identity, for controllers that call the
cloud API:

| Provider | How in-cluster controllers reach the cloud |
|---|---|
| AWS | Cluster API uses the IAM role from the CloudFormation stack: before the pivot, bootstrap switches it over from the static keys it started with (not on EKS). With disaster recovery on, kube2iam gives Velero an IAM role for its S3 bucket. |
| Azure | Workload Identity: Crossplane creates a storage account that serves the OIDC issuer documents, and pods get federated tokens instead of a stored secret. Two still use the service principal's secret, kept as a Sealed Secret: Crossplane, and Cluster API on AKS. [Renew it](../setup/azure.md#before-you-start) before it expires after a year. |
| Hetzner | The HCloud token and Robot credentials are Sealed Secrets. The cloud controller's credentials Secret is also applied directly during bootstrap, so the controller can start before Sealed Secrets runs. |

The Sealed Secrets private key is the one long-lived secret in the cluster.
KubeAid's controller runs as `sealed-secrets-controller` in the
`sealed-secrets` namespace. With `cloud.disasterRecovery` set, and keys for
the bucket under `disasterRecovery.sealedSecretsBackups` in `secrets.yaml` (on
Azure, the storage account is enough), a CronJob backs the key up to a bucket,
so a recovered cluster can decrypt the same files from Git.

To rotate a cloud credential, change it in `secrets.yaml`, check what's listed
under [Before you run bootstrap again](#before-you-run-bootstrap-again), and run
`cluster bootstrap`. It seals the changed files again, pushes them through a
pull request, and Argo CD updates the Secrets. Pods that read a Secret as an
environment variable need a restart to see the new value.

Git access is separate. Argo CD reads kubeaid-config with its read-only deploy
key, stored in the cluster as a Sealed Secret. clusteraid pushes with a
second key, or your SSH agent, that never leaves your machine.

## Commands after bootstrap

Each command has its own entry point in [`pkg/core`](../../pkg/core), and they
share the config parsing, rendering and Argo CD code.

| Command | What it does |
|---|---|
| `config generate` | Asks the setup questions and writes `general.yaml` and `secrets.yaml`. On GitHub it logs in as the clusteraid GitHub App, lets you pick or create the repository, and adds both deploy keys. It ends by offering to bootstrap now |
| `config check` | Runs the checks bootstrap runs before it creates anything: config validation, Docker, both deploy keys, and the BYOH hosts. Changes nothing, and exits non-zero on a failure, so it works in CI |
| `cluster bootstrap` | Creates the cluster, as described above |
| `cluster upgrade` | Changes the Kubernetes version: updates `values-capi-cluster.yaml` through the PR workflow, then starts replacing the control plane and each node group. On AWS you [upgrade the workers in kubeaid-config](../operations/upgrade-cloud.md#aws-workers). [Upgrading on cloud clusters](../operations/upgrade-cloud.md) says which providers it's ready for and how to follow it. Bare metal [upgrades with KubeOne](../operations/upgrade-bare-metal.md), BYOH reinstalls one host at a time, and Local k0s upgrades k0s in place. Not for Local K3D, EKS or AKS |
| `cluster sync` | Brings a bare metal or BYOH cluster in line with `general.yaml` without a version change, for example adding hosts |
| `cluster recover` | [Rebuilds the cluster from its backups](../operations/rebuild-a-cluster.md): the Sealed Secrets keys, then each Postgres database to a point in time or empty, as you pick, other databases from their newest dump, and on AWS and Azure the volumes from Velero. It commits the recovery settings to kubeaid-config first, and puts them back to normal once the apps are up. AWS, EKS, Azure and Hetzner, where bare metal servers are wiped and installed again; not AKS. With `--kind` it can also restore [a lost control plane](../operations/recover-control-plane.md) or databases in place, or run [a drill](../operations/recovery-drill.md) |
| `cluster status` | Shows the nodes, the Argo CD apps that aren't synced or healthy, cert-manager certificates and when they expire, and the kubeconfig path |
| `cluster test` | Runs Cilium connectivity tests against the cluster, with `cilium-cli`. Not for Local, which has no Cilium |
| `cluster delete main` | Deletes a Cluster API cluster and waits until the machines and the network Cluster API made are gone. After a pivot it first moves Cluster API back into K3D. Some resources stay and cost money, such as volumes, S3 buckets and Hetzner's NAT gateway and load balancers: see what to delete yourself on [Hetzner](../setup/hetzner.md#delete-the-cluster), [AWS](../setup/aws.md#delete-the-cluster) and [Azure](../setup/azure.md#delete-the-cluster). On Local k0s it removes k0s from the machine |
| `cluster delete management` | Deletes the K3D cluster (for Local, your cluster). On Local k0s it removes k0s from the machine |
| `devenv create` | Creates the management cluster, writes kubeaid-config through a pull request and syncs `capi-cluster`. If the main cluster doesn't exist yet, Cluster API then starts creating its machines, which cost money |
| `backup status` | Shows the state of the CNPG and Velero backups |
| `version` | Prints the version |

## Code map

To build clusteraid and try a change, see [DEVELOPMENT.md](../development/DEVELOPMENT.md).

```text
cmd/
  clusteraid/          the binary; runs the kubeaid-core command tree in-process
  kubeaid-core/         the Cobra commands
  kubeaid-storagectl/   disk setup on bare metal servers
pkg/
  core/                 bootstrap, upgrade, recover, sync, delete, Local k0s
    templates/          the kubeaid-config templates (embedded)
    netbird/            NetBird bootstrap steps: operator API key, Postgres
  cloud/                one package per provider: aws, azure, hetzner, byoh
  config/
    parser/             read, default, derive, validate
    prompt/             the config generate questions
    clusterdir/         per-cluster directories under ~/.config/clusteraid
  keycloak/             creates the realm and clients on a VPN cluster
  obmondo/              downloads a config made in the Obmondo portal
  storageplanner/       decides which disks get the OS, ZFS and Ceph
  render/               renders general.yaml and secrets.yaml for config generate
  constants/            names, paths, template lists
  globals/              the parsed configs and a few shared clients
  utils/
    git/                clone, commit, push, pull request wait, deploy key checks
    githubapp/          GitHub App login, repositories, deploy keys and pull requests
    kubernetes/         clients, Argo CD, Cluster API, Sealed Secrets, K3D, k0s
    progress/           the step headers and spinner
    assert/             stops the run with a logged message on any error
tools/generators/       writes the config and CLI references and the sample configs
```

A few conventions run through the code:

- Errors stop the run. `assert.AssertErrNil` logs the message and exits, so
  call sites don't pass errors up through every layer.
- Process-wide state lives in [`pkg/globals`](../../pkg/globals/globals.go):
  the parsed configs, the cloud provider and the Argo CD client. New state
  should go there only when there's no other way.
- Logs use `log/slog`. INFO and above go to the run's log file; the terminal
  only shows errors unless `--debug` is set. Attach per-host or per-cluster
  attributes with `logger.AppendSlogAttributesToCtx`, so parallel work can be
  told apart in the log.

## Related documents

- [How ClusterAid uses Cluster API](why-clusteraid-builds-on-cluster-api.md): what ClusterAid owns and what it leaves to Cluster API and `clusterctl`
- [GitHub App login](github-app-login.md): how clusteraid adds the deploy keys and merges its pull requests on GitHub
- [Bare metal provisioning](bare-metal-provisioning.md): how Hetzner bare metal servers are prepared
- [BYOH provisioning](byoh-provisioning.md): the BYOH provider in detail
- [Hetzner VPN cluster](hetzner-hcloud-vpn-cluster.md) and [NetBird VPN architecture](netbird-vpn-architecture.md): VPN clusters and the mesh
- [Keycloak bootstrap](keycloak-bootstrap.md): how Keycloak is set up on a VPN cluster
- [Hetzner bare metal network surface](hetzner-bare-metal-network-surface.md): what's reachable on bare metal nodes
- [Workload identity on self-managed Azure clusters](../../pkg/cloud/azure/WorkloadIdentity.md): how pods get Azure tokens without a stored secret
- [Git and SSH keys](../setup/git-ssh-keys.md): the two deploy keys
- [Local K3D](../setup/local-k3d.md) and [Local k0s](../setup/local-k0s.md): the Local provider
- [CLI reference](../reference/cli-reference.md): every command and flag
- [Config reference](../reference/config-reference.md): every field in `general.yaml` and `secrets.yaml`
- [Cluster API book](https://cluster-api.sigs.k8s.io/), [Argo CD](https://argo-cd.readthedocs.io/), [KubeOne](https://docs.kubermatic.com/kubeone/), [Hetzner Robot API](https://robot.hetzner.com/doc/webservice/en.html)
