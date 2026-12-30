# After bootstrap: VPN cluster

When `clusteraid cluster bootstrap` finishes for a VPN cluster with a managed
Keycloak, it prints a "Bootstrap complete" box with the Keycloak and NetBird
URLs, then the next steps with the Keycloak admin password. This guide covers
what you do next to let people onto the cluster.

For how the pieces fit together, see
[Keycloak bootstrap](../architecture/keycloak-bootstrap.md) and the
[NetBird VPN architecture](../architecture/netbird-vpn-architecture.md).

## What bootstrap set up

| Component | Where | Managed by |
|---|---|---|
| Keycloak admin console | `https://keycloak.<vpn-dns>/auth/admin/` | You |
| NetBird dashboard | `https://netbird.<vpn-dns>/` | You |
| The cluster's realm, for example `acme` for `keycloak.vpn.acme.com` (set `cluster.keycloak.realm` to choose another) | Keycloak | clusteraid |
| OIDC client `netbird-client` (public, device flow and PKCE) | The realm | clusteraid |
| OIDC client `netbird-backend` (confidential, service account) | The realm | clusteraid |
| OIDC client `kubernetes-<cluster>` (public, PKCE). A leftover from kubelogin, no longer used for cluster access | The realm | clusteraid |
| Client scope `api` (audience mapper to `netbird-client`) | The realm | clusteraid |
| Client scope `groups` (group membership mapper to the `groups` claim) | The realm | clusteraid |
| Public interface of the kube-apiserver load balancer | HCloud | Turned off at the end of bootstrap, once the NetBird API key is set. Reach the API through the NetBird mesh. A single-node cluster has no such load balancer |
| Traefik ingress load balancer | HCloud | Public. This is how you reach the Keycloak and NetBird pages |

Nothing else needs the public kube-apiserver any more. Once step 4 works, use
that kubeconfig for daily work, but keep the one bootstrap wrote,
`~/.config/clusteraid/<cluster>/kubeconfigs/main.yaml`. clusteraid finds the
cluster with it. Without the file, the next bootstrap builds a new cluster.

## Before the panel: the NetBird API key

The netbird-operator on the cluster needs a NetBird API token to start. On a
new VPN cluster there's none yet, so before the panel bootstrap prints "Create
your Keycloak login first" and "NetBird operator API key required", with the
steps:

1. Create a Keycloak user, as in [step 1](#1-sign-in-to-keycloak-and-create-the-first-user).
   The NetBird dashboard signs you in through Keycloak.
2. In the NetBird dashboard, go to **Users**, open the **Service Users** tab, and
   create a service user with the **Admin** role.
3. Open the new user and click **Create Access Token**. Set **Expires in** to 365
   days, the longest it takes, and note the date: the operator needs a new token
   by then. The token is shown only once.

Then pick one of:

- Paste the token now. clusteraid creates the `netbird/netbird-mgmt-api-key`
  Secret and goes on. That Secret doesn't survive a rebuilt cluster: also put
  the token in `secrets.yaml` as `netbird.apiKey`.
- Wait here while you create the Secret yourself, through `secrets.yaml` or
  kubectl. Bootstrap checks every 10 seconds, for up to 30 minutes.
- Skip. The control plane load balancer's public interface stays on. Set the
  token later and run bootstrap again to turn it off.

## 1. Sign in to Keycloak and create the first user

Open the Keycloak URL from the bootstrap panel and sign in as `admin` with the
password the panel printed. If you missed it, SSH to a control plane node
through the NAT gateway (see [Break-glass](#break-glass-reaching-the-cluster-when-netbird-is-down))
and run:

```sh
sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get secret -n keycloakx keycloak-admin \
  -o jsonpath='{.data.KEYCLOAK_PASSWORD}' | base64 -d
```

Then:

1. In the realm list at the top left, switch from `master` to the cluster's
   realm. Every step below happens in that realm, not in `master`.
2. Go to **Users > Add user**. Fill in the username, email and name, set
   **Email verified** to **On** (without an SMTP server the user would be stuck on a
   "verify your email" page), and save.
3. On the **Credentials** tab, set a password. Untick **Temporary** unless the user
   should change it on first login.

Repeat for each person who needs access.

Creating users one by one is fine for a small team. For a bigger one, connect
the realm to the identity source you already have:

- Identity provider: in the realm, go to **Identity providers** and add Google,
  Microsoft Entra, GitHub, or any OIDC or SAML provider. Users sign in there,
  and Keycloak creates a local account on their first login.
- LDAP or Active Directory: in the realm, go to **User federation > Add LDAP**.
  Keycloak reads the existing directory, and you add users there.
- Self-registration: go to **Realm settings > Login** and turn on
  **User registration**. The login page gets a **Register** link. Combine it
  with the **Email verified** requirement and NetBird's **JWT allow groups** from
  step 2, so strangers can't join the mesh.

clusteraid doesn't set any of these up, because every organisation's identity
setup is different.

## 2. Set up groups (optional)

Skip this with one or two users who should all have full access. Come back
when you need someone who can join the mesh but isn't a cluster admin.

Keycloak groups decide who can join the NetBird mesh. The `groups` client
scope puts a `groups` claim on every token, and NetBird Management admits only
tokens that carry an allowed group.

The kube-apiserver doesn't read that claim, because it runs no OIDC. kubectl
reaches it over the mesh through the netbird-operator's clusterProxy, which
knows you by your NetBird identity and impersonates your NetBird groups into
Kubernetes RBAC (step 4). So for kube API access, the group that counts is the
NetBird group mapped in `cluster.netbird.clusterProxy.rbac`. NetBird can sync
its groups from the Keycloak `groups` claim, so the names can be the same.

1. In the realm, go to **Groups > Create group**.
2. Pick names, for example:
   - `mesh-users`: allowed to join the NetBird mesh
   - `cluster-admins`: mapped through NetBird and the clusterProxy to
     Kubernetes `cluster-admin`
   - `cluster-viewers`: mapped to read-only access
3. Go to **Users**, pick a user, open the **Groups** tab, choose **Join Group** and
   select the group.

For mesh access, in the NetBird dashboard at `https://netbird.<vpn-dns>/`:

1. Go to **Settings > Groups**, and turn on **Enable JWT group sync**.
2. Set **JWT claim** to `groups`.
3. Set **JWT allow groups** to the Keycloak groups you want to admit, such as
   `mesh-users`. NetBird Management then rejects `netbird up` for anyone whose
   `groups` claim has none of them.

For kube API access, turn on the clusterProxy and map the NetBird groups to
ClusterRoles in `general.yaml`. `config generate` doesn't write this block.
The netbird-operator renders the bindings:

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

Run `clusteraid cluster bootstrap` again to render it into kubeaid-config. It
needs to reach the API server, so turn the load balancer's public interface on
first, as in [path 3](#path-3-turn-the-load-balancers-public-interface-back-on).
Bootstrap turns it off again at the end. A single-node cluster doesn't need
this. You can also write a `ClusterRoleBinding` with a `Group` subject named after
the NetBird group yourself, and keep it in kubeaid-config.

## 3. Join the NetBird mesh

On every machine that should be on the mesh:

1. Install the [NetBird client](https://docs.netbird.io/get-started/install).
2. Run:

   ```sh
   netbird up --management-url https://netbird.<vpn-dns>
   ```

3. The NetBird client opens a browser for the OAuth 2.0 device flow
   (RFC 8628). Sign in as the Keycloak user from step 1.
4. NetBird Management checks the token (signature, audience
   `netbird-client`, expiry), finds or creates the NetBird user for its `sub`
   claim, and, if you set **JWT allow groups** in step 2, rejects a token without
   an allowed group. It never changes anything in Keycloak.
5. The first time someone signs in, approve them: in the NetBird dashboard, go
   to **Users** and click **Approve**. NetBird holds every user after the first
   until an admin does that.
6. The machine is on the mesh. `netbird status` on another peer shows it.

### Servers without a browser

`netbird up` works the same on a server: it prints a URL and a code, you open
the URL on any machine with a browser, sign in and enter the code.

For unattended joins (CI, baked images), create a setup key in the NetBird
dashboard (**Settings > Setup Keys > Create Setup Key**) and run
`netbird up --management-url https://netbird.<vpn-dns> --setup-key <key>`. Setup
keys skip OIDC entirely.

## 4. Use kubectl over the mesh

The kube-apiserver's public interface is off by now, and it runs no OIDC.
kubectl reaches it over the NetBird mesh through the netbird-operator's
clusterProxy, a mesh peer that forwards to the API server and impersonates
your NetBird identity.

1. Turn on the clusterProxy in `general.yaml` (step 2).
2. Join the mesh (step 3).
3. Write the kubeconfig with the NetBird CLI:

   ```sh
   netbird kubernetes write-kubeconfig <cluster-name>
   ```

Its server is the clusterProxy's mesh address. There's no kubelogin, browser
or OIDC token involved: being on the mesh is the credential, and the
clusterProxy maps your NetBird groups to RBAC as set up in step 2.

## What you can put away

- The Keycloak admin password. Keep it in a password manager, out of your
  shell history. Day-to-day work uses your own user from step 1.
- Setup keys. They're single-use unless you tick **Reusable**, and expire after
  seven days by default. Make one per machine, not one per team.
- The control plane load balancer's public interface. Every bootstrap re-run
  turns it off again, so you can turn it on for an emergency and the next run
  closes it.

## Break-glass: reaching the cluster when NetBird is down

A single-node cluster has no NAT gateway and no control plane load balancer. Its
API server stays on the node's public IP, so your normal kubeconfig keeps
working and you can SSH straight to that IP: leave out the `-J root@$NATGW`
below, and skip path 3.

On other VPN clusters, every server is reachable over SSH from the NAT gateway,
with the key you provisioned it with. That path works whether or not Kubernetes, NetBird or
Keycloak is healthy; it only needs the NAT gateway and the HCloud private
network.

Day to day, kubectl goes through the mesh. When the mesh breaks (NetBird
Management crashing, the Keycloak database down, an expired token), use one of
the three paths below, depending on how bad things are.

### Values you need

| Value | Where to find it |
|---|---|
| `<nat-gw-ip>` | `hcloud server list \| grep nat-g`, the public IPv4 |
| `<cp-private-ip>` | `hcloud server list \| grep control-plane`, or `kubectl get node -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}'` |
| `<cp-lb-id>` | `hcloud load-balancer list \| grep <cluster-name>`, the first column |
| Your SSH key | `cloud.hetzner.sshKeyPair.privateKeyFilePath` in `general.yaml` |

Set them once so the commands below paste as they are:

```sh
export NATGW=<nat-gw-ip>
export CP=<cp-private-ip>
export CPLB=<cp-lb-id>
export HCLOUD_TOKEN=<token>     # needs read and write on load balancers
```

### Path 1: SSH to the control plane

The quickest way to run one kubectl command or read logs on the node:

```sh
ssh -J root@$NATGW root@$CP
# on the control plane node:
sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes
sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n netbird logs deploy/netbird-management
```

The client certificate in `/etc/kubernetes/admin.conf` is cluster-admin and
doesn't depend on OIDC, Keycloak or NetBird.

For repeated use, add this to `~/.ssh/config`:

```
Host vpn-natgw
  HostName     <nat-gw-ip>
  User         root
  IdentityFile <your SSH key>

Host vpn-*
  ProxyJump    vpn-natgw
  User         root
  IdentityFile <your SSH key>
```

Then `ssh vpn-cp` works once `vpn-cp` resolves to the control plane's private
IP, for example through `/etc/hosts`.

### Path 2: kubectl from your laptop through an SSH tunnel

For full kubectl on your laptop (completion, k9s, plugins) without opening the
public load balancer.

The API server's certificate always includes `kubernetes` in its SANs. Point
the kubeconfig at `https://kubernetes:<port>`, map that name to `127.0.0.1`,
and tunnel the port to the API server; TLS then verifies.

1. Map the name, once, and pick a free local port:

   ```sh
   echo '127.0.0.1 kubernetes' | sudo tee -a /etc/hosts
   export LOCAL_PORT=63422
   ```

2. Copy the admin kubeconfig off the control plane node, once:

   ```sh
   scp -J root@$NATGW root@$CP:/etc/kubernetes/admin.conf ~/.kube/netbird-admin.conf
   ```

3. Point it at the tunnel:

   ```sh
   sed -i.bak "s|server: https://.*:6443|server: https://kubernetes:$LOCAL_PORT|" \
     ~/.kube/netbird-admin.conf
   ```

4. Open the tunnel in the background (`-f` backgrounds after login, `-N` opens
   no shell):

   ```sh
   ssh -fN -L $LOCAL_PORT:127.0.0.1:6443 -J root@$NATGW root@$CP
   ```

5. Use kubectl:

   ```sh
   export KUBECONFIG=~/.kube/netbird-admin.conf
   kubectl get nodes
   kubectl -n netbird logs deploy/netbird-management
   ```

Stop the tunnel with:

```sh
pkill -f "ssh -fN -L $LOCAL_PORT"
```

### Path 3: turn the load balancer's public interface back on

When the other paths are too slow and you need the API on the internet for a
few minutes. This undoes what bootstrap did at the end:

```sh
hcloud load-balancer enable-public-interface $CPLB
# incident work: your normal kubeconfig works again
hcloud load-balancer disable-public-interface $CPLB
```

Run the second command when you're done. Until then, or until the next
`clusteraid cluster bootstrap` turns it off, the API is open to the internet.

### Partial failures

Every server on the private network is reachable from the NAT gateway with the
same key, whatever else has failed.

- One worker dead, control plane fine: SSH to the control plane and use
  `admin.conf` to `kubectl drain` and `kubectl delete node` it. Cluster API
  creates a replacement.
- A control plane node dead, with an HA control plane: SSH to a surviving
  control plane node and use its `admin.conf`. When etcd has lost its quorum, see
  [Recover the control plane](../operations/recover-control-plane.md).
- The whole cluster gone, kubeaid-config intact: remove the old
  `~/.config/clusteraid/<cluster>/kubeconfigs/main.yaml`, then run
  `clusteraid cluster bootstrap` again with the same `general.yaml`. It builds
  the cluster again from the existing kubeaid-config, and reuses the HCloud
  load balancer and network if they still exist. The Keycloak and NetBird databases start
  empty. If you set up backups in `config generate`, use
  [`clusteraid cluster recover`](../operations/rebuild-a-cluster.md) instead: it
  restores the sealed-secrets keys and both databases from the buckets.

### Keep these outside the cluster

Store these where your team keeps recovery material, such as a password
manager:

1. The SSH private key for the HCloud servers.
2. A copy of `/etc/kubernetes/admin.conf` from a control plane node, with the
   cluster CA. Copy it again after a control plane roll.
3. The Keycloak admin password, for when Keycloak itself is what's broken.

Without them the break-glass paths still work (`kubeadm` on the node can
create a new `admin.conf`), just more slowly.

## Troubleshooting

### `netbird up` fails with "invalid JWT token audience field"

The `api` scope's audience mapper points at the NetBird Management URL instead
of the `netbird-client` client ID. Current clusteraid sets it correctly. On a
cluster bootstrapped before that fix, change it by hand: in Keycloak, open the
realm, then **Client scopes** > `api` > **Mappers** >
**Audience for NetBird Management API**. Set **Included Client Audience** to
`netbird-client`, clear **Included Custom Audience**, and save.

### `netbird up` fails with "Device Authorization Grant. The flow is disabled"

`netbird-client` doesn't have the device flow turned on. Current clusteraid
turns it on. On an older cluster: in Keycloak, open the realm, then
**Clients** > `netbird-client` > **Capability config**, tick
**OAuth 2.0 Device Authorization Grant** and save.

### kubectl says "Forbidden"

Your NetBird group has no RBAC binding: the `clusterProxy.rbac` mapping from
step 2 is missing, or your group isn't in it. From a working admin context,
check what the group can do:

```sh
kubectl auth can-i --list --as=test --as-group=<your-netbird-group>
```

### `netbird up` works, but the peer can't see other peers

Being on the mesh isn't enough: NetBird's access control policies decide which
peers can reach which. Check **Access Control > Policies** and
**Network Routing > Routes** in the NetBird dashboard.
