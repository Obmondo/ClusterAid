# Hetzner bare-metal cluster network surface

How a bare-metal cluster's traffic divides between the Hetzner vSwitch
(private) and the public IP, and how the Cilium host firewall
(a `CiliumClusterwideNetworkPolicy`, CCNP) closes the public side.

## Why the Cilium host firewall, not the Hetzner Robot firewall

The public side is closed with a Cilium host firewall: Cilium's
`hostFirewall` mode plus a CCNP that selects every node. Earlier versions
used the Hetzner Robot firewall, which allows at most 10 rules per
direction. That can't hold per-node `/32` rules for a 6-node cluster: each
node's public IP needs its own rule for etcd peer traffic, and with SSH,
80/443, ICMP and return traffic added, a 6-node control plane passes 10.

The Cilium host firewall has no rule limit. It matches by identity
(`remote-node`, `kube-apiserver`, `cluster`), so it needs no list of IPs for
cluster traffic, and the policy lives in Git where Argo CD applies it,
instead of clusteraid calling the Robot API.

| | Cilium host firewall | Hetzner Robot firewall |
|---|---|---|
| Managed by | Argo CD, from Git | clusteraid API calls (read, diff, write) |
| Where it works | Any node: bare metal, HCloud, other clouds | Hetzner bare metal only |
| Rule limit | None | 10 per direction |
| Stateful | Yes, conntrack | No, return traffic needs its own rules |
| When cilium-agent restarts | Still enforced: the eBPF programs stay loaded in the kernel | Not affected |
| A freshly booted node | Open until cilium-agent first loads the policy | Enforced from first boot |

The only real gap is a freshly booted node before cilium-agent first loads
the policy. A small Robot firewall that allows only SSH could cover that
window. clusteraid doesn't set one up.

Two more things learned from the Robot firewall:

- It applies to every interface on the server, not just the public one. We
  saw it filter port `10250` on the vSwitch interface, which broke kubelet
  health checks. The Cilium policy can be scoped to `world` traffic and
  leave `remote-node`, `cluster` and `kube-apiserver` alone.
- Cilium allow rules add up, and their order doesn't matter. The identity
  rule lets node, pod and API server traffic through whatever the `world`
  rules allow. NetBird traffic from the overlay is classed as `world`, so
  `kubectl` over NetBird goes through the in-cluster NetBird proxy, which
  reaches the API server from inside the cluster.

## Traffic split: vSwitch (private) and public IP

### Stays on the vSwitch

The Hetzner vSwitch is an L2 segment between the bare-metal nodes (and to
the HCloud network in hybrid mode). Its traffic never leaves Hetzner's
network, and closing the public IP doesn't affect anything in this table.

| Traffic | Source IP | Destination IP | Why it matters |
|---|---|---|---|
| kube-apiserver to kubelet | `10.0.1.x` (vSwitch) | other nodes' `10.0.1.x`, port 10250 | `kubectl logs`, `exec` and `port-forward` |
| Pod to pod (Cilium VXLAN tunnel, UDP 8472) | node `10.0.1.x` | other nodes' `10.0.1.x` | workload traffic |
| Internal Services and load balancers | `10.0.1.x` | `10.0.1.x` | in-cluster services |

### Uses the public IP

| Traffic | Why it can't move off the public IP yet |
|---|---|
| kubelet to kube-apiserver, through `controlPlaneEndpoint: <failover-IP>:6443` | The failover IP is routed to a control plane node's public interface |
| etcd peer to peer, 2379 and 2380 | The chart doesn't set etcd's advertise address on bare metal, so kubeadm takes the one on the default route, the public IP |
| cloud-init `apt-get` and downloads during install | Egress to apt mirrors, GitHub releases and container registries |
| Your `kubectl` and `argocd` | Public `:6443` until the lockdown step; after it, over NetBird or an SSH tunnel to a control plane node |
| Public Traefik routes | The `web` and `websecure` ingress classes on public `:80` and `:443` |

## The policy

KubeAid's cilium chart (`argocd-helm-charts/cilium`) ships a CCNP named
`kubeaid-host-firewall`, created when `hostNetworkPolicy.enabled` is true.

For a Hetzner cluster with bare-metal nodes, unless
`cloud.hetzner.bareMetal.firewall.enabled` is `false`, clusteraid writes
this into `values-cilium.yaml`:

- `cilium.hostFirewall.enabled: true`, which turns on Cilium's host firewall
  datapath;
- `hostNetworkPolicy.enabled: false`, so the policy isn't applied yet;
- `hostNetworkPolicy.allowSshFrom`, from `firewall.allowSshFrom`;
- `hostNetworkPolicy.apiserverSourceCIDRs`: each node's public IP as a `/32`.

The policy goes live in the lockdown step at the end of `cluster bootstrap`,
once `clusterctl move` has moved the Cluster API objects into the cluster.
clusteraid applies the CCNP to the cluster directly, then pushes a branch
named `enable-host-firewall-<cluster>` that flips `hostNetworkPolicy.enabled`
to `true` in kubeaid-config, so Git matches the cluster once you merge it.
On GitHub the clusteraid app opens the pull request; elsewhere clusteraid
prints the link to open it. It doesn't merge this one: review and merge it
yourself, before the next Argo CD sync of `cilium`, or the sync removes the
policy again and the nodes are open.
`cluster.lockdown` decides whether it asks first: unset asks, `true` applies
without asking, `false` skips the step.

After lockdown, 6443 only answers the node IPs. clusteraid prints how to
reach the API server: `netbird kubernetes write-kubeconfig <cluster>` when
`cluster.netbird` is set, otherwise an SSH tunnel such as
`ssh -L 6443:127.0.0.1:6443 root@<control-plane-ip>` and then
`kubectl --server https://127.0.0.1:6443`. Add `--tls-server-name kubernetes` to
that command: the API server's certificate doesn't cover `127.0.0.1`.

### Ingress rules

1. Identity allow, any port: `fromEntities: [host, remote-node, health,
   cluster, kube-apiserver]`. This covers node-to-node etcd and kubelet
   traffic, pods, apiserver probes, Cilium health checks and localhost, so
   the cluster can't lock itself out.
2. SSH from listed sources, when `allowSshFrom` is set: port 22/TCP from
   those CIDRs. A bare IP becomes a `/32`.
3. The API server and etcd from the node IPs, when `apiserverSourceCIDRs` is
   set: ports 6443, 2379 and 2380/TCP from each node's public IP. Every
   node's kubelet dials the public failover IP, so every node IP has to be
   listed.
4. World: the ports in `publicPorts` (default 80 and 443), plus 22/TCP when
   `allowSshFrom` is empty.
5. ICMP echo from the world, for ping.

The chart also supports `dhcpServerCIDRs` and `privateCIDRs` rules.
clusteraid doesn't set them.

### Why 6443 isn't open to the world

During bootstrap the management cluster has to reach the API server on the
public failover IP, before NetBird exists, so the API server stays on a
public address. Moving it behind a private kube-vip address later isn't
possible without reissuing the API server certificates; that has to be
decided when the cluster is created.

So 6443 is never in the default `publicPorts`. Rule 3 opens it only to the
node IPs. Port 6443 is still protected by mTLS and RBAC; the host firewall's
job is to close every other port. To open the API server to the internet,
add `6443` to `hostNetworkPolicy.publicPorts` in `values-cilium.yaml` in
kubeaid-config.

## Settings in `general.yaml`

These live under `cloud.hetzner.bareMetal.firewall`:

| Key | Default | Purpose |
|---|---|---|
| `enabled` | `true` | Set `false` to leave the policy out, for example when an upstream firewall already fronts the cluster |
| `allowSshFrom` | `[]` | Limit SSH (22) on every node to these IPv4 addresses or CIDRs. A bare address means `/32`; host names aren't accepted. Empty allows SSH from anywhere |

`firewall.allowPublic` is left over from the Robot firewall. It's parsed and
validated, and only logs a warning when set. To open more public ports, add them to
`hostNetworkPolicy.publicPorts` in `values-cilium.yaml` in kubeaid-config.

## Why closing the public IPs doesn't break the cluster

- Pod and Service traffic between nodes stays on the vSwitch: the chart sets
  each node's kubelet `node-ip` to `bareMetalHosts[*].privateIP`.
- etcd and kubelet traffic that does use the public IPs is allowed by rules
  1 and 3.
- Only `hostNetwork` pods send internet traffic from the host's own
  network. Regular pods go out through Cilium's NAT or a load balancer.
- Access for people (`kubectl`, SSH, admin UIs) moves to NetBird.
