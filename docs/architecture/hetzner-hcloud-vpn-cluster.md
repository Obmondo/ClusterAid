# Hetzner HCloud VPN cluster

A cluster with `cluster.type: vpn` runs Keycloak and the NetBird management
server. Other clusters, and the people who run them, join its NetBird mesh
instead of reaching each other over the internet. This page covers the
HCloud infrastructure clusteraid builds for it. NetBird itself is covered
in [NetBird VPN architecture](netbird-vpn-architecture.md), and the Keycloak
setup in [Keycloak bootstrap](keycloak-bootstrap.md).

A VPN cluster has to run on Hetzner with `cloud.hetzner.mode: hcloud`;
validation stops any other combination. It needs a clusteraid release newer
than `v0.35.0`, and KubeAid `42.0.0` or newer in `forkURLs.kubeaid.version`.

## Two shapes

Which one you get depends on the control plane and node groups:

| | Single node | Several nodes |
|---|---|---|
| When | `controlPlane.hcloud.replicas: 1` and no `nodeGroups.hcloud` | anything else |
| Node network | Public IPv4, not on the private network | Private network for traffic between nodes, plus a public IPv4 |
| Outbound traffic | The node's own public IP | Each node's own public IP |
| API server endpoint | `loadBalancer.endpoint`, a DNS name you point at the node's public IP | A control plane load balancer, created before Cluster API runs |
| `stun.` and `turn.` DNS records | Point at the Traefik load balancer | The same, or with more than one control plane node, a floating IP that follows the node running coturn |
| You also need | `loadBalancer.endpoint`, and a machine type with at least 8 GB RAM | `loadBalancer.endpoint` too: without it the load balancer has no public interface, and bootstrap can't reach the API |

Without node groups the control plane nodes aren't tainted, so Keycloak,
NetBird and everything else run on them.

```mermaid
flowchart LR
  you["You and clusteraid"]
  internet(("Internet"))

  subgraph net ["Hetzner private network, e.g. 10.0.0.0/16"]
    lb["Control plane<br/>load balancer, TCP 6443"]:::cli
    cp["Control plane nodes<br/>Keycloak, NetBird"]:::good
    lb -->|"private IPs"| cp
  end

  you -->|"public during<br/>bootstrap"| lb
  cp -->|"outbound, from each<br/>node's public IPv4"| internet

  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef good fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,color:#052e16
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
  classDef group fill:transparent,stroke:#94a3b8
  class net group
```

That is the several-node shape.

## What clusteraid creates, and what Cluster API creates

clusteraid creates these before Cluster API runs, in
`ProvisionPrerequisiteInfrastructure`
([`pkg/cloud/hetzner/prerequisite_infrastructure.go`](../../pkg/cloud/hetzner/prerequisite_infrastructure.go)):

- The private network (`CreateNetwork`), from
  `cloud.hetzner.hcloud.hetznerNetwork`. The `HetznerCluster` object in the
  capi-cluster chart points Cluster API at it.
- The NAT gateway (`CreateNATGateway`, several-node shape only): a small
  server, `cloud.hetzner.hcloud.natGatewayServerType` (default `cpx22`), that
  masquerades traffic, plus a `0.0.0.0/0` route through it in the network.
  Since KubeAid 38.0.1 every HCloud node goes out through its own public IPv4.
  Keep the NAT gateway anyway: it's the way in over SSH
  [when NetBird is down](../setup/post-bootstrap.md#break-glass-reaching-the-cluster-when-netbird-is-down).
  After `cluster delete main`, [delete it yourself](../setup/hetzner.md#delete-the-cluster).
- The control plane load balancer (several-node shape only). With
  `loadBalancer.endpoint` set, it gets a public interface and clusteraid
  waits until your DNS record for that name points at it, since the first
  control plane node's kubeadm reaches the API server through that name.
- The NetBird TURN floating IP, when the control plane has more than one
  node. `hcloud-fip-controller` moves it to whichever node runs coturn.

Cluster API (CAPH) creates the servers from the `capi-cluster` app.

A workload cluster on HCloud can sit behind a VPN cluster by setting
`cloud.hetzner.hcloudVPNCluster.name` to the VPN cluster's name. clusteraid
then attaches the VPN cluster's servers to the workload cluster's private
network, and pre-creates the workload's control plane load balancer the same
way as above.

## Cloud controller

The HCloud cloud controller runs as the `ccm-hcloud` app
(`values-ccm-hcloud.yaml.tmpl`). In the several-node shape it:

- sets `networking.enabled: true`, so it gives nodes their private
  `InternalIP` and creates the routes for pod traffic in the private
  network;
- sets `HCLOUD_LOAD_BALANCERS_USE_PRIVATE_IP`, so load balancers reach the
  nodes on their private IPs.

A VPN cluster's own load balancers (Keycloak and NetBird ingress) keep a
public interface, since people and other clusters connect to them. Workload
clusters that sit behind a VPN cluster also set
`HCLOUD_LOAD_BALANCERS_DISABLE_PUBLIC_NETWORK`, so their load balancers are
private.

## The end of bootstrap

Bootstrap syncs the apps in a fixed order (cloud controller, Traefik,
cert-manager, CloudNativePG, Keycloak, NetBird). With
`cloud.disasterRecovery.databaseBackups` set, it then starts the first base
backup and dump of the NetBird database, and of Keycloak's in managed mode.
With the sealed-secrets key backup turned on, it also starts the first
backup of those keys. It checks the Keycloak and NetBird endpoints in
managed mode, and waits for the NetBird operator API key.

Last, in the several-node shape with `loadBalancer.endpoint` set, it turns
off the control plane load balancer's public interface (skipped if you put
off the API key). From then on `kubectl` goes over the NetBird mesh, through
the cluster proxy. `config generate` doesn't turn the proxy on, so add
[`cluster.netbird.clusterProxy`](../setup/post-bootstrap.md#2-set-up-groups-optional)
to `general.yaml` before you bootstrap. Then
[use kubectl over the mesh](../setup/post-bootstrap.md#4-use-kubectl-over-the-mesh).

### Close the nodes' public ports

The last step closes the load balancer, not the nodes. Every HCloud node has a
public IPv4 without a firewall on it, so the API server (6443), SSH (22), the
kubelet (10250) and NodePorts can be reached there. In the several-node shape,
add a [Hetzner Cloud Firewall](https://docs.hetzner.com/cloud/firewalls/overview/)
to the nodes. It doesn't filter the private network, which the nodes and load
balancers use among themselves. Let these in from everywhere, for coturn:

| Port | Protocol | For |
|---|---|---|
| 3478 | UDP | STUN and TURN |
| 5349 | UDP and TCP | TURN over TLS |
| 61000-63000 | UDP | Relayed connections |

To cover nodes that are added later, apply the firewall to the label
`caph-cluster-<cluster>=owned`. The NAT gateway has that label too, so also let
in port 22 from your own address.

A single node isn't on the private network: its load balancer and your `kubectl`
use the public IPv4, so there 6443 and the NodePorts have to stay open as well.

## Example

A single-node VPN cluster:

```yaml
cluster:
  type: vpn
  name: my-vpn-cluster
  k8sVersion: v1.36.0

cloud:
  hetzner:
    mode: hcloud
    sshKeyPair:
      name: cluster-bootstrapper
      privateKeyFilePath: ~/.ssh/id_ed25519
    hcloud:
      zone: eu-central
      imageName: ubuntu-26.04
      hetznerNetwork:
        cidr: "10.0.0.0/16"
        hcloudServersSubnetCIDR: "10.0.0.0/24"
    controlPlane:
      regions:
        - hel1
      hcloud:
        machineType: cax21      # needs >= 8 GB RAM on a single node
        replicas: 1
        loadBalancer:
          enabled: true
          region: hel1
          endpoint: api.vpn.example.org   # DNS name of the node, see below
    nodeGroups:
      hcloud: []                # none: workloads run on the control plane
      bareMetal: []
```

Point `endpoint` at the node's public IP as soon as the server shows up in the
HCloud console. The [Hetzner guide](../setup/hetzner.md#hcloud) says why that
can't wait, and [which DNS records](../setup/hetzner.md#vpn-clusters) a VPN
cluster needs.

The NetBird and Keycloak settings under `cluster` are left out here; see the
[config reference](../reference/config-reference.md).
