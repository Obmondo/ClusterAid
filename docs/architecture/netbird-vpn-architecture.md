# NetBird VPN architecture

How people reach KubeAid clusters without a public Kubernetes API. One VPN
cluster runs Keycloak and the NetBird management server. Your laptop and
your clusters join its [NetBird](https://netbird.io) WireGuard mesh, and
`kubectl` reaches each cluster's API server over the mesh, through the
NetBird operator's cluster proxy.

The VPN cluster's infrastructure is in
[Hetzner HCloud VPN cluster](hetzner-hcloud-vpn-cluster.md), and its
Keycloak setup in [Keycloak bootstrap](keycloak-bootstrap.md). The steps
after bootstrap (first user, joining the mesh, `kubectl`) are in the
[post-bootstrap guide](../setup/post-bootstrap.md).

## The pieces

| Piece | Runs | Does |
|---|---|---|
| VPN cluster (`cluster.type: vpn`) | Hetzner HCloud | Keycloak (managed mode), NetBird Management, Signal, Relay, dashboard and coturn, behind Traefik and a public load balancer |
| Workload cluster (`cluster.type: workload`) | Any provider | Your workloads. With `cluster.netbird.dns` set it runs the NetBird operator, which joins the mesh with peers of its own |
| Your laptop | | The NetBird client (`netbird up`) and `kubectl` |

Keycloak only handles logging in to NetBird. No kube-apiserver trusts
Keycloak or validates any token from it.

The VPN cluster runs separately from workload clusters on purpose: if a
workload cluster breaks, you can still log in to the mesh and fix it.

```mermaid
flowchart LR
  subgraph laptop ["Your laptop"]
    direction TB
    client["NetBird client"]
    kubectl["kubectl"]
  end

  subgraph vpn ["VPN cluster, public"]
    direction TB
    kc["Keycloak"]
    nbm["NetBird Management,<br/>Signal, Relay"]:::cli
  end

  subgraph workload ["Workload cluster, no public API"]
    direction TB
    proxy["Cluster proxy peer"]:::good
    router["Network router peer"]
    api["kube-apiserver"]
    proxy --> api
  end

  client -->|"log in"| kc
  client -->|"join the mesh"| nbm
  workload -->|"join the mesh"| nbm
  kubectl ==>|"over the mesh"| proxy

  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef good fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,color:#052e16
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
  classDef group fill:transparent,stroke:#94a3b8
  class laptop,vpn,workload group
```

## From nothing to kubectl

1. Once: bootstrap the VPN cluster, create the first Keycloak user and give
   the operator its NetBird API key. The
   [post-bootstrap guide](../setup/post-bootstrap.md) has the steps.
2. For each workload cluster: set `cluster.netbird` in `general.yaml`
   (`config generate` asks whether the cluster joins a mesh) and bootstrap it.
   Your laptop doesn't need to be on the mesh for that. Then allow the right
   groups to reach the cluster in the NetBird dashboard.
3. For each person: create the user in Keycloak and put them in the groups
   for the clusters they need. After their first sign-in, approve them in the
   NetBird dashboard under **Users**. NetBird holds every user after the first
   until an admin does.
4. Every day: `netbird up`, then `kubectl`.

## What the NetBird operator does

clusteraid renders the `netbird-operator` app on every VPN cluster, and on
workload clusters with `cluster.netbird.dns` set. KubeAid's chart wraps the
[upstream operator](https://docs.netbird.io/use-cases/kubernetes) and
creates:

- When the network router or cluster proxy is on, two NetBird groups:
  `k8s-<cluster>` for the cluster's peers and `k8s-<cluster>-access` for
  the people allowed to reach them.
- Any groups listed in `cluster.netbird.groups`. Declare each extra group
  on one cluster only; two clusters declaring the same group makes one
  operator fail with HTTP 409.
- A network router peer, when `cluster.netbird.dnsZone` is set. It exposes
  the `traefik-internal` service to the mesh under that DNS zone. Create the
  zone first, in the NetBird dashboard under **DNS > Zones**. NetBird refuses a
  zone with the name of the mesh domain, which is the VPN cluster's `dnsZone`,
  so give each workload cluster a name below it, such as `prod.mesh.acme.com`.
- A cluster proxy peer, when `cluster.netbird.clusterProxy.enabled` is true.
  It forwards `kubectl` to the in-cluster API server.

The operator can also inject a NetBird sidecar into Pods, but only in
namespaces labelled `netbird.io/inject=true`.

The operator talks to NetBird Management with an API key from the
`netbird-mgmt-api-key` Secret in the `netbird` namespace. With
`netbird.apiKey` in `secrets.yaml`, bootstrap seals it into kubeaid-config.
Without it, bootstrap asks near the end: paste a key you created in the
NetBird dashboard, wait for the Secret, or put it off. A pasted key becomes
a plain Secret in the cluster only, so add it to `secrets.yaml` afterwards.
Until the Secret exists the operator can't start, so if you put it off,
bootstrap skips the lockdown steps and leaves public access on; re-run it
once the key is in place.

clusteraid doesn't create NetBird access policies. You create them in the
NetBird dashboard, for example from `k8s-<cluster>-access` (people) to
`k8s-<cluster>` (the cluster's peers).

A new NetBird account has a policy named **Default** that lets every peer reach
every other peer. As long as it's there, your own policies don't limit
anything, so delete it once they're in place.

## Logging in to the mesh

```mermaid
sequenceDiagram
  actor You
  participant NB as NetBird client
  participant KC as Keycloak
  participant M as NetBird Management

  You->>NB: netbird up --management-url https://netbird.<vpn-dns>
  NB->>You: open this URL and sign in
  You->>KC: sign in (device authorization flow)
  KC-->>NB: token with a groups claim
  NB->>M: join with the token
  M-->>NB: mesh IP and peers
```

NetBird Management checks the token's audience and expiry. If **JWT group
sync** is on in the dashboard, it reads the user's Keycloak groups from the
`groups` claim and can refuse users outside the allowed groups.

## kubectl over the mesh

```mermaid
sequenceDiagram
  actor You
  participant NB as NetBird client
  participant K as kubectl
  participant P as Cluster proxy
  participant A as kube-apiserver

  You->>NB: netbird kubernetes write-kubeconfig <cluster>
  NB-->>You: kubeconfig with the proxy's mesh address
  You->>K: kubectl get pods
  K->>P: request over the mesh
  P->>A: same request, impersonating your NetBird identity and groups
  A-->>P: response, after RBAC on the impersonated groups
  P-->>K: response
```

There's no token and no login helper on this path: being on the mesh is the
credential. `cluster.netbird.clusterProxy.rbac` maps NetBird groups to
ClusterRoles:

```yaml
cluster:
  netbird:
    clusterProxy:
      enabled: true
      rbac:
        - group: cluster-admins
          clusterRole: cluster-admin
        - group: cluster-viewers
          clusterRole: view
```

## Two checks, one group name

The same NetBird group is checked twice:

- By the network: a NetBird access policy decides whether your peer can
  reach the cluster's peers at all. Without a policy for one of your groups,
  nothing gets through.
- By Kubernetes: the cluster proxy impersonates your groups, and RBAC
  bindings decide what you may do. Without a binding for one of them, the API
  server answers 403.

Membership is managed in one place, Keycloak (with JWT group sync) or the
NetBird dashboard.

### Access to some namespaces only

Put the namespace in the group name and bind it with a `RoleBinding` in
that namespace instead of a `ClusterRoleBinding`:

- Name groups `k8s-<cluster>-<namespace>-<role>`, for example
  `k8s-prod-payments-developer`.
- In the `payments` namespace, a `RoleBinding` gives the group
  `k8s-prod-payments-developer` the `edit` ClusterRole, which then only
  applies in that namespace.
- A user in several groups gets all of their rights.
- Removing a user from one group removes only that namespace.

Keep `ClusterRoleBinding`s for roles that should cover the whole cluster.
Write these bindings as manifests in kubeaid-config, so Argo CD applies
them.

### How long a login lasts

NetBird decides when you have to sign in again, not Keycloak. By default
that's 24 hours after the last time. In the NetBird dashboard, change it under
**Settings > Authentication** with **Peer Session Expiration**, to between one
hour and 180 days. Machines that joined with a setup key don't have to sign in
again.

Kubernetes access has no session of its own. It lasts while you're on the
mesh and your NetBird group is still bound to a role.

### Taking access away

NetBird reads a user's Keycloak groups when they sign in. If you remove
someone from a group in Keycloak, or delete them there, they lose the access
the next time they have to sign in, by default within 24 hours.

To cut someone off at once, block them in the NetBird dashboard under
**Users**. That disconnects all their machines from the mesh.

## Trade-offs

- NetBird Management depends on Keycloak for logins. The API servers don't
  depend on Keycloak at all.
- A group change in Keycloak counts from the user's next sign-in. For
  someone who has to be out now, [block them in NetBird](#taking-access-away).
- During bootstrap the new cluster's API server is reachable on a public
  address, because the management cluster and your laptop need it before
  the mesh exists. On a VPN cluster with a control plane load balancer,
  bootstrap turns off its public interface as the last step. The nodes keep
  a public IPv4, so [close their ports](hetzner-hcloud-vpn-cluster.md#close-the-nodes-public-ports)
  too.
- A single-node VPN cluster is cheaper, but if that node is down nobody can
  log in to the mesh. Use several control plane nodes when that matters.
