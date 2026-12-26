# Kubernetes Version Rows per Provider — Design

**Date:** 2026-12-21
**Status:** Implemented in #202
**Issue:** [#198](https://github.com/Obmondo/clusteraid/issues/198)

## Goal

Make the Kubernetes version step of `clusteraid config generate` offer only versions the chosen
provider can install, with one **Early Adopter** row, on a real patch, in place of the old Early Adopter and
Bleeding Edge, and each row's risk shown: the newest version isn't always the best one. The
release candidate row from #198 is out of scope here and can follow separately.

## What's wrong today

Kubernetes 1.38.0 came out on 16 Dec. On current main, `config generate` shows these rows:

| Row | Version | What happens |
|---|---|---|
| Proven | v1.36.8 | ok |
| Balanced | v1.37.4 | ok |
| Early Adopter | v1.38.1 | fails: "not released" (1.38.1 doesn't exist) |
| Bleeding Edge | v1.38.0 | fails while parsing: "unsupported Kubernetes version v1.38 for KubePrometheus compatibility matrix" (`parse.go`), as no kube-prometheus release supports 1.38. Before #203 refreshed `k8s-eol.json`, it failed on that file instead: "not supported by clusteraid" |

Four causes:

1. **Early Adopter's version is made up.** It is always `v1.<newest>.1`, and nothing checks that the patch exists.
2. **The built-in end-of-life data goes stale.** `k8s-eol.json` only changes when someone runs `make fetch-k8s-eol` and we cut a release. The CI check for it is `continue-on-error`. A minor missing from the file is rejected, even when `stable.txt` shows it's released.
3. **The version is picked before the provider.** The prompt assumes every provider runs the same versions, and they don't.
4. **One hand-kept list does two jobs.** `KubernetesKubePrometheusVersionCompatibilityMatrix` in `constants.go` is the only upper limit on main, for every provider. It gets a row by PR once KubeAid can run the new minor: the 1.36 row on 3 Jul, and the 1.37 row on 4 Dec, the day after KubeAid moved to Cluster API v1.13.8. (Before that same 3 Dec, KubeAid pinned Cluster API v1.11.11, which supports Kubernetes only up to 1.34. So main offered 1.35, and from 3 Jul 1.36, to Hetzner, Azure and AWS for months, though their Cluster API couldn't run them.) So kube-prometheus v0.19.0 was in KubeAid from 24 Sep, but local-k3d and local-k0s couldn't use 1.37 until 4 Dec, though they don't run Cluster API.

How far each provider lags upstream. The k3d and k0s lags were measured on 21 Dec from GitHub release timestamps since 1.32; the AKS and EKS ranges are from the review on #202 and weren't checked:

| Provider | Gets Kubernetes from | First build of a new minor | Patches |
|---|---|---|---|
| Hetzner (hcloud, Robot), Azure self-managed | pkgs.k8s.io, installed by KubeAid's kubeadm templates | same day | same day |
| Azure AKS | AKS itself, per region | AKS's own schedule: in Dec 2026 GA is 1.35–1.37. AKS's calendar has 1.38 in preview until Feb 2027, but its release tracker (23 Dec) has no 1.38 in any of its 79 regions, so no region's API offers it yet | AKS's own, rolled out region by region (the 25 Oct release notes list 1.37.1 and 1.36.5; AKS's release tracker showed 1.37.2 in UAE North on 23 Dec) |
| AWS self-managed | the AMI the operator supplies: KubeAid installs nothing on top | unknown to us | unknown to us |
| AWS EKS | EKS itself, per region | EKS's own schedule, weeks after upstream: 1.35–1.37 in Dec 2026 | EKS picks the patch: a version is a minor |
| local-k3d | rancher/k3s images | 5–29 days | median 8.5 days, max 14 |
| local-k0s | k0s releases, from .1 only since 1.31 (v1.30.0+k0s.0 exists) | 28–63 days | median 11 days, max 35 |
| BYOH | Platform9 bundles on quay.io, per Ubuntu release | whatever Platform9 publishes: no 1.37 bundle in Dec 2026 | same |
| Bare Metal | KubeOne v1.14 | 1.34–1.36 (1.34 is end-of-life, so 1.35–1.36 are offered). v1.14 still gets patch releases (v1.14.6 on 23 Dec), but its range won't move. KubeOne v1.15 does 1.35–1.37, but bare metal is deprecated and stays on v1.14 | n/a |

So "the Cluster API providers" aren't one group: Cluster API only creates the machines and runs kubeadm. Who supplies Kubernetes decides the versions.

Two more limits apply on top of that:

- **Cluster API** limits AWS, Azure, Hetzner and BYOH, on top of the sources above. KubeAid runs Cluster API v1.13.8, which supports workload clusters up to 1.37. 1.38 needs Cluster API v1.15.1, released 17 Dec (v1.14.6 will support it too, but isn't out yet).
- **The infrastructure provider** can limit it further. CAPA's and CAPZ's READMEs say they support every Kubernetes version their Cluster API supports. CAPH has its own table per release line: v1.0.x stops at 1.34, v1.1.x covers 1.32–1.37. KubeAid 42.0.0 pins CAPH v1.1.14.
- **kube-prometheus** limits every provider, the local ones included: every cluster runs it, and its newest release, v0.19.0, stops at 1.37. On main a minor missing from its compatibility list already fails config parsing for every command.

How long each takes to support a new Kubernetes minor, and how long KubeAid takes to pick it up:

| Kubernetes | Cluster API support | In KubeAid | kube-prometheus support | In KubeAid |
|---|---|---|---|---|
| 1.36 (22 Apr) | v1.13.1, 6 days later | 3 Dec, ~7 months later | v0.18.0, ~2 months later | 2 weeks after that |
| 1.37 (26 Aug) | v1.14.1 / v1.13.6, 6–13 days later | 3 Dec, ~3 months later | v0.19.0, ~1 month later | the same day |
| 1.38 (16 Dec) | v1.15.1, 1 day later | not yet | none yet | – |

Upstream Cluster API is never the bottleneck: KubeAid is. KubeAid's weekly Helm cron only bumps chart dependencies in `Chart.yaml`. The Cluster API version is a value in `capi-cluster/values.yaml` and `cluster-api-operator/values.yaml`, and kube-prometheus is vendored under `build/kube-prometheus/libraries/<version>`, so both are bumped by hand.

Other tools default to the newest version they have validated, not to upstream's `stable.txt`:
- k3s and RKE2 have `stable` and `latest` channels.
- k0sctl defaults to k0s's `stable.txt`.
- Rancher, kops, Talos and KubeOne use a min/max range.
- Gardener labels each version preview, supported, deprecated or expired.

## Proposal

### 1. Pick the provider first

Move the version step after the provider step. Then the rows only show versions the chosen provider can install.

### 2. One version source per provider

`parser.AvailableK8sVersions` (`pkg/config/parser/k8s_versions.go`) returns a `K8sVersions` for the provider:

```go
type K8sVersions struct {
	Newest      map[string]string // newest patch the provider can install, per minor ("1.37" -> "v1.37.4")
	Unavailable map[string]string // why a minor upstream has released isn't offered
	EOL         map[string]string // end-of-life date per minor
	Offline     bool              // some versions are the built-in copy
	Stale       map[string]bool   // which minors' Newest is the built-in copy
	Notes       []string          // what the table must say about where its versions come from
}
```

It starts from upstream's newest patch per minor, then each provider keeps what it can install:

| Provider | Source (live) | Fallback when offline |
|---|---|---|
| Hetzner, Azure self-managed, AWS self-managed | `dl.k8s.io/release/stable-1.N.txt`, capped at the newest minor KubeAid's Cluster API supports, and on Hetzner its CAPH | `k8s-eol.json` |
| Azure AKS | Azure's API (`Microsoft.ContainerService` `kubernetesVersions`) for the region, without previews. AKS or self-managed, and for AKS the credentials and region, are asked in the version step before the table, as Rancher's AKS flow does. A minor alone isn't enough: Cluster API's MachinePool webhook wants a patch, and resolving it later would move a running cluster on `sync` | upstream's, marked unchecked; bootstrap checks the version against the API |
| AWS EKS | AWS's API (`DescribeClusterVersions`) for the region, standard support only. Each minor's end of life is upstream's, or EKS's end of standard support when that's earlier, as bootstrap refuses a minor past upstream's. EKS or self-managed, and for EKS the AWS profile or keys and the region, are asked in the version step before the table, as for AKS. EKS takes the minor and picks its own patch, so only the minor is checked | same |
| local-k3d | the K3s images built into the binary (the same patches the cluster can run) | same |
| local-k0s | the newest patch with a `+k0s.0` release, walking down from upstream's newest, from k0s's release pages on github.com (no API rate limit). When upstream's patch is the stale built-in one, the walk starts 20 patches higher. Bootstrap then installs that patch's newest `+k0s.N` build, as k0s rebuilds some patches as `+k0s.1` or `+k0s.2`. `docs.k0sproject.io/stable.txt` alone only gives the newest minor. | upstream's versions minus `.0`, with a warning |
| BYOH | the bundle tags on quay.io for the hosts' Ubuntu release, asked in the version step just before the table | upstream versions; validation checks the bundle |
| Bare Metal | upstream, capped at KubeOne v1.14's 1.36 | same |

The Cluster API cap applies to all four Cluster API providers, BYOH, AKS and EKS included. Validation skips it when the config uses another KubeAid, as the clone check covers that. Every provider is then filtered by kube-prometheus: a minor no kube-prometheus release supports isn't offered. The Cluster API and CAPH caps and the kube-prometheus list all come from one compatibility file (see 6). The AWS AMI can't be checked: the version step says the AMIs must have the version.

When Azure's or AWS's API can't be reached, the credentials are wrong, or the region lists nothing, the operator can re-enter the credentials and region, or carry on with upstream's rows. The error shown is one line: Entra ID's error description for a failed Azure login (like `AADSTS7000215`), else the error's first line, with the cloud's own code and message. AKS drops previews and LTS-only minors, and an empty list counts as "couldn't check", not "nothing offered". Both cloud lookups time out after 15 seconds. "Carry on" is remembered for the run, so the table doesn't ask again; re-entering the credentials asks the cloud again. A resumed EKS config with no keys and no profile takes `~/.aws`'s profile when there's only one.

The lookups run under a spinner, as they can take a few seconds.

### 3. The rows

| Row | Risk | Version | Shown |
|---|---|---|---|
| **Early Adopter** | Medium | the newest minor the provider has, at its newest patch | always |
| **Balanced** (1.N-1) ★ default | Low | newest patch | with its end-of-life date |
| **Proven** (1.N-2) | Lowest | newest patch | with its end-of-life date, marked when under 90 days away |
| *Not offered* | | the newer minor upstream has released, and an older one AKS, EKS or BYOH no longer has ("… any more") | dimmed under the table, which can't be picked, with every reason that applies |

- **Early Adopter** is the only row whose next upgrade is a new minor. #198 proposed the name "Latest", but that reads like the recommended pick.
- **A `.0` isn't offered.** The first fixes come with `.1`, so a minor whose only release is its `.0` is listed under the table instead. A config already on that minor keeps its row, so the picker never offers a running cluster only a downgrade, and so does the last minor left. Both are marked **High**. Validation still accepts a `.0`.
- Balanced and Proven keep their names, and the default stays Balanced on N-1. No config stores the row names, so nothing depends on them.
- When Balanced is under 90 days from its end of life, Early Adopter is preselected instead, and its note says so. Bare metal and BYOH lag a minor, so their Balanced is 1.35 today, which ends in February.
- End-of-life minors are never offered.
- On "Looks good? No" or a resumed config, the config's own patch stays when its row is kept, unless it's newer than the newest patch the provider is known to have, as a self-managed AWS AMI may carry exactly that patch. Only where any upstream patch installs (Hetzner, self-managed Azure and AWS, bare metal): on BYOH, AKS, EKS, local-k3d and local-k0s the row's patch is used.
- After the pick, the config's kube-prometheus version stays if it supports the version, else it moves to the newest one that does.
- When no row can be offered, on BYOH, AKS and EKS the prompt goes back to the questions before the table (another Ubuntu release, region or credentials can change it). The other providers stop with the reasons.
- A run saved by an older ClusterAid, which picked the version before the provider, asks the questions that now come before the table again.
- The dimmed line fixes today's silent mismatch. The operator sees why 1.38 isn't offered, so bootstrap doesn't fail on it later.

Example for local-k0s today:

```
Profile        Version   Risk    End of life  Note
Early Adopter  v1.37.4   Medium  2027-10-28   newest, least tested
Balanced ★     v1.36.8   Low     2027-06-28   fixes only
Proven         v1.35.12  Lowest  2027-02-28   under 90 days left

  1.38 isn't offered :
    - only 1.38.0 is out, without the first fixes, which come with 1.38.1
    - k0s hasn't released 1.38 yet
    - no kube-prometheus release supports 1.38 yet
```

for Hetzner, until KubeAid's Cluster API supports 1.38:

```
  1.38 isn't offered :
    - only 1.38.0 is out, without the first fixes, which come with 1.38.1
    - KubeAid's Cluster API supports Kubernetes up to v1.37
    - KubeAid's CAPH v1.1.14 supports Kubernetes up to v1.37
    - no kube-prometheus release supports 1.38 yet
```

and for local-k3d, once 1.38.1 is out and K3s has an image for it, but kube-prometheus doesn't support 1.38:

```
  1.38 isn't offered : no kube-prometheus release supports 1.38 yet.
```

When several limits apply, all of them are listed: either alone keeps the minor out, and a Cluster API bump alone wouldn't unlock it.

### 4. Validation uses the same source

`config check`, `cluster bootstrap` and `cluster upgrade` validate `cluster.k8sVersion` against the same `K8sVersions`; upgrade checks the version it moves to, since an upgrade to a version the provider can't install fails partway through the rollout. `sync`, `recover`, `delete` and `status` skip it, so a newer release elsewhere doesn't lock out a cluster that already runs. On AKS and EKS they also check the version against the cloud's API for the region: AKS needs the exact patch from its list, EKS only the minor. They only warn when the API can't be reached. On BYOH the provider check leaves the bundles to validation's existing bundle check, which checks the exact bundle and is skipped when `cloud.byoh.installKubernetes` is false. A hand-edited version fails early with the same reason the picker shows, e.g. "local-k0s can't run Kubernetes v1.38.0 : k0s hasn't released 1.38 yet, …", or for a patch that's too new "local-k0s has no Kubernetes v1.37.9 yet : the newest 1.37 patch it has is v1.37.4. Set cluster.k8sVersion to v1.37.4". When that newest is the stale built-in copy, a newer patch only warns. A minor no kube-prometheus release supports fails validation on every command, after the provider check.

That replaces three things:
- k0s's quiet move from .0 to .1: its HEAD probe of the release pages stays, as `k0s.NewestRelease`, which now says when a patch isn't released or k0s can't be reached
- the k3d quiet downgrade (`localK8sVersion`)
- the "not supported by clusteraid" error for a minor missing from `k8s-eol.json`

When the source can't be reached, the CLI warns and carries on, as BYOH does today. One failed `stable-1.N.txt` fetch only affects that minor (`Stale`), and k0s's releases are asked even when upstream can't be reached.

### 5. Keep the built-in data fresh

- Fetch `endoflife.date/api/kubernetes.json` live, with a 5-second timeout, in `config generate` and the commands that validate the version. The others use the built-in copy, so offline `status` or `delete` don't wait on it. Fall back to the built-in copy when offline. (endoflife.date also has a v1 API, `/api/v1/products/kubernetes`; moving to it can follow.)
- When a minor is released (per `stable.txt`) but has no end-of-life entry yet, treat it as supported, show "not known yet" as its end of life, and don't fail.
- Add a daily workflow that runs `make fetch-k8s-eol` and opens one rolling PR (`chore/refresh-k8s-eol`) with the refreshed `k8s-eol.json`, `k3s-images.json` and the changes to the compatibility file from 6.
- Make `check-k8s-eol` stop a version bump (a `cog` pre-bump hook), not only warn on PRs.

The workflow follows main's CI rules: Actions are pinned by commit, and the checkout keeps no credentials. It's two jobs: the one that runs `make fetch-k8s-eol` and fetches from third-party sites has a read-only token, and passes the changed files to a second job, the only one that can write, which opens the PR. A `concurrency` group keeps a manual run and the daily one from racing on the branch. It opens the PR with `GITHUB_TOKEN`: CI runs on it once a maintainer approves the runs (GitHub docs, "Triggering a workflow from a workflow"), so no stored token is needed. When a source can't be reached, or a table it reads parses to nothing, the refresh fails instead of keeping stale data, and so do `check-k8s-eol` and the pre-bump hook (`STRICT=1`). Its notes for the reviewer, like a moved BYOH digest, go into the PR body. A local `make fetch-k8s-eol` without `STRICT` keeps the stale data and says so. A 403 from GitHub's API says to set `GITHUB_TOKEN`.

Repo setup:
- "Allow GitHub Actions to create and approve pull requests" in Settings → Actions → General. Without it, opening the PR fails.
- A `K8S_REFRESH_REVIEWERS` variable, with the GitHub users to request a review from.

### 6. One compatibility file, released with ClusterAid

Support for a new Kubernetes minor reaches users with a ClusterAid release, from one file embedded in the binary and changed only by PR, `pkg/compatibility/k8s-compatibility.yaml`. `tools/generators/k8scompat`, run by `make fetch-k8s-eol`, writes it:

```yaml
# The KubeAid release this ClusterAid is built and tested against.
kubeaid:
  release: 42.0.0
  clusterAPI: v1.13.8
  # The infrastructure providers its capi-cluster chart pins.
  providers:
    capa: v2.13.1
    caph: v1.1.14
    capz: v1.26.2
  byoh:
    version: v2026.12.0-55-g70b60ec5
    agentBundleDigest: sha256:f326c2a2…

# The newest K8s minor each Cluster API release supports, from Cluster API's versions page. Rows
# are per release line: a release supports the newest row of its own minor version it's at least
# the "from" of. So v1.13.8 gets 1.37, v1.14.0 gets 1.36, and v1.14.6 gets 1.38.
# (Comments and layout shortened here: the file has every row from v1.11.0, in block style.)
clusterAPI:
  - {from: v1.13.1, kubernetes: v1.36}
  - {from: v1.13.6, kubernetes: v1.37}
  - {from: v1.14.0, kubernetes: v1.36}
  - {from: v1.14.1, kubernetes: v1.37}
  - {from: v1.14.6, kubernetes: v1.38}
  - {from: v1.15.1, kubernetes: v1.38}

# The same per release line for the infrastructure providers, from the ✅ cells of their docs.
# CAPA and CAPZ support whatever their Cluster API does, so they have no rows.
providers:
  caph:
    - {from: v1.0.0, kubernetes: v1.34}
    - {from: v1.1.0, kubernetes: v1.37}

# The K8s minors each kube-prometheus release supports, from its README table. Releases
# KubeAid stopped vendoring stay, as clusters on an older KubeAid may pin them.
kubePrometheus:
  v0.17.0: [v1.33, v1.34, v1.35]
  v0.18.0: [v1.33, v1.34, v1.35, v1.36]
  v0.19.0: [v1.35, v1.36, v1.37]
```

- The Cluster API cap is the `clusterAPI` row for `kubeaid.clusterAPI`, and Hetzner's CAPH cap the `providers.caph` row for `kubeaid.providers.caph`. The lower of the two applies.
- The kube-prometheus filter, the default kube-prometheus pick and the check of a pinned `kubePrometheus.version` all read `kubePrometheus`.
- The BYOH controller version and its agent bundle digest are read from it too. They duplicated KubeAid's BYOH pin.
- `MaxCAPISupportedK8sVersion`, `KubernetesKubePrometheusVersionCompatibilityMatrix`, `BYOHVersion` and `BYOHAgentBundleDigest` leave `constants.go`.

How a new minor reaches users:

1. KubeAid bumps Cluster API, or vendors a new kube-prometheus, and releases.
2. The daily workflow sees a change and opens a PR updating the file:
   - KubeAid's newest release by version number (not GitHub's "latest" flag, which can point at an older one) is a different release, or pins a different Cluster API than `kubeaid.clusterAPI`;
   - Cluster API's versions page has a new row, on main or on the pinned release's branch (rows no longer on the page are kept), or CAPH's docs do;
   - KubeAid added a `build/kube-prometheus/libraries/<version>`, or kube-prometheus's README changed (minors that drop off its five-column window are kept, and so are releases KubeAid stopped vendoring);
   - KubeAid moved to another BYOH version (its digest comes from quay.io).
   The refresh fails instead of opening a PR when the new KubeAid's pins have no row, so the caps would drop.
3. Someone reviews it and merges it. The kube-prometheus lists are a best guess from its README table, which is written for people, so the PR asks the reviewer to check them, and a new BYOH digest.
4. We release ClusterAid. The pre-bump hook stops a release while the file is out of date.
5. `config generate` on the new release offers the new minor.

**The user's own KubeAid.** The file states the KubeAid release this ClusterAid is built against, and `config generate` sets a new config's `forks.kubeaid.version` to it, so the table's limits and the KubeAid version match. For a loaded config on an older Obmondo KubeAid release it asks whether to move to it, and keeps the config's by default: on a running cluster that upgrades KubeAid and its apps. A newer release, a branch, a pre-release or a fork's version stays as it is, without asking.

`cluster bootstrap`, `cluster upgrade` and `config check` warn about a newer Obmondo KubeAid release, patches included: it may expect other chart values than this ClusterAid writes. They don't refuse it. KubeAid releases more often than ClusterAid (25 releases from 22 Sep to 22 Dec 2026, 14 of them between ClusterAid's 13 Oct and 27 Nov releases), so refusing would often keep a cluster on a current KubeAid from upgrading. The clone check below still refuses pins that can't run the version. A fork's tags aren't compared, as they're its own. The message never suggests rolling KubeAid back, since every ArgoCD app's `targetRevision` comes from that field.

A user can pin another release, a branch or a fork. `cluster bootstrap` clones it on every provider, bare metal and local included, before anything is created, and checks it vendors the kube-prometheus version it builds (skipped with `--skip-monitoring-setup`), and on BYOH that it has BYOH (`checkKubeAidHasBYOH`). `cluster upgrade` clones it on the Cluster API providers only (bare metal's KubeOne and local k0s upgrades don't), and skips those two checks, as it doesn't deploy them. On the Cluster API providers both read its own `capi-cluster/values.yaml` pins (Cluster API and the infrastructure provider). They refuse early when the pins can't run the version, for example "KubeAid 39.0.0 pins Cluster API v1.11.11, which stops below Kubernetes v1.35, the oldest this clusteraid runs : set forks.kubeaid.version to a newer KubeAid release, like 42.0.0 (Cluster API v1.13.8)". A Cluster API or CAPH release line this ClusterAid has no row for is refused too, with what to do: use a newer ClusterAid, or set `forks.kubeaid.version` to a KubeAid release on a line it knows. When the pins can't be read, it warns on screen and carries on. That costs no network call beyond the clone.

`config check` doesn't clone, so for another KubeAid release or a fork it warns that the version wasn't checked against its Cluster API or CAPH, and that bootstrap and upgrade check them.

**Rejected: working it all out at runtime.** We looked at having `config generate` read the Cluster API pin from the user's KubeAid version and the Kubernetes range from Cluster API's docs, with nothing built in:
- Cluster API publishes no machine-readable Kubernetes range. Its release `metadata.yaml` only maps releases to API contracts, so the range comes from a markdown table (`✓ >= v1.13.6`) that only lists maintained releases.
- kube-prometheus's range is a README table too.
- It needs github.com on every run, which breaks air-gapped setups, and a reworded table would break every installed ClusterAid at once, instead of one CI job.

**Rejected: a compatibility file in KubeAid.** KubeAid could publish the same data in each release, which ClusterAid reads at runtime. It's the cleanest split, but it needs a KubeAid change and an agreed format, so it can follow later. The file above can move there unchanged.

## Problems found along the way

On main:
- **KubeAid's Cluster API is months behind upstream**, because nothing bumps it (see above). That's a KubeAid question, not something ClusterAid can fix.
- **kube-prometheus is the real ceiling.** It lags Kubernetes by 1–3 months and limits every provider. Bumping Cluster API in KubeAid alone won't unlock 1.38.
- **The kube-prometheus list has drifted from KubeAid.** It still lists v0.16.0, which KubeAid removed in August. A user pinning it passes validation and then fails on KubeAid. The file in 6 starts from the vendored versions, and bootstrap checks the user's KubeAid clone has the one it builds.
- **Self-managed AWS nodes may have no Kubernetes.** clusteraid defaults the AMI to plain Canonical Ubuntu 26.04 (`provider_aws.go`), and KubeAid's AWS chart installs no Kubernetes packages (no `pkgs.k8s.io`, unlike Hetzner and Azure). Unless the operator supplies an AMI with Kubernetes, kubeadm has nothing to run. Not confirmed on a real AWS account; it needs its own issue.
- **AKS gets upstream's patches.** The version goes as is into `AzureManagedControlPlane` and the AKS MachinePools, so an AKS cluster on a patch AKS doesn't have in its region fails when it's created. Section 2 has the fix.
- **EKS gets upstream's minors.** A minor EKS hasn't added in the region yet fails when the cluster is created. Section 2 has the fix.

In earlier commits of #202, not on main, and fixed there:
- **The Cluster API cap was a hand-kept constant**, `MaxCAPISupportedK8sVersion = "v1.37"`, to bump with every KubeAid Cluster API bump. Then a `capi-k8s.json` built from KubeAid's *latest* release, which still needed a release and checked KubeAid's latest release instead of the user's. Section 6 replaces both.
- **A minor with no known patch skipped the caps.** When `stable-1.38.txt` failed and endoflife.date had no 1.38 yet, 1.38 was neither offered nor refused. The caps now go through every minor upstream has.
- **The provider check ran on every command**, with network calls, and could lock `recover` or `delete` out of a running cluster. Then it skipped `cluster upgrade`, which changes the version. Section 4 has where it runs now.
- **BYOH got upstream's rows**, though none had a Platform9 bundle. Then the bundles of any Ubuntu release, moved to the hosts' release's later. Section 2 has the fix.
- **A loaded config's KubeAid was moved to the built-in release either way**, so a newer release or a branch went back. It only offers to move an older release forward now.
- **The KubeAid release was GitHub's "latest"**, which isn't always the newest by version. The generator now takes the highest release.

## Code touched

- `pkg/config/prompt/prompt.go`: step order, then delete `adjustLocalK8sVersion`.
- `pkg/config/prompt/k8s_profile.go`: build the rows from `K8sVersions`, and preselect Early Adopter when Balanced is near its end of life.
- `pkg/config/prompt/resume.go`, `state_helpers.go`: offer to move a loaded older KubeAid release forward, and ask the questions before the table again for a run saved by an older ClusterAid.
- `pkg/config/prompt/autodetect.go`: `detectK8sVersion` stays only as the fallback when the versions can't be looked up; the preselected row comes from the rows.
- `prompt.go`, `provider_azure.go`, `provider_aws.go`, `provider_byoh.go`: Azure's and AWS's control plane (and AKS's or EKS's credentials and region) and BYOH's Ubuntu release are asked in the version step, before the table.
- New: `pkg/config/parser/k8s_versions.go`, with `AvailableK8sVersions` and the provider check, and tests with stubbed sources.
- New: `pkg/cloud/azure/aks_versions.go` and `pkg/cloud/aws/eks_versions.go`: AKS's and EKS's versions in a region.
- `pkg/config/parser/k8s_eol.go`, `validate.go`: validate against `K8sVersions`, and fetch end-of-life data live where it's needed.
- `cmd/kubeaid-core/root/cluster/`: `cluster upgrade` validates the version it moves to. `cmd/kubeaid-core/root/config/check.go`: warns when another KubeAid's pins weren't checked.
- New: `pkg/repository/url/obmondo.go`: tells Obmondo's KubeAid from a fork, for the newer-release warning in `validate.go` (`warnNewerKubeAid`).
- `cmd/kubeaid-core/root/config/generate.go`: fetches the end-of-life data live.
- `pkg/utils/kubernetes/k0s/k0s.go`: `NewestRelease`. `pkg/cloud/byoh/bundle.go`: the bundles per Ubuntu release, across every page of tags.
- New: `pkg/compatibility/capi_cluster_values.go`: reads the clone's `capi-cluster` pins. `pkg/core/templates.go`, `byoh_lifecycle.go`: the BYOH pins come from the compatibility file.
- `Makefile`: `check-k8s-eol` runs with `STRICT=1` and checks the compatibility file too. `.github/workflows/ci.yaml`: gives its CI job Go and a token for GitHub's API.
- New: `pkg/config/prompt/spinner.go`: the spinner around the version lookups.
- New: `pkg/compatibility/`, with `k8s-compatibility.yaml` and its loader. `parse.go`, `validate.go` and the prompt read the kube-prometheus lists from it, the BYOH code its pins, and `pkg/constants/constants.go` loses them.
- `pkg/core/setup_cluster.go`, `bootstrap_cluster.go`, `kubeaid_compatibility.go`, `upgrade_cluster.go`, `upgrade_cluster_byoh.go`: check the cloned KubeAid's Cluster API, CAPH and kube-prometheus versions before bootstrapping (in `prepareBootstrap`, before anything is created) and upgrading. `devenv create` runs only the kube-prometheus and BYOH checks.
- New: `tools/generators/k8scompat`, which writes the compatibility file. `.github/workflows/refresh-k8s-eol.yaml` and `fetch-k8s-eol.sh` run it daily, and `cog.toml`'s pre-bump hook runs `make check-k8s-eol`.
- `docs/reference/kubernetes-version-support.md`: rewritten around the new rows. `docs/setup/local-k3d.md` and `local-k0s.md`: provider first.
- e2e `prompt_test.go`: the flows pick provider first.

## Open questions

1. Should Hetzner offer a new minor before KubeAid's Cluster API supports it, maybe greyed out with an override flag? Or stay hard-capped?
2. Should the default be Early Adopter instead of N-1, now that it only shows versions the provider can install? (For now it is only when Balanced is near its end of life.)
3. Should KubeAid bump Cluster API on a schedule? Its Helm cron could do it the way it already bumps LinuxAid in `values.yaml`, opening a PR for review, since the CAPA, CAPZ and CAPH versions have to move with it.
4. Should `MaxKubeOneSupportedK8sVersion` move into the compatibility file too? Its range won't move while bare metal stays on KubeOne v1.14, but it would put every limit in one place.
5. Should AKS's rows show AKS's own end-of-support dates, as EKS's do? Today they show upstream's, and say so.
