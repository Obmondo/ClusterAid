# Rebuild a cluster from its backups

Use this when the whole cluster is gone, or broken for good. `clusteraid cluster recover` makes the servers again, puts
the sealed-secrets keys back, restores the disks and databases, and starts the apps.

A rebuild is the last resort. Check first whether less is enough:

| What's wrong | Use |
|---|---|
| Data in a Postgres database is wrong or lost, and the cluster runs | `--kind restore-in-place` |
| etcd lost its quorum, and the workers are fine | `--kind control-plane` (see [Recover the control plane](recover-control-plane.md)) |
| One node is broken | Nothing here: Cluster API replaces it |
| The cluster is gone | `--kind disaster-recovery`, this guide |
| Nothing: you want to know whether the backups work | `--kind drill` (see [Recovery drill](recovery-drill.md)) |

> A rebuild has been tested against stand-ins, not yet on a real cluster of every provider. Run a drill before you need
> the real thing.

## Before you start

You need:

- A terminal on a machine that reaches the backup buckets, the git server and the cloud provider.
- Docker, running on that machine. Recover starts a temporary K3D cluster there.
- Write access to `kubeaid-config`. Recover reads the cluster's `general.yaml` from there when this machine has none.
  With a checkout on this machine, point `--configs-directory` at the cluster's folder in it.
- The cluster's `secrets.yaml`, with the cloud credentials and the keys of the backup buckets. It's never in git, so
  keep a copy in a safe place outside the cluster. When it isn't on this machine, recover asks for your copy.
- Without that file, its values: the cloud login and the keys of the backup buckets. Recover asks for them, and reads
  the secrets that bootstrap generated back from `kubeaid-config`, with the sealed-secrets keys in the backups. If it can't
  read one back, it asks you to paste it. It can also make NetBird's keys anew, and says what that breaks. Keycloak's
  passwords can't be new: the restored Keycloak keeps the old ones.
- The SSH keys that `general.yaml` names. A `general.yaml` from another computer names that computer's files. Recover
  asks for each one that isn't on this machine. For git and the servers, your YubiKey or SSH agent works too. For Argo CD
  it can make a new key, which you add to the repository, read-only.
- Backup settings in `general.yaml` (`cloud.disasterRecovery`). Without them, recover stops before it asks for anything.
- KubeAid 42.1.0 or newer in `general.yaml`.
- Someone who can merge pull requests in `kubeaid-config`. There are up to three.
- Access to DNS, in case the ingress IP changes.

## 1. Make sure the old cluster is off

Two clusters that write to the same buckets spoil the backups.

| Provider | What to do |
|---|---|
| Hetzner cloud | Power off the old servers in the Hetzner console. Recover checks, and stops while one runs. Keep them until the new cluster works |
| Hetzner bare metal and hybrid | Leave the bare-metal servers to recover. After you confirm, it restarts them into the rescue system and wipes their disks. Power off a hybrid cluster's cloud servers yourself |
| EKS | Delete the old EKS cluster and its EC2 servers in the AWS console. Recover checks |
| AWS and Azure, self-managed | Stop the old servers yourself. Recover doesn't check these |

AKS can't be rebuilt from backups yet, because ClusterAid can't set backups up there.

Bare metal: the disks of the old servers are wiped. If one holds something that isn't in a backup, copy it first. To
rebuild on other servers, put those in `general.yaml` before you start: replaced servers are stopped, but their disks
stay as they are.

## 2. Start

```bash
clusteraid cluster recover --kind disaster-recovery
```

It asks which cluster. If this machine has no config for it, pick "Another one…" and type its name.

If someone else already recovers the cluster, it says who and since when, and stops unless you take over.

## 3. Read the checks

Recover first shows what the backups can bring back:

- Secrets: how many SealedSecrets open with the backed-up keys. One that was sealed after the last key backup can't
  be opened. You can go on without it, and seal it again afterwards.
- Databases: up to when each Postgres can be restored, and whether log files are missing.

If its keys can't read an app's bucket, it asks for keys that can. Leave the question empty to go on without that
database. If the bucket's S3 store doesn't answer at all, recover stops and changes nothing: run it again once the
store is up.

## 4. Choose

- Disks, on AWS and Azure: which Velero backup. The newest is the default.
- Each Postgres: its latest point, a time you type, or empty.
- MongoDB, OpenSearch, MariaDB, and Postgres with only dumps: nothing to choose. The newest dump or snapshot is used.

## 5. Read the plan, then confirm

The plan has two parts. "You lose" is what changed after each backup. "What happens" is each step, yours included.

Nothing has changed until now. Type the cluster's name to start.

## 6. While it runs

Keep the terminal open. It stops and waits for you at these points:

1. Merge the pull request with the recovery settings.
2. Merge the one with the cluster's address, if it changed.
3. Update DNS, if the ingress IP changed.
4. Merge the one with the normal settings, once the apps are up. Always merge this one: until then, the next recover
   thinks this one isn't finished.

If a Postgres doesn't come back, it asks what to do. If a dump doesn't load, the rebuild goes on, and the app stays off so
that it doesn't fill the empty database.

If it stops, run the same command again. It finds the plan in `kubeaid-config` and carries on.

## 7. Afterwards

The last screen lists what came back, what didn't, and what's left to do. It's also saved next to the run's log.

- [ ] Do the steps it lists, such as loading a dump again or sealing a secret again.
- [ ] Sign in to the apps and look at the data.
- [ ] Let recover delete the K3D cluster on your machine. It holds the sealed-secrets keys.
- [ ] The next day, run `clusteraid backup status`, to see that new backups arrive.
- [ ] Delete the old servers once you're sure.

## What a rebuild doesn't bring back

- Disks on Hetzner that aren't a database's. Velero backs up disks only on AWS and Azure.
- MariaDB to a point in time. That's planned; its newest dump is restored.
- A database whose dumps recover can't match to it for sure. It's listed in the plan with the reason and, when they're
  known, the place of its backups.
- Anything written after the last backup.
