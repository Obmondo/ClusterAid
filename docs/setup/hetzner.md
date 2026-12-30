# Hetzner setup guide

This guide takes you from a Hetzner account to a running KubeAid cluster. It
covers the three Hetzner modes:

| Mode | Control plane | Workers |
|---|---|---|
| `hcloud` | HCloud servers | HCloud servers, scaled by the cluster autoscaler |
| `bare-metal` | Dedicated (Robot) servers | Dedicated (Robot) servers |
| `hybrid` | HCloud servers | Dedicated (Robot) servers, plus optional HCloud groups |

If you only want to try KubeAid first, use the [local K3D guide](local-k3d.md).
It creates nothing in any cloud. To understand what bootstrap does behind the
scenes, read [How clusteraid works](../architecture/architecture.md).

## Contents

1. [Before you start](#before-you-start)
2. [What clusteraid creates and what you pay for](#what-clusteraid-creates-and-what-you-pay-for)
3. [Generate the configuration](#generate-the-configuration)
4. [The config files](#the-config-files)
5. [Bootstrap](#bootstrap)
6. [Check the cluster](#check-the-cluster)
7. [VPN clusters](#vpn-clusters)
8. [Add nodes](#add-nodes)
9. [Upgrade](#upgrade)
10. [Delete the cluster](#delete-the-cluster)

## Before you start

You need these for every mode:

- clusteraid, installed as described in the [README](../../README.md#installation).
- Docker. Every Hetzner bootstrap runs a temporary K3D management cluster on
  your machine.
- An HCloud project and an API token with **Read & Write** permission. Create it in
  the [Hetzner Cloud console](https://console.hetzner.cloud) under your
  project, in **Security > API tokens**. The token is shown only once. It's needed in
  `bare-metal` mode too: the Cluster API Hetzner controller checks it at
  startup, and clusteraid calls the HCloud API during bootstrap.
- An SSH key pair for the servers. clusteraid registers the public key in
  HCloud and in Robot under the name in `sshKeyPair.name`, unless the same key
  is already there under any name. A different key under that name stops
  bootstrap.
  - `hcloud`: a key file, or a key in an SSH agent (a YubiKey, or a key added
    with `ssh-add`).
  - `bare-metal` and `hybrid`: a key file. Cluster API logs in to the dedicated
    servers with it.

  A key file must be in OpenSSH format and have no passphrase.
- Your own `kubeaid-config` Git repository and two SSH keys for it: a read-only
  deploy key for Argo CD and a key that can push. See
  [Git and SSH keys](git-ssh-keys.md).

For `bare-metal` and `hybrid` you also need:

- A Robot web service user and password. This is not your Robot login. Set it
  in Robot under **Settings > Web service and app settings**.
- The dedicated servers, already ordered and in the `ready` state in Robot.
  `config generate` warns about a server that's cancelled or in another state.
- Servers that boot in UEFI mode. Hetzner's newer models do by default. On an
  older one, start the rescue system and check that `/sys/firmware/efi` exists.
- At least two disks in every server. By default the OS takes 80 GB on two of
  them and a ZFS pool 220 GB on two, often the same two. See
  [how disks are allocated](../architecture/bare-metal-provisioning.md#how-disks-are-allocated).
- At least one worker server. Rook Ceph, the storage for PersistentVolumeClaims,
  is only installed with three or more bare-metal workers. In `bare-metal` mode, an odd number of control
  plane servers (1 or 3 from the prompt): an even count can't keep etcd quorum.
- For a highly available `bare-metal` control plane, a Hetzner Failover IP for
  the API endpoint. During bootstrap clusteraid points it at the control
  plane server Cluster API sets up first.

The servers are reset into the rescue system and reinstalled by Cluster API.
Don't use servers that hold data you want to keep.

For a VPN cluster, or a cluster with a control plane DNS name, you also need a
DNS zone you can add A records to. See [VPN clusters](#vpn-clusters).

## What clusteraid creates and what you pay for

Before Cluster API starts, clusteraid creates some resources itself. Cluster
API, the cloud controller and the CSI driver create the rest.

| Resource | Modes | Created by | Notes |
|---|---|---|---|
| HCloud network `<cluster>` | `hcloud`, `hybrid` | clusteraid | `10.0.0.0/16` by default |
| HCloud SSH key | `hcloud`, `hybrid` | clusteraid | Name from `sshKeyPair.name` |
| NAT gateway server `<cluster>-nat-gateway` | `hcloud`, `hybrid` | clusteraid | `cpx22` by default (`hcloud.natGatewayServerType`). Still created, though nodes now go out through their own public IPv4. Not created for a single-node cluster |
| Control plane load balancer | `hcloud`, `hybrid` | clusteraid for VPN clusters and clusters with `hcloudVPNCluster` set, Cluster API otherwise | Not created for a single-node cluster |
| Control plane and worker servers | `hcloud`, `hybrid` | Cluster API | Prompt defaults: `cax21` control plane, 3 to 6 workers of [a type you choose](#change-the-worker-machine-type) |
| Volumes for PersistentVolumeClaims | `hcloud`, `hybrid` | HCloud CSI driver | Only what your workloads ask for |
| Robot SSH key | `bare-metal`, `hybrid` | clusteraid | |
| vSwitch | `bare-metal`, `hybrid` | clusteraid | Reused if one with the same name and VLAN ID exists. In `hybrid` it's connected to the HCloud network |
| Ingress load balancer for Traefik | VPN clusters | Cloud controller | |
| Floating IP `<cluster>-coturn` | VPN clusters with more than one control plane server | clusteraid | For NetBird's STUN/TURN server |

You pay Hetzner for the HCloud servers, load balancers, volumes and Floating
IPs above. Dedicated servers and Failover IPs are ones you already ordered.
clusteraid labels the HCloud network, NAT gateway, load balancer and Floating
IP it creates with `caph-cluster-<cluster>=owned`, so you can find them in the console.

## Generate the configuration

```sh
clusteraid config generate
```

For `bare-metal` and `hybrid`, turn the SSH agent off for this command, so it
asks for the key file:

```sh
SSH_AUTH_SOCK= clusteraid config generate
```

It asks for the cluster name first. Then pick `hetzner` as the cloud provider.
On Hetzner the same step also asks "What are you setting up?": a workload cluster
or a new VPN cluster. VPN clusters are only supported on Hetzner. The Kubernetes
version profile comes next. A workload cluster is then asked whether it joins a
NetBird mesh; say no unless you run a VPN cluster. The Hetzner step then asks:

| Question | What it means |
|---|---|
| Mode | `hcloud`, `bare-metal` or `hybrid`, as in the table at the top |
| Cloud API token | The HCloud token from [Before you start](#before-you-start). Asked in every mode |
| SSH private key file path | The key for the servers. Not asked when it uses your SSH agent |
| Enable high availability for the control plane? | Yes gives 3 control plane servers, no gives 1 |
| Robot username and password | The web service user. `bare-metal` and `hybrid` only. The password is checked against Robot straight away |

In `hcloud` mode the rest is filled with defaults: zone `eu-central`, region
`hel1`, control plane type `cax21`, and one worker group named `default` with 3
to 6 servers. You can change them in `general.yaml` afterwards. The region must
be in the `eu-central` network zone: `fsn1`, `nbg1` or `hel1`.

### Change the worker machine type

Hetzner sells different server types in different locations, so pick the worker
type yourself:

1. Choose "Later" when `config generate` asks to bootstrap.
2. Run `hcloud server-type list` with
   [Hetzner's CLI](https://github.com/hetznercloud/cli). It shows each type and
   the locations that sell it.
3. Set `nodeGroups.hcloud[].machineType` in `general.yaml` to a type sold in
   your region, such as `cpx32` in `hel1`.

### Bare-metal and hybrid questions

In `bare-metal` and `hybrid` mode, more questions follow:

1. The vSwitch. clusteraid lists the vSwitches in your Robot account, so you
   can reuse one or create a new one. A new one is named `<cluster>-vswitch`,
   gets the next free VLAN ID (4000 to 4091) and the subnet `10.0.1.0/24`. The
   private IPs of all your servers must be in that subnet. In `hybrid` mode,
   keep this subnet and the `10.0.0.0/16` network: KubeAid's route between the
   two has those addresses built in.
2. Control plane servers (`bare-metal` only). Enter each server's Robot ID;
   Ctrl+E completes it from your Robot inventory. The private IP is filled with
   the next free address in the vSwitch subnet. clusteraid looks the server up
   in Robot and shows you what it found before you add it.
3. The worker group name, then the worker servers, the same way. In `hybrid`
   mode, give the first worker `10.0.1.2`: `10.0.1.1` is the vSwitch's gateway
   to the HCloud network.
4. The API endpoint (`bare-metal` only): whether it's a Failover IP, and its
   IPv4 address. Without a Failover IP, use a control plane server's main IP.

In `bare-metal` mode the regions are taken from the data centres of the
control plane servers you picked.

Then come the security questions and the Backups step. "Set up backups now?"
asks for an S3 bucket (on any S3 store) for the sealed-secrets keys, and on a
VPN cluster a second one for the NetBird and Keycloak databases. Without them
[`cluster recover`](../operations/rebuild-a-cluster.md) has nothing to restore.

Answer the Git questions, check the summary, answer the Obmondo
questions, and the files are written to `~/.config/clusteraid/<cluster>/configs/`. See
[Where files land](README.md#where-files-land) for other locations.

On GitHub, the Git step logs in as the clusteraid GitHub App: enter the code
it shows at `github.com/login/device`. Pick or create the repository, and the
deploy keys go on it once you confirm the summary. The login lasts for this
run only. When nothing is left to add by hand, `config generate` ends with
"Bootstrap the cluster now?": "Bootstrap now" reuses the login, "Later" asks for a
new code when you bootstrap.

On GitLab, Gitea or another server, it prints the two public keys to add to
kubeaid-config as deploy keys: the Argo CD key with write access off, the push
key with it on. See [Git and SSH keys](git-ssh-keys.md).

### Check before you bootstrap

```sh
clusteraid config check
```

This runs the checks bootstrap runs before it creates anything, and lists
every result:

- `general.yaml` and `secrets.yaml` parse and pass bootstrap's validation,
  with a supported Kubernetes version and the Hetzner rules (an `apiToken` in
  every mode, Robot credentials for `bare-metal` and `hybrid`, a DNS name and
  not an IP for `loadBalancer.endpoint`).
- HCloud knows the machine type of every HCloud worker group. This uses your
  API token.
- Docker is reachable and can run the K3D cluster.
- Argo CD's deploy key can read kubeaid-config, with a warning if it can also
  push.
- The push key, or your SSH agent, can push to kubeaid-config. Nothing is
  pushed.

It creates nothing in Hetzner and exits non-zero when a check fails, so it
also works in CI. Bootstrap checks your Robot servers and DNS records as it
goes.

## The config files

The examples below show the Hetzner parts of `general.yaml` as
`config generate` writes them. Every key is described in the
[configuration reference](../reference/config-reference.md).

### `hcloud`

```yaml
cloud:
  hetzner:
    mode: hcloud
    sshKeyPair:
      name: id_ed25519
      privateKeyFilePath: /home/<you>/.ssh/id_ed25519
    hcloud:
      zone: eu-central
      imageName: ubuntu-26.04
      hetznerNetwork:
        cidr: "10.0.0.0/16"
        hcloudServersSubnetCIDR: "10.0.0.0/24"
    controlPlane:
      hcloud:
        machineType: cax21
        replicas: 3
        loadBalancer:
          enabled: true
          region: hel1
          endpoint:
      regions:
        - hel1
    nodeGroups:
      hcloud:
        - name: default
          labels:
            node-role.kubernetes.io/default: ""
            node.cluster.x-k8s.io/nodegroup: default
          machineType: cpx32
          minSize: 3
          maxSize: 6
          cpu: 4
          memory: 8
```

`loadBalancer.endpoint` is a DNS name for the Kubernetes API, not an IP. It's
filled in for VPN clusters. You can also run a single server with no load
balancer and no NAT gateway: set `replicas: 1` and `nodeGroups.hcloud: []`.
That server then needs at least 8 GB of RAM, and `endpoint` must be set to a
DNS name you point at the server's public IP. Watch the HCloud console during
bootstrap. When the control plane server appears, add the A record with its
public IP straight away, with a short TTL. The node needs the name to finish
installing Kubernetes, and Cluster API replaces a server that isn't up within 15
minutes with a new one, which can have another IP.

A single-node cluster stays without workers. If you want some, add the group
before the first bootstrap.

### `bare-metal`

```yaml
cloud:
  hetzner:
    mode: bare-metal
    sshKeyPair:
      name: id_ed25519
      privateKeyFilePath: /home/<you>/.ssh/id_ed25519
    bareMetal:
      wipeDisks: false
      installImage:
        imagePath: /root/.oldroot/nfs/images/Ubuntu-2604-resolute-amd64-base.tar.zst
        vg0:
          size: 80
          rootVolumeSize: 50
      vSwitch:
        name: <cluster>-vswitch
        vlanID: 4000
        subnetCIDRBlock: "10.0.1.0/24"
      firewall:
        enabled: true
        allowSshFrom: []
        allowPublic: []
    controlPlane:
      bareMetal:
        endpoint:
          isFailoverIP: true
          host: <failover IP>
        bareMetalHosts:
          - serverID: "<robot server ID>"
            privateIP: 10.0.1.1
      regions:
        - fsn1
    nodeGroups:
      bareMetal:
        - name: <group>
          labels:
            node-role.kubernetes.io/<group>: ""
            node.cluster.x-k8s.io/nodegroup: <group>
          bareMetalHosts:
            - serverID: "<robot server ID>"
              privateIP: 10.0.1.2
```

A few of these need explaining:

- `vSwitch` is required. It's the private network between the servers, and every
  `privateIP` must be a free address in its `subnetCIDRBlock`.
- `vg0.size` is the size in GB of the LVM volume group for the OS, and
  `rootVolumeSize` the root volume inside it.
- Every node also gets a ZFS pool for container images, pod logs and pod
  ephemeral volumes. Its size is `bareMetal.zfs.size`, 220 GB by default, and
  each control plane or worker group can set its own `zfs.size`. After you
  approve the storage plan during bootstrap, clusteraid writes the sizes into
  `general.yaml`.
- `firewall` controls the Cilium host firewall on the nodes' public
  interfaces. `allowSshFrom` limits SSH to the listed IPv4 addresses or CIDRs;
  empty allows it from anywhere. `allowPublic` is no longer used. See
  [Hetzner bare metal network surface](../architecture/hetzner-bare-metal-network-surface.md).
- `wipeDisks: true` erases every disk on each server before the OS is
  installed. An OS upgrade reinstalls the servers too, so set it back to
  `false` after the first install, or the upgrade erases your Ceph and ZFS
  data.

### `hybrid`

`hybrid` has the `hcloud` block, the `controlPlane.hcloud` block and the
`bareMetal` block, including `vSwitch`. Workers go in
`nodeGroups.bareMetal`, and `nodeGroups.hcloud` is empty unless you add HCloud
groups yourself.

```yaml
cloud:
  hetzner:
    mode: hybrid
    # sshKeyPair, hcloud and bareMetal as in the examples above
    controlPlane:
      hcloud:
        machineType: cax21
        replicas: 3
        loadBalancer:
          enabled: true
          region: hel1
          endpoint:
      regions:
        - hel1
    nodeGroups:
      hcloud: []
      bareMetal:
        - name: <group>
          bareMetalHosts:
            - serverID: "<robot server ID>"
              privateIP: 10.0.1.2
```

### `secrets.yaml`

```yaml
hetzner:
  apiToken: "<HCloud API token>"
  robot:                       # bare-metal and hybrid only
    user: "<web service user>"
    password: "<web service password>"
```

`apiToken` is required in every mode. Keep `secrets.yaml` out of Git.

## Bootstrap

```sh
clusteraid cluster bootstrap
```

If you have configs for more than one cluster, add `--cluster-name <cluster>`.
All flags are in the [CLI reference](../reference/cli-reference.md).

The run shows numbered steps. On Hetzner this is what happens, and where it
stops for you:

1. clusteraid checks both Git keys against kubeaid-config. On GitHub it adds
   a key the repository refuses, and makes Argo CD's key read-only.
2. It provisions the Hetzner infrastructure from
   [the table above](#what-clusteraid-creates-and-what-you-pay-for).
   - On `bare-metal` and `hybrid`, it boots every dedicated server into the
     rescue system, 1 to 2 minutes per server, in parallel. Servers it can
     already reach over SSH are skipped. It then scans each server's disks and
     prints a storage plan. Type `yes` to go on; `no` stops the run.
   - On a VPN cluster, or one with `hcloudVPNCluster` set, it creates the
     control plane load balancer. When `loadBalancer.endpoint` is set, it waits
     until that name resolves to the load balancer's public IP. Add the A
     record when it asks. The wait gives up after 10 minutes, and you can run
     bootstrap again.
3. It starts the management cluster and pushes the cluster's config to
   kubeaid-config on the branch `kubeaid-<folder>-setup`, then gets it merged:
   - On GitHub it logs in with a device code, opens the pull request and
     merges it with a merge commit (a squash merge when the repository allows
     no merge commits). When GitHub won't merge it, for example because
     branch protection wants a review, it says why and shows the pull
     request's link.
   - On GitLab, Gitea or another server, or with `git.disableGitHubApp: true`,
     it shows a link to open the pull request.

   When it shows a link, merge the pull request there and press ENTER. Use a
   merge commit if you can. A squash or rebase merge works too: clusteraid
   then compares the files its commit changed, which fails if someone changed
   them on the default branch since.
4. Cluster API creates the servers. On `bare-metal` with a Failover IP,
   clusteraid first points the Failover IP at the control plane server
   Cluster API sets up first.
   Switching takes Hetzner 90 to 110 seconds.
5. clusteraid sets up the new cluster, moves Cluster API into it (the pivot),
   and syncs every Argo CD app. A VPN cluster also stops to wait for its
   [DNS records](#vpn-clusters).
6. With backups set up, it starts the first backup of the sealed-secrets keys
   and, on a VPN cluster, of the Keycloak and NetBird databases.

A new VPN cluster then asks for the NetBird operator's API key. See
[the post-bootstrap guide](post-bootstrap.md#before-the-panel-the-netbird-api-key).

On `bare-metal` and `hybrid` the run ends with the host firewall lockdown,
unless `cluster.lockdown` is `false`. When `cluster.lockdown` isn't set at all,
bootstrap asks first. The lockdown closes the Kubernetes API to the internet and
pushes a branch to kubeaid-config that turns the firewall on in Git too. On
GitHub it opens the pull request, elsewhere it prints the link to open one.
Review and merge it, so that Argo CD manages the policy from then on. In
`hybrid` mode, set `cluster.lockdown: false` and
[turn the policy on yourself](../architecture/hetzner-bare-metal-network-surface.md#hybrid-clusters)
after the run.

If the run stops halfway, fix the problem and run the same command again. See
[Troubleshooting](troubleshooting.md), and
[Recover from an unfinished clusterctl move](../operations/clusterctl-move-recovery.md)
if it stopped during the pivot.

## Check the cluster

The run ends with a box of next steps, including the kubeconfig line. A VPN
cluster with a managed Keycloak shows its Keycloak and NetBird steps instead.
The kubeconfig is:

```sh
export KUBECONFIG=~/.config/clusteraid/<cluster>/kubeconfigs/main.yaml
```

The API is closed to the internet after the host firewall lockdown, on a VPN
cluster, and on a cluster with `hcloudVPNCluster` set. For those,
[open a way in](#reach-the-api-when-its-closed-to-the-internet) first.

Then look at the cluster:

```sh
clusteraid cluster status
```

It shows:

- the nodes and whether they're Ready;
- the Argo CD apps and whether they're Synced and Healthy, with the ones that
  aren't listed first;
- the cert-manager certificates, whether they're Ready and when they expire;
- the kubeconfig path.

Add `-o json` for JSON. It exits non-zero only when it can't read the cluster,
not when something in it is unhealthy.

To run Cilium's connectivity tests against the cluster, install the Cilium CLI
and add a symlink named `cilium-cli` to it (it installs as `cilium`):

```sh
clusteraid cluster test
```

After the pivot the cluster manages its own servers, so you can delete the
management cluster with `clusteraid cluster delete management`. You'll need
it again for `cluster delete main` (see
[Delete the cluster](#delete-the-cluster)).

### Reach the API when it's closed to the internet

Over NetBird, for a VPN cluster or a cluster that joined a mesh: follow
[Use kubectl over the mesh](post-bootstrap.md#4-use-kubectl-over-the-mesh).

Without NetBird, use an SSH tunnel to a control plane server. In `hcloud` mode
it goes through the NAT gateway, see
[kubectl from your laptop through an SSH tunnel](post-bootstrap.md#path-2-kubectl-from-your-laptop-through-an-ssh-tunnel).
For `bare-metal` and `hybrid`:

1. Open the tunnel, and leave it running. `allowSshFrom` must include your IP
   address if you set it:

   ```sh
   ssh -N -L 6443:127.0.0.1:6443 -i <key file> root@<control plane public IP>
   ```

2. In another terminal, make a copy of the kubeconfig that goes through the
   tunnel. Keep `main.yaml` as it is, clusteraid needs it:

   ```sh
   cd ~/.config/clusteraid/<cluster>/kubeconfigs
   cp main.yaml tunnel.yaml
   kubectl --kubeconfig tunnel.yaml config set-cluster <cluster> \
     --server https://127.0.0.1:6443 --tls-server-name kubernetes
   ```

3. Use the copy:

   ```sh
   export KUBECONFIG=~/.config/clusteraid/<cluster>/kubeconfigs/tunnel.yaml
   kubectl get nodes
   clusteraid cluster status --kubeconfig "$KUBECONFIG"
   ```

## VPN clusters

A VPN cluster runs Keycloak and a NetBird mesh that your other clusters and
laptops join. It's `hcloud` only. Choose "A new VPN cluster" for "What are
you setting up?" in `config generate`; it then asks for the Keycloak mode, the
Keycloak, NetBird and control plane DNS names, an ACME email and the mesh's
internal domain.

A VPN cluster needs a clusteraid release newer than `v0.35.0`, and KubeAid
`42.0.0` or newer in `forkURLs.kubeaid.version`.

Bootstrap stops for these A records and shows the IP each one needs. It checks
every 10 seconds and gives up after 10 minutes, so have your DNS provider open
and use a short TTL. For a cluster under `vpn.acme.com` they are:

| Record | Points at | When |
|---|---|---|
| `api.vpn.acme.com` | The control plane load balancer | Before the management cluster starts. On a single-node cluster it's the server's public IP, and [bootstrap doesn't wait for it](#hcloud) |
| `netbird.vpn.acme.com` | The Traefik load balancer | On the new cluster, once Traefik is up |
| `keycloak.vpn.acme.com` | The Traefik load balancer | At the same time, when clusteraid installs Keycloak (`managed` mode). A Keycloak you already run keeps its own record |
| `stun.vpn.acme.com`, `turn.vpn.acme.com` | The Traefik load balancer, or the `<cluster>-coturn` Floating IP with more than one control plane node | Right after those |

These documents cover it:

- [Hetzner HCloud VPN cluster](../architecture/hetzner-hcloud-vpn-cluster.md): the layout and the bootstrap order
- [NetBird VPN architecture](../architecture/netbird-vpn-architecture.md): how the mesh works
- [Post-bootstrap guide](post-bootstrap.md): what to do once the VPN cluster is up

A workload cluster can join an existing mesh: `config generate` asks "Is this
cluster joining a NetBird mesh?" and, if so and the mode is `bare-metal` or
`hybrid`, whether to lock the cluster down.

## Add nodes

- HCloud groups scale between `minSize` and `maxSize` on their own; the
  cluster autoscaler adds servers when pods don't fit. To change the limits or
  add a group, edit `nodeGroups.hcloud` in `general.yaml` and run
  `clusteraid cluster bootstrap` again. It sends the change to kubeaid-config as
  on the first run, and syncs the apps. On a VPN cluster, or one with
  `hcloudVPNCluster` set, first
  [turn the load balancer's public interface on](post-bootstrap.md#path-3-turn-the-load-balancers-public-interface-back-on).
  Bootstrap turns it off again at the end. On a hybrid cluster, run it from a
  machine that can SSH to the dedicated servers.
- For dedicated servers, see
  [Add a bare-metal worker](../operations/add-bare-metal-worker.md).

## Upgrade

See [Upgrading cloud clusters](../operations/upgrade-cloud.md). Hetzner
clusters are upgraded with `clusteraid cluster upgrade`, but upgrades on
Hetzner are still in progress and not ready for general use.

## Delete the cluster

```sh
clusteraid cluster delete main
```

It asks before deleting anything. Cluster API deletes the cluster from the
management cluster, so:

- If you deleted the management cluster after bootstrap, create it again with
  `clusteraid devenv create` and run `cluster delete main` again. The command
  tells you this.
- Before the delete, clusteraid moves Cluster API back into the management
  cluster and turns off deletion protection on the control plane load balancer
  and the NAT gateway server.
- Cluster API then deletes the servers and the resources it owns, and
  clusteraid deletes the `HetznerBareMetalHost` objects.
- At the end it offers to delete the kubeconfig and the management cluster.

What clusteraid doesn't delete, and you keep paying for:

- The NAT gateway server `<cluster>-nat-gateway`.
- The control plane load balancer named after the cluster, when clusteraid
  created it (a VPN cluster, or one with `hcloudVPNCluster` set). One Cluster
  API created is deleted.
- The Traefik load balancer and the volumes behind PersistentVolumeClaims.
- The Floating IP `<cluster>-coturn` of a VPN cluster. It has deletion
  protection on, so turn that off in the console before you delete it.
- Your dedicated servers and Failover IP. They stay in your Robot account until
  you cancel them.

And these, which cost nothing:

- The vSwitch and the SSH keys it registered in HCloud and Robot.
- The cluster's folder in kubeaid-config.

Open the HCloud project afterwards and delete what's left. The NAT gateway and
Floating IP are labelled `caph-cluster-<cluster>=owned`. Cluster API takes that
label off the load balancer it leaves, so look for that one by the cluster's
name.
