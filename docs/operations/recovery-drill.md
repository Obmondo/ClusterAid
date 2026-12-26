# Recovery drill

`clusteraid cluster recover --kind drill` builds a throwaway copy of a cluster beside the live one, restores its
databases there from their backups, reports which came back, and then offers to delete the copy. The live cluster
keeps running and isn't changed.

It works for Hetzner cloud (hcloud) VPN clusters with database backups, on KubeAid 42.1.0 or newer. It needs a
terminal to ask its questions on.

## What the copy is

| | |
|---|---|
| Servers | One control plane and one worker, a load balancer, a network and a disk for each database, all in the live cluster's Hetzner project and all with the drill's own name. Hetzner bills them until the drill is deleted |
| Git | Its own folder and its own branch in `kubeaid-config`. The branch is never merged |
| On your machine | A K3D cluster `mgmt-<drill>` and the folder `drills/<drill>` in the cluster's folder |
| Left out | Keycloak, NetBird and every other app, all backups, DNS, certificates and alerts |

Before it asks anything, the drill checks that the backed-up keys open every SealedSecret in `kubeaid-config`, and that
no log files are missing from the database backups. A real recovery starts with the same checks.

A database that "came back" is one whose Postgres started from the backup. The drill doesn't check the rows: look at
them before you delete it.

## What the copy can reach

- **It holds the live Hetzner API token.** The copy's servers are made in the live project, and Hetzner tokens cover a
  whole project.
- **Its Kubernetes API is on the internet**, behind login, and the copy holds the live data. Delete the drill when
  you're done with it.
- **It holds keys to the backups bucket.** The drill asks for keys that can only read it. Without such keys it uses the
  live ones, which can also write, once you type the live cluster's name.
- **It holds Argo CD's deploy keys**, for `kubeaid-config` and for a private KubeAid fork. The drill refuses to start
  when one of them can push. See [Git and SSH keys](../setup/git-ssh-keys.md).

## Deleting it

The drill asks at the end, and also when it fails or you press Ctrl+C. If you keep it, run the same command again on
the same machine: it finds the drill and asks again. It deletes only what carries the drill's name.
