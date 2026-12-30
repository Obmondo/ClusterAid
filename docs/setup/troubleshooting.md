# Troubleshooting

Fixes for the bootstrap failures that keep coming back, grouped by where they
show up.

## Start here

1. Run `clusteraid config check`. It runs the checks bootstrap runs before it
   creates anything (the config files, Docker, both deploy keys, and the hosts
   on BYOH), lists every result instead of stopping at the first, and creates
   nothing.
2. Read the log. Each run writes one file to `logs/` in the cluster's
   directory (`~/.config/clusteraid/<cluster>/logs/` on Linux,
   `~/Library/Application Support/clusteraid/<cluster>/logs/` on macOS, or
   `<dir>/logs/` with `--configs-directory <dir>`). Bootstrap prints the path
   when it starts. The terminal shows progress and errors; the log has every
   step. With `--debug` the terminal shows the debug lines too.
3. Once the cluster exists, `clusteraid cluster status` shows the nodes, the
   Argo CD apps (the ones that aren't synced and healthy first), and the
   cert-manager certificates with their expiry dates.

## Configuration

| Message | Fix |
|---|---|
| `no config source` | No cluster has a saved config, or several do. Run `clusteraid config generate`, or pass `--cluster-name <name>` or `--configs-directory <path>`. See [Where files land](README.md#where-files-land) |
| `config files not found under …` | The directory has no `general.yaml` or no `secrets.yaml`. The message lists the clusters that have a saved config |
| `K8s … reached EOL on …` | Bootstrap refuses a Kubernetes version past end of life. Set `cluster.k8sVersion` to a newer minor version. Other commands only warn |
| `K8s version must be v1.35 or newer` | Same fix, but every command refuses these. See [Kubernetes version support](../reference/kubernetes-version-support.md) |
| `probing … for KubeAid version …` | The server can't be reached, or `forkURLs.kubeaid.url` needs a login. Use an HTTPS URL that can be read without one. On AWS, Azure, Hetzner and BYOH the control plane nodes clone KubeAid from it too, and they have no Git key |
| `KubeAid version … not found as a tag or branch` | `forkURLs.kubeaid.version` has a typo, or the tag isn't pushed |
| `… are both <key>. ArgoCD's key goes into the cluster and must be read-only` | The push key and the Argo CD key are the same file. Give `git.privateKeyFilePath` its own key: [Keys you already have](git-ssh-keys.md#keys-you-already-have) |
| `this token is not valid for …` | The Obmondo token expired, or belongs to another cluster than `--certname` names. Generate a new one in the portal |

## Docker

| Message or symptom | Fix |
|---|---|
| `docker isn't running`, though `docker ps` works | clusteraid doesn't read Docker contexts, which Colima, rootless Docker and Docker Desktop on Linux use. Run `export DOCKER_HOST=$(docker context inspect -f '{{.Endpoints.docker.Host}}')`, then the command again |
| `your user can't use docker` | Run `sudo usermod -aG docker $USER`, then log out and back in |
| `docker cgroup version is 1` | Kubernetes v1.35 and later don't run on cgroup v1. Switch the host to cgroup v2 (boot with `systemd.unified_cgroup_hierarchy=1`) and run the command again |
| The K3D cluster or the kube-prometheus build fails with a mount error, or a file that exists is missing inside the container | Docker installed with Snap can only mount non-hidden files under your home directory. Install Docker from Docker's own packages, or pass `--configs-directory` with a non-hidden directory under your home, such as `~/kubeaid/<cluster>` |
| `config generate` warns that Docker has less than about 4 GB of memory | A local cluster needs about 4 GB. Give Docker more memory, or the install may time out |

Generic bare metal and `local-k0s` don't need Docker when you pass
`--skip-monitoring-setup`.

## Deploy keys

Bootstrap checks both kubeaid-config keys before it creates anything. On
GitHub it adds a key the repository refuses and checks again, and makes Argo
CD's key read-only when it can push. `config check` changes nothing.

| Message | Fix |
|---|---|
| `ArgoCD's deploy key can't read <repo>` | Add the Argo CD public key to the repository as a deploy key, with write access off |
| `clusteraid can't push to <repo> with <key>` | Add the push key with write access on. GitHub can't change the access of a key you already added: delete it and add it again |
| `clusteraid can't push to <repo> with your SSH agent's keys` | The first agent key the server knows can't push. Check with `ssh -T git@github.com`, remove other keys with `ssh-add -d`, or use a push key file |
| `clusteraid pushes with <key>, which is also ArgoCD's deploy key` | Set `git.privateKeyFilePath` to a separate push key |
| `The server's host key isn't in git.knownHosts, or doesn't match it` | Add the output of `ssh-keyscan <host>` to `git.knownHosts` in `general.yaml`, one list item per line. If the key changed and you don't know why, ask the server's admin first |
| `clusteraid couldn't reach the Git server` | Check the network, a VPN or firewall, and the host and SSH port in `forkURLs.kubeaidConfig.url` |
| `GitHub didn't add <key>, it's on another repo or account already` | GitHub takes a key once. Run `config generate` again and create a new key, or remove it from the other place |
| `The server says the repo doesn't exist` | Check `forkURLs.kubeaidConfig.url`. GitHub says this too when the key belongs to another repository |
| `ArgoCD's deploy key can push to kubeaid-config`, or `… but can also push` in `config check` | A warning only. The key is stored in the cluster, so turn its write access off |
| `ArgoCD's deploy key is also clusteraid's push key` | A warning only. Push with a separate key, then turn the Argo CD key's write access off |

[Git and SSH keys](git-ssh-keys.md) has the details.

## The pull request

Bootstrap pushes the branch `kubeaid-<folder>-setup`, where `<folder>` is the
cluster's folder under `k8s/`. On GitHub it opens the pull request and merges it
itself. When it can't, it shows a box
with the link: merge the pull request there, then press ENTER. It then fetches
the default branch and checks that its change is there.

Which kind of merge to use is in the
[setup overview](README.md#the-pull-request).

| Message or symptom | Fix |
|---|---|
| `GPG commit signing failed` | Your Git config signs commits with a smartcard, and gpg's error is in the box. Plug the card in or touch it, then press ENTER. To go on unsigned, press Ctrl+C, unplug the card and run the command again |
| `⚠ GitHub didn't merge the pull request: …` | GitHub's reason follows, such as a required review, merge conflicts or a draft. Fix that, merge at the link, then press ENTER |
| `✗ Commit … isn't on "<branch>" yet. Merge the PR and try again.` | You pressed ENTER before the merge, or someone changed the same files on the default branch after it. Merge and press ENTER again, or press Ctrl+C and run the command again; it pushes a new branch if anything still differs |
| A link to open the pull request, though the repository is on GitHub | `git.disableGitHubApp: true` is set in `general.yaml`, the GitHub login was skipped, or the build has no GitHub App, such as one from `go build`. Merge at the link, or remove the setting and run the command again |

`--skip-pr-workflow` pushes straight to the default branch instead, with no
pull request.

## Hetzner

### DNS records

On Hetzner, bootstrap stops to wait for DNS: once for the control plane
hostname, pointing at the control plane load balancer, and on a VPN cluster
again for the Keycloak, NetBird, STUN and TURN hostnames, pointing at the
ingress load balancer. With more than one control plane node, STUN and TURN
point at a Floating IP instead, in a third wait. Each time it prints the A
records to add, and carries on by itself once they resolve through this
machine's resolver.

If they don't resolve within 10 minutes, it stops with `DNS verification timed
out after 10m0s`. Check the records with `dig +short <hostname>`. A resolver
that cached the old answer can keep returning it until its TTL runs out; flush
it, or wait, then run bootstrap again. The load balancers already exist and are
reused.

### `resource_unavailable` when creating servers

Bootstrap fails with `error during placement (resource_unavailable, ...)`.
Either Hetzner is out of that server type in that location for now, or the
location doesn't offer the type at all (an Arm `CAX` type in an x86-only
location, for example). Cluster API doesn't try that machine again by itself.

If the type is only sold out for now, wait a bit, then delete the failed machine
on the management cluster. Cluster API creates a new one in its place:

```sh
export KUBECONFIG=~/.config/clusteraid/<cluster>/kubeconfigs/management/host.yaml
kubectl -n capi-cluster get machines
kubectl -n capi-cluster delete machine <name>
```

Otherwise, set another `machineType` under `cloud.hetzner.controlPlane.hcloud`
or `cloud.hetzner.nodeGroups.hcloud`, or another location. Then delete the
template and the machines [as below](#hcloudmachinetemplatespec-is-immutable-when-argo-cd-syncs),
and run bootstrap again.

### `HCloudMachineTemplate.Spec is immutable` when Argo CD syncs

Cluster API machine templates can't be changed in place, so don't edit one in
kubeaid-config by hand. `clusteraid cluster upgrade` changes the Kubernetes
version and machine image by creating new templates and rolling the machines
onto them. On Hetzner that command is still in progress, not ready for general
use.

If the cluster never came up, delete the template and then the machines on the
management cluster, and run bootstrap again. In the other order, Cluster API
makes the new machines from the old template:

```sh
export KUBECONFIG=~/.config/clusteraid/<cluster>/kubeconfigs/management/host.yaml
kubectl -n capi-cluster get hcloudmachinetemplates
kubectl -n capi-cluster delete hcloudmachinetemplate <name>
kubectl -n capi-cluster delete machine -l cluster.x-k8s.io/cluster-name=<cluster>
```

If a Machine hangs on its finalizer and you know the server is already gone
from Hetzner:

```sh
kubectl -n capi-cluster patch machine <name> --type=json -p='[{"op":"remove","path":"/metadata/finalizers"}]'
```

### Stuck at `NodeHealthy: Waiting for Cluster control plane to be initialized`

`Phase=Provisioned` with `InfrastructureReady=true` means the server is up but
kubeadm hasn't finished on it. SSH to the server's public IPv4, or go through
the NAT gateway:

```sh
ssh -J root@<nat-gateway-public-ip> root@<cp-private-ip>
cloud-init status
tail -100 /var/log/cloud-init-output.log
journalctl -u kubelet -n 100 --no-pager
ls /etc/kubernetes/    # admin.conf appears once kubeadm init finishes
crictl ps -a           # are the kube-apiserver and etcd static pods running?
```

The usual causes are a stalled image pull, etcd failing to bind its port, or a
certificate SAN that doesn't match the control plane hostname.

### NAT gateway deleted in the HCloud console

clusteraid creates it again on the next run. Hetzner only accepts the delete
and rebuild protection flags together; a clusteraid from before that was
handled can't lift the protection, so turn it off in the console before you
delete the server.

## An unfinished pivot

Before it changes anything, bootstrap (and `cluster delete main`) checks where
the Cluster API objects are. It stops when a `clusterctl move` didn't finish,
when both clusters manage the main cluster, or when it can't tell. Follow
[Recover from an unfinished clusterctl move](../operations/clusterctl-move-recovery.md)
before you run either command again.

## Your own machines (local-k0s, BYOH, bare metal)

### `its modules are gone from /lib/modules`

A kernel update replaced the running kernel's modules, and the machine wasn't
rebooted. The CNI can't load the network modules it needs, so the nodes would never
get Ready (on k0s, kube-router logs `ipset: Kernel error received: set type not
supported`). Reboot the machine and run the command again.

It stops the run when the machine's node isn't Ready: a new machine, or one where
an earlier run failed on this. A machine whose node is Ready keeps the modules it
has loaded, so `cluster bootstrap` reruns and `cluster sync` go on with a warning.
Reboot it when you can.

`cluster upgrade` stops too, unless another Ready node has a kernel with its
modules. An upgrade restarts the network, which may need a module the machine
can't load. On a single node, local k0s included, that would take the cluster
down until a reboot, so reboot first.

### `the SSH host key of … isn't in knownHosts`

ClusterAid only connects to servers whose SSH host key is in `knownHosts`, under
`cloud.byoh.ssh` or `cloud.bare-metal.ssh` in `general.yaml`. `config generate`
saves the keys. A config from before that, or a host you added by hand, needs its
line added. The error prints the line, and the fingerprint to compare it with. On the
server, this shows its fingerprints:

```bash
cat /etc/ssh/ssh_host_*_key.pub | ssh-keygen -lf -
```

### `the SSH host key of … has changed`

You reinstalled the server, or another machine answers on its address. Compare the
fingerprint in the error with the server's own, as above. If they match, replace the
server's line in `knownHosts`. If they don't, don't continue: find out which machine
has the address.

## Sealed Secrets

The main cluster's Sealed Secrets controller gets the management cluster's
keys before it starts, so the files sealed during bootstrap decrypt on both
clusters. If a SealedSecret on the main cluster reports `no key could decrypt
secret`, compare the Secrets labelled `sealedsecrets.bitnami.com/sealed-secrets-key`
in the `sealed-secrets` namespace on both clusters.

Each sealed file in kubeaid-config starts with a `# kubeaid-sha256: <hash>`
line, the hash of the plaintext it was sealed from and the controller's
certificate. A re-run seals a file again only when that hash changes (new
plaintext, or a new controller key), so an unchanged config gives an empty
diff. Delete the line to force a file to be sealed again.

## Argo CD

`Manifest generation error (cached)`: the repo server caches rendered
manifests. Force a fresh comparison:

```sh
kubectl annotate app <name> -n argocd argocd.argoproj.io/refresh=hard --overwrite
```
