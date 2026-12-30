# Adding a Hetzner bare-metal worker with clusteraid

This is the usual way to add a worker to a Hetzner bare-metal cluster. To do
it by editing kubeaid-config without the CLI, see
[Adding a worker by hand](add-bare-metal-worker-manual.md). For how a node is
provisioned from start to finish, see
[Bare metal provisioning](../architecture/bare-metal-provisioning.md).

Adding a worker changes nothing else. The chart renders one
`HetznerBareMetalHost`, `HetznerBareMetalMachine`, `Machine` and
`KubeadmConfig` for each `bareMetalHosts` entry, so a new entry gives one new
node. Existing machines aren't touched: no control plane roll, no worker
restarts.

## Before you start, in Hetzner

1. The server exists in your Hetzner Robot account. Note its numeric server
   ID.
2. You have a free private IP from the vSwitch subnet
   (`cloud.hetzner.bareMetal.vSwitch.subnetCIDRBlock`) that no other host
   uses.

You don't attach the server to the vSwitch or collect its disk WWNs yourself:
the bootstrap run below does both.

## Steps

1. Add the host to its node group in the cluster's `general.yaml`:

   ```yaml
   cloud:
     hetzner:
       nodeGroups:
         bareMetal:
           - name: workers
             labels: {}
             taints: []
             zfs:
               size: 220
             bareMetalHosts:
               - serverID: "1414813"        # existing
                 privateIP: 10.0.1.4
               - serverID: "1500000"        # the new server
                 privateIP: 10.0.1.6
   ```

   Every file clusteraid writes to kubeaid-config is rendered from
   `general.yaml`, so the host goes here first.

2. Run the bootstrap command you created the cluster with again:

   ```sh
   clusteraid cluster bootstrap
   ```

   Before it touches the cluster, it boots each server that doesn't answer
   SSH into the Hetzner rescue system (a hardware reset, usually only the new
   server), scans the disks of every server, and shows you the storage layout
   to approve. Every host in a node group must put its ZFS pool on the same
   disk types (NVMe, SSD or HDD), so give the new server disks like the
   others in its group. It then attaches the new server to the vSwitch.

   > [!IMPORTANT]
   > If the cluster is locked down, first follow
   > [On a locked-down cluster](#on-a-locked-down-cluster).

   After that it renders the kubeaid-config files again, pushes the changes
   through a pull request as on the first run, and syncs the Argo CD apps.
   Two files change for a new worker:

   - `argocd-apps/values-capi-cluster.yaml` gets the new `bareMetalHosts`
     entry, with the WWNs of the OS disks clusteraid picked.
   - `argocd-apps/values-kubelet-csr-approver.yaml` gets the new server's
     public IP as a `/32` in `providerIpPrefixes`. clusteraid looks up each
     host's public IP in the Robot API. Without this entry the approver denies
     the new kubelet's serving certificate request, and `kubectl logs`,
     `exec` and `port-forward` to pods on the node fail with `Unauthorized`.
     That's the main reason to use the CLI rather than edit the files by
     hand.

3. CAPH takes over: rescue boot, install image, cloud-init, `kubeadm join`.
   Watch it:

   ```sh
   kubectl get hetznerbaremetalhosts -A    # new host: provisioning → provisioned
   kubectl get machines -A                 # new Machine: Provisioning → Running
   ```

## On a locked-down cluster

After the host firewall lockdown the API server only answers the cluster's own
nodes, and bootstrap connects to it from your machine. So take the lockdown off
for the run:

1. Reach the API over NetBird or an SSH tunnel, as in
   [Reach the API when it's closed to the internet](../setup/hetzner.md#reach-the-api-when-its-closed-to-the-internet).
2. Delete the policy:

   ```sh
   kubectl delete ciliumclusterwidenetworkpolicy kubeaid-host-firewall
   ```

   Every port on the nodes' public IPs is now open, so start the run right away.
3. Run `clusteraid cluster bootstrap`. It writes the policy as off to
   kubeaid-config and offers the lockdown again at the end. Accept it, and merge
   its pull request.

## Check the node

```sh
# Node joined, Ready, and has the vSwitch IP as InternalIP:
kubectl get nodes -o wide

# Its kubelet serving CSR got approved (not Denied):
kubectl get csr | tail

# Pods on the new node resolve cluster Services (not the node's 1.1.1.1):
kubectl run dnstest --rm -it --restart=Never \
  --overrides='{"spec":{"nodeName":"<new-node-name>"}}' \
  --image=busybox -- cat /etc/resolv.conf
#   -> nameserver 10.96.0.10

# The streaming path works (exercises the serving cert):
kubectl logs -n kube-system --tail=1 <any-pod-on-the-new-node>
```

If the node joined but `kubectl logs` fails with `Unauthorized`, look at
`kubectl get csr`. A `Denied` request from the new node means the server's
public IP isn't in `providerIpPrefixes` in
`argocd-apps/values-kubelet-csr-approver.yaml`, or that change isn't synced
yet.
