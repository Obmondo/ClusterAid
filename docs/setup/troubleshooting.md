# Troubleshooting

Recovery paths for recurring `clusteraid` bootstrap failures, so you don't
have to re-discover them from chat logs. Grouped by where the failure surfaces.

## Hetzner

### `CAX` server type not available in the datacenter

Bootstrap fails with `error during placement (resource_unavailable, ...)`.

- **Transient** — Hetzner is temporarily out of capacity for that type in that
  location. Retry, or pick a different location/type.
- **Misconfiguration** — the requested type isn't offered in that location
  (e.g. an Arm `CAX` type in an x86-only datacenter). It will never succeed as-is.

Fix: set a valid type in `Cloud.Hetzner.ControlPlane.HCloud.MachineType` (and the
node-pool equivalents) and re-run.

### `HCloudMachineTemplate.Spec is immutable` on ArgoCD sync after a config change

CAPH treats machine-template specs as immutable, so editing a template in place is
rejected on sync.

- **Post-bootstrap** — don't hand-edit the template; use `clusteraid cluster upgrade`,
  which rolls a new one.
- **Pre-bootstrap recovery** (the cluster isn't live yet) — delete the machines and the
  template, then re-run:

  ```bash
  kubectl delete machine -l cluster.x-k8s.io/cluster-name=<cluster>
  kubectl delete hcloudmachinetemplate <name>
  ```

- **Finalizer hangs** — only when you know the cloud-side server no longer exists:

  ```bash
  kubectl patch machine <name> --type=json -p='[{"op":"remove","path":"/metadata/finalizers"}]'
  ```

### Stuck at `NodeHealthy: Waiting for Cluster control plane to be initialized`

`Phase=Provisioned` + `InfrastructureReady=true` means the server is up but kubeadm
hasn't finished on the node.

SSH into the control-plane node via the bastion host (`<cluster-name>-bastion`) and inspect:

```bash
ssh -J root@<bastion-public-ip> root@<cp-private-ip>
cloud-init status
tail -100 /var/log/cloud-init-output.log
journalctl -u kubelet -n 100 --no-pager
ls /etc/kubernetes/    # admin.conf appears only once kubeadm init finishes
crictl ps -a           # are the kube-apiserver / etcd static pods running?
```

Common causes: no internet egress (HCloud nodes use their own public IPv4 for it, which
needs KubeAid 38.0.1 or newer), a stalled image pull, an etcd port-bind failure, or a cert SAN mismatch.

### Bastion host deleted manually from the HCloud console

`clusteraid` recreates it on the next run. Note that Hetzner's deletion-protection
toggle must set `delete` and `rebuild` together — if your `clusteraid` predates that
fix, toggle protection off manually before deleting.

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

## Sealed Secrets

- The Sealed Secrets controller has **different keys on the management vs the main
  cluster**; re-encryption happens during `SetupCluster` on the main cluster.
- If a re-run hits `sealed secrets values mismatch`, check the `# kubeaid-sha256:`
  cache header in each sealed-secret file in the kubeaid-config repo.

## ArgoCD

- **`Manifest generation error (cached)`** — the repo-server caches manifests; force a
  fresh comparison:

  ```bash
  kubectl annotate app <name> argocd.argoproj.io/refresh=hard --overwrite
  ```
