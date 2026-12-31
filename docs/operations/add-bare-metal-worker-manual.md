# Adding a Hetzner bare-metal worker by hand

This adds a worker by editing the rendered files in kubeaid-config directly,
without running clusteraid. Use it when you can't run the CLI. Otherwise use
[the CLI flow](add-bare-metal-worker.md), which renders every file that has to
change and looks up the server's public IP for you.

The chart renders one `HetznerBareMetalHost`, `HetznerBareMetalMachine`,
`Machine` and `KubeadmConfig` for each `bareMetalHosts` entry, so adding an
entry and syncing gives one new node. Existing machines aren't touched.

## Before you start

Do the Hetzner steps from
[the CLI flow](add-bare-metal-worker.md#before-you-start-in-hetzner): the
server in Robot and a free private IP from the vSwitch subnet. Without the
CLI you also do what its run does for you:

1. Attach the server to the cluster's vSwitch, in Robot under
   **Server > vSwitches**. Without that the node has no private network and no
   InternalIP, and `kubectl logs`, `exec` and `port-forward` to its pods fail.
2. Get the WWNs of the disks the OS goes on. Boot the server into rescue
   mode and run:

   ```bash
   lsblk -dno NAME,WWN
   ```

   NVMe disks show as `eui.…`, SATA and SAS disks as `0x…`. CAPH builds the
   OS RAID on the disks you list.

You also need the server's public IP, from the Robot web interface or:

```sh
curl -su "$ROBOT_USER:$ROBOT_PASSWORD" \
  https://robot-ws.your-server.de/server/<server-id> | jq -r .server.server_ip
```

## Steps

Edit your kubeaid-config clone, under `k8s/<cluster>/argocd-apps/`.

1. In `values-capi-cluster.yaml`, add the host to its node group:

   ```yaml
   hetzner:
     nodeGroups:
       bareMetal:
         - name: workers
           bareMetalHosts:
             # ... existing hosts ...
             - serverID: "1500000"
               privateIP: 10.0.1.6
               wwns:
                 - "eui.002538b121b71e1e"
                 - "eui.002538b341beb77c"
   ```

2. In `values-kubelet-csr-approver.yaml`, add the new server's public IP as a
   `/32` to `providerIpPrefixes`:

   ```yaml
   kubelet-csr-approver:
     providerIpPrefixes: "10.0.1.0/24,198.51.100.10/32,198.51.100.11/32,<new-public-ip>/32"
   ```

   Keep it on one line, separated by commas with no spaces. The approver
   splits on `,` and parses each entry without trimming, so a space crashes it
   on startup.

   This step is the easiest to miss. The kubelet's serving certificate has
   both the vSwitch IP and the public IP in its SANs, and the approver denies
   a request with a SAN outside the list. The node still joins, but
   `kubectl logs`, `exec` and `port-forward` to its pods fail with
   `Unauthorized`.

3. If the cluster is locked down, add the new server's public IP to
   `apiserverSourceCIDRs` in `values-cilium.yaml`. Otherwise the host firewall
   keeps the new node away from the API server, and it can't join:

   ```yaml
   hostNetworkPolicy:
     apiserverSourceCIDRs:
       - 198.51.100.10/32
       - 198.51.100.11/32
       - <new-public-ip>/32
   ```

4. Add the same host, with its `serverID` and `privateIP`, to the cluster's
   `general.yaml`, in the same change.

   The files in kubeaid-config are rendered from `general.yaml`. The next
   `clusteraid cluster bootstrap` renders them again and pushes the result.
   If the host is only in Git, that run removes it, Argo CD deletes the
   node's `Machine`, and CAPH deprovisions the running worker.

5. Commit and push.

6. Sync the Argo CD apps, with `capi-cluster` last, so the host firewall and the
   approver already know the server when it joins. Leave out `cilium` if you
   didn't change it:

   ```sh
   argocd app sync cilium
   argocd app sync kubelet-csr-approver
   argocd app sync capi-cluster
   ```

   Syncing them from the Argo CD UI or k9s in the same order works too.

7. CAPH provisions the node: rescue boot, install image, cloud-init,
   `kubeadm join`. Watch it:

   ```sh
   kubectl get hetznerbaremetalhosts -A
   kubectl get machines -A
   ```

## Check the node

Same as [the CLI flow](add-bare-metal-worker.md#check-the-node): the node is
Ready with the vSwitch IP as its InternalIP, its certificate request is
approved, a pod on it has `nameserver 10.96.0.10` in `/etc/resolv.conf`, and
`kubectl logs` works for a pod on it.
