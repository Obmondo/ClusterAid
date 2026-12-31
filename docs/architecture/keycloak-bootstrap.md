# Keycloak bootstrap on a VPN cluster

How `clusteraid cluster bootstrap` sets up Keycloak on a VPN cluster. What
NetBird and Keycloak give users is in
[NetBird VPN architecture](netbird-vpn-architecture.md).

Keycloak is NetBird's login provider and nothing else. No cluster's
kube-apiserver trusts Keycloak: people reach clusters through the NetBird
cluster proxy (see the [post-bootstrap guide](../setup/post-bootstrap.md)).
Earlier versions also wired kube-apiserver to Keycloak with OIDC; that was
removed in v0.29.6.

## Managed or external

Every VPN cluster needs a `cluster.keycloak` block, and workload clusters
must not have one. `cluster.keycloak.mode` picks who runs Keycloak:

| Mode | What clusteraid does |
|---|---|
| `managed` | Installs Keycloak on the VPN cluster with KubeAid's `keycloakx` chart (Postgres through CloudNativePG), generates the admin password, and creates the realm and clients |
| `external` | Uses a Keycloak you already run. You create the realm and clients before bootstrap, and give clusteraid the client secret |

Both modes install the rest of the VPN stack: CloudNativePG for NetBird's
Postgres, Traefik, the Let's Encrypt issuer, the NetBird Sealed Secrets and
the NetBird app.

## Settings

```yaml
cluster:
  type: vpn
  acmeEmail: ops@acme.com          # Let's Encrypt account, required
  keycloak:
    mode: managed                  # or external
    dns: keycloak.vpn.acme.com     # required
    realm: acme                    # optional, derived from dns
  netbird:
    dns: netbird.vpn.acme.com      # required
    dnsZone: mesh.acme.com         # the domain peers resolve under
```

When `realm` is empty, clusteraid derives it from `dns`: it takes the
registrable domain (with `golang.org/x/net/publicsuffix`, so `.co.uk` works)
and keeps its first label. `keycloak.vpn.acme.com` becomes `acme`, and
`keycloak.foo.co.uk` becomes `foo`.

## Generated secrets

For a VPN cluster, clusteraid fills in missing secret values in
`secrets.yaml` before it renders anything, and writes them back to the file
(`FillMissingSecrets` in
[`pkg/config/parser/fill_secrets.go`](../../pkg/config/parser/fill_secrets.go)).
It only adds missing keys and keeps your comments. Because the values are
saved, a re-run renders the same plaintext and the Sealed Secrets don't
change.

| Value | Where it goes |
|---|---|
| Keycloak admin password (managed only) | The `keycloak-admin` Sealed Secret in the `keycloakx` namespace |
| `netbird-backend` client secret | The `netbird` Sealed Secret, and the Keycloak client created with the same value |
| NetBird datastore key, relay and TURN passwords | The `netbird` and `netbird-turn-credentials` Sealed Secrets |

The `netbird-backend` client secret is set on the Keycloak client when it's
created, instead of letting Keycloak generate one. That way the Sealed
Secret in Git and the client in Keycloak hold the same value after one push.
In external mode clusteraid can't create that client, so
`keycloak.netBirdBackendClientSecret` must be in `secrets.yaml`; validation
stops the run without it.

NetBird's Postgres connection string is the one value clusteraid can't
know in advance: CloudNativePG generates the password. After NetBird syncs,
clusteraid waits for it, patches it into the `netbird` Secret, and renders
it into the Sealed Secret on later runs.

Once all apps have synced, bootstrap starts the first backups. With
`cloud.disasterRecovery.databaseBackups` set, that's a CloudNativePG base
backup and a dump of NetBird's database, and of Keycloak's in managed mode.
With the sealed-secrets key backup turned on, it also runs the first
`backup-sealed-secrets` job.

## Order during bootstrap

Bootstrap syncs the VPN apps in a fixed order, and some steps wait on the
one before:

1. `ccm-hcloud`, so the ingress load balancer gets an IP.
2. Traefik, then a wait until your DNS records point at that IP.
3. cert-manager.
4. CloudNativePG.
5. `keycloakx` (managed mode). After it syncs, clusteraid waits for the app
   to be healthy and for the `keycloak-tls` certificate, then creates the
   realm and clients (below).
6. NetBird. NetBird Management starts against clients that already exist.

After all apps sync, in managed mode clusteraid checks the Keycloak realm,
the NetBird dashboard and the NetBird Management API from outside, before it
turns off the control plane load balancer's public interface.

## What gets created in the realm

clusteraid logs in to `https://<keycloak.dns>/auth` as `admin`, with the
password from the `keycloak-admin` Secret, and reconciles these with
[gocloak](https://github.com/Nerzal/gocloak) (code in
[`pkg/keycloak`](../../pkg/keycloak) and
[`pkg/core/keycloak_bootstrap.go`](../../pkg/core/keycloak_bootstrap.go)):

| Resource | Purpose |
|---|---|
| Realm | Named from `cluster.keycloak.realm` |
| Client `netbird-client` (public) | Browser login for the NetBird dashboard, and the device login `netbird up` uses |
| Client `netbird-backend` (confidential, service account on) | NetBird Management's own client, for looking up users and groups. Its service account gets `view-users` on `realm-management`, so there's no separate `netbird` user with a password to keep |
| Client scope `api` | Carries an audience mapper so tokens are accepted by NetBird Management |
| Client scope `groups` | Puts the user's Keycloak groups in a `groups` claim, which NetBird's JWT group sync reads |
| Client `kubernetes-<cluster>` (public) | Still created with the `api` and `groups` scopes, but nothing uses it since kube-apiserver no longer trusts Keycloak |

Re-running bootstrap is safe: each `Reconcile*` call creates its resource if
it's missing and leaves an existing realm, client or scope as it is, apart
from these repairs:

- redirect URIs missing from `netbird-client` are added, and its device login
  is turned on;
- the scopes' mappers are set back to what NetBird needs;
- missing default scopes and the `view-users` role are assigned again.

An existing `netbird-backend` client keeps its secret, so changing the secret
in `secrets.yaml` means changing it in Keycloak too.

Keycloak can report healthy before its admin API answers, so the login and reconcile
are retried for about a minute.

clusteraid doesn't create users or groups. There's also no continuous
reconciler: other changes made in the Keycloak admin UI stay.

## External mode

The realm and clients must exist in your Keycloak before bootstrap, or
NetBird Management can't log in. The list of what to create is in the
[NetBird chart README](https://github.com/Obmondo/KubeAid/blob/master/argocd-helm-charts/netbird/README.md#keycloak-realm-prerequisites):
the same clients, scopes, mapper and role grant managed mode creates.

Your Keycloak has to serve its pages under `/auth`, because clusteraid gives
NetBird addresses that start with `https://<keycloak.dns>/auth/`. Keycloak 17
and newer leave that path out by default. Set it with
`--http-relative-path=/auth`, or `KC_HTTP_RELATIVE_PATH=/auth` in a container.

```yaml
# general.yaml
cluster:
  type: vpn
  acmeEmail: ops@acme.com
  keycloak:
    mode: external
    dns: auth.acme.com
    realm: acme
  netbird:
    dns: netbird.vpn.acme.com
    dnsZone: mesh.acme.com
```

```yaml
# secrets.yaml
keycloak:
  netBirdBackendClientSecret: <from your Keycloak admin UI>
```

clusteraid then skips the `keycloakx` app, the admin Secret and the realm
reconcile. Everything else runs as in managed mode.

## Adding users

Users are managed in Keycloak, by you:

1. Open `https://<keycloak.dns>/auth/admin` and log in as `admin`. The
   bootstrap closing screen prints the password.
2. Create a user, or let users sign in through an upstream identity
   provider if you've set one up.
3. Put the user in Keycloak groups. NetBird reads the `groups` claim once
   you turn on **Enable JWT group sync** in the NetBird dashboard (see
   [set up groups](../setup/post-bootstrap.md#2-set-up-groups-optional)),
   and NetBird policies refer to the same group names, so membership is
   managed in one place.
4. After the user's first sign-in to NetBird, approve them in the NetBird
   dashboard under **Users**. Only the first user gets in without that.

Use `admin` only for Keycloak administration, not as your everyday user.

## Why gocloak in clusteraid

clusteraid calls Keycloak's admin API from your machine, only during
bootstrap, so no in-cluster component holds admin credentials to call it.
The alternatives looked at:

- Crossplane's Keycloak provider: needs Crossplane, the provider and a
  permanent admin Secret in the cluster, only to call one API.
- The official Keycloak operator: its CRDs only manage Keycloak instances
  the operator deployed itself, not a Helm install.
- Red Hat's realm operator: fits, but unmaintained since 2022.
- `kubeaid-agent` calling the admin API: would keep admin credentials in a
  pod all the time.

## Possible later work

- Creating the first Keycloak user from clusteraid instead of the admin UI.
- Upstream identity providers (Google, Azure, Okta) set from
  `general.yaml`; gocloak supports them.
- Running the reconcile on a schedule if manual edits in Keycloak become a
  problem.
