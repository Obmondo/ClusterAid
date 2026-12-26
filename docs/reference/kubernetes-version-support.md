# Kubernetes version support

Every `cluster` command validates the Kubernetes version in `general.yaml`. It must:

- **start with `v`** — for example `v1.36.2`;
- be a **released** version: not newer than upstream's `stable.txt`;
- be a version **your provider has released**: k0s and K3s ship a few days to weeks after upstream, and
  Cluster API and KubeOne stop at a maximum (see below). Only `cluster bootstrap`, `cluster upgrade` and
  `config check` check this;
- be **`v1.35` or newer**, and **within the range supported for your provider**:

| ClusterAid | AWS · Azure · Hetzner (Cluster API) | Bare metal (KubeOne, deprecated) |
|---|---|---|
| `v0.34.x` | `v1.35` – `v1.37` | `v1.35` – `v1.36` |
| `v0.31.11` – `v0.33.x` | `v1.32` – `v1.36` | `v1.34` – `v1.36` |

**New clusters.** `config generate` asks for the provider first, then offers the versions that provider can
install:

| Row | Risk | Version |
|---|---|---|
| **Early Adopter** | Medium | the newest minor the provider has, at its newest patch. The newest version isn't always the best one: fewer clusters have run it, and its next upgrade is a new minor version. |
| **Balanced** ★ | Low | the minor before it, preselected. Fixes only, until its end-of-life date. |
| **Proven** | Lowest | the minor before that. |

A new minor isn't offered while its `.0` is the only release, as the first fixes come with `.1`. A config
already on that minor keeps its row, with a **High** risk, and so does a `.0` when the provider has nothing else.
Validation still accepts a `.0`.

Any row is marked when its end of life is under 90 days away. When that's Balanced's, Early Adopter is
preselected instead, and its note says so.

Where each provider's versions come from:

| Provider | Versions |
|---|---|
| Hetzner, Azure self-managed | upstream's `stable-1.N.txt`, out the same day (KubeAid installs it from pkgs.k8s.io), up to the newest minor the Cluster API of the KubeAid release clusteraid is built against supports. On Hetzner, also up to what that KubeAid's CAPH supports |
| AWS self-managed | the same rows, but KubeAid installs no Kubernetes on the nodes: the AMI must have the version |
| AKS | the patches AKS has in your region, from Azure's API: the control plane, credentials and region are asked just before the versions. If Azure can't be asked, you can re-enter them, or carry on with upstream's rows, and bootstrap checks the one picked. |
| EKS | the minor versions AWS's `DescribeClusterVersions` lists on standard support, asked in your region, with upstream's end-of-life dates (or EKS's end of standard support, when it's earlier): the control plane, AWS profile or keys, and region are asked just before the versions. Each row shows upstream's newest patch, which goes into `cluster.k8sVersion`, but EKS uses only the minor version and picks the patch itself. If AWS can't be asked, or lists nothing, the same choice as AKS |
| BYOH | the same, at the newest patch Platform9 has a bundle for on your hosts' Ubuntu release, asked just before the versions |
| Bare metal | upstream's, up to what KubeOne v1.14 supports |
| `local-k3d` | the K3s images built into clusteraid (`make fetch-k8s-eol` refreshes them) |
| `local-k0s` | the k0s releases on GitHub, from `.1`: k0s hasn't released a `.0` since 1.31 |

Every provider also stops at the newest minor a kube-prometheus release KubeAid vendors supports, as every
cluster runs it.

These limits come from `pkg/compatibility/k8s-compatibility.yaml`, built into the binary: the KubeAid release
clusteraid is built against, the Cluster API, infrastructure provider (CAPA, CAPH, CAPZ), BYOH and
kube-prometheus versions it pins, and the Kubernetes versions Cluster API, CAPH and kube-prometheus support,
per release line. CAPA and CAPZ support whatever their Cluster API does, so they have no rows of their own.
CAPH's come from the ✅ cells of its
[support table](https://github.com/syself/cluster-api-provider-hetzner/blob/main/docs/caph/01-getting-started/01-introduction.md)
on main, one column per release line, so each row starts at the line's `.0`. Cluster API's rows are read from
main and the pinned release's branch. Rows that drop off a table are kept.

Support for a new Kubernetes minor comes with a clusteraid release: the daily refresh opens a pull request for
each new KubeAid release, and a clusteraid release ships it. `config generate` sets `forks.kubeaid.version` to
the KubeAid release clusteraid is built against. For a loaded config on an older release it asks first, and keeps the
config's by default, as moving a running cluster upgrades KubeAid and its apps. A newer release, a branch or a
fork's version stays. `cluster bootstrap`, `cluster upgrade` and `config check` warn about a KubeAid release
newer than the one clusteraid is built against, as it may expect other chart values. A fork's versions aren't
compared.

`cluster bootstrap` and `cluster upgrade` also check the KubeAid they clone (`forks.kubeaid.version`, or your
fork), against the versions its own `argocd-helm-charts/capi-cluster/values.yaml` pins, before they create or
change anything. They refuse a Kubernetes version newer than its Cluster API or CAPH supports, and bootstrap a
kube-prometheus version it doesn't vendor (unless `--skip-monitoring-setup`). A Cluster API or CAPH release line this clusteraid doesn't know is
refused too, with what to do: use a newer clusteraid, or a KubeAid release it knows. `config check` doesn't
clone it : for a KubeAid other than the one clusteraid is built against, it warns that those weren't checked.
`cluster recover` and `devenv create` only check that the KubeAid has the BYOH and kube-prometheus versions
the cluster needs, so a Cluster API line this clusteraid doesn't know can't lock out a running cluster.

A newer minor upstream has released but the provider can't install yet is listed under the table with the
reason, like "1.38 isn't offered : k0s hasn't released 1.38 yet": every reason that applies is listed. End-of-life dates come from
[endoflife.date](https://endoflife.date/kubernetes), with the copy built into the binary as the fallback
offline. Offline, the rows come from that copy too, and say so. `cluster bootstrap` refuses a version past its
end-of-life date: `v1.35` reaches it on 2027-02-28.

`cluster bootstrap`, `cluster upgrade` (for the version it moves to) and `config check` run the same check: a `general.yaml` asking for a version the provider
hasn't released, like `v1.38.1` on `local-k0s`, fails with the newest version it has. When the provider's
releases can't be reached, it only warns. The other commands skip it, so a newer release elsewhere doesn't lock
out a cluster that already runs.

**End-of-life versions.** The other commands (`upgrade`, `sync`, `recover`, `delete`, `test` and
`devenv create`) only warn, so a cluster that has fallen behind can still be recovered, deleted, or upgraded
one minor at a time. Before `v0.34.0`, every command refused an end-of-life version.

- **Cluster API clouds** — the Cluster API version your KubeAid release pins must support the Kubernetes
  version too, and on Hetzner its CAPH: CAPH `v1.1.x` covers `v1.32` – `v1.37`, `v1.0.x` stops at `v1.34`.
  Use KubeAid `39.0.1` or newer: it pins Cluster API `v1.13.8`, which covers `v1.35` – `v1.37`.
  KubeAid `39.0.0` pins Cluster API `v1.11`, which stops at `v1.34`: `cluster bootstrap` refuses `v1.35` or
  newer on it.
- **Bare metal** — deprecated. Frozen at `v1.35` – `v1.36`: **KubeOne v1.14**, which won't be upgraded,
  stops at `v1.36`.
- **BYOH** — exactly the patch versions Platform9 publishes a Kubernetes bundle for, per
  Ubuntu release (`quay.io/platform9/byoh-bundle-ubuntu_<os>_x86-64_k8s:<version>`). In December 2026,
  within the `v1.35`+ range clusteraid accepts: 22.04 `v1.35.6`, `v1.36.5`; 24.04 `v1.35.6`, `v1.35.11`,
  `v1.36.5`, `v1.36.7`; 26.04 `v1.35.11`, `v1.36.7`. Config validation asks the registry and lists the
  versions it has, unless `cloud.byoh.installKubernetes` is `false`.
- **KubePrometheus** — the newest release compatible with the Kubernetes version, unless
  `kubePrometheus.version` pins one. For `v1.35` – `v1.37` that's `v0.19.0`, which needs KubeAid `33.0.1`
  or newer: on an older KubeAid, pin `v0.18.0` (`v1.35` and `v1.36` only). `cluster bootstrap` refuses a
  version your KubeAid doesn't vendor under `build/kube-prometheus/libraries/`, and lists the ones it has.
- **cgroup v2** — required on every node: kubelet `v1.35` and newer won't start on cgroup v1.

> **Maintainers:** update the table each release when the supported range, KubeOne version, or a pinned
> component changes. The `Refresh K8s version data` workflow runs `make fetch-k8s-eol` every day and opens a
> pull request when the end-of-life data, the K3s images or `k8s-compatibility.yaml` change. Review the
> kube-prometheus lists against [its README](https://github.com/prometheus-operator/kube-prometheus#compatibility),
> as they're read from its table, and a new BYOH agent bundle digest : the pull request lists what to check.
> Approve its CI runs, as it's opened with `GITHUB_TOKEN`. Set the `K8S_REFRESH_REVIEWERS` variable to get a
> review request. When a source can't be reached or its table has changed, the workflow fails instead.
