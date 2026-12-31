// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"github.com/Obmondo/clusteraid/pkg/render"
	"github.com/Obmondo/clusteraid/pkg/storagetypes"
	"github.com/Obmondo/clusteraid/pkg/urlprotocol"
)

var (
	GeneralConfigFileContents []byte

	ParsedGeneralConfig = &GeneralConfig{}
	ParsedSecretsConfig = &SecretsConfig{}
)

type (
	// Non secret configuration options.
	GeneralConfig struct {
		// Git server specific details.
		Git GitConfig `yaml:"git"`

		// The KubeAid repo clusteraid installs from, and your kubeaid-config repo.
		Forks ForksConfig `yaml:"forkURLs" validate:"required"`

		// Kubernetes specific details.
		Cluster ClusterConfig `yaml:"cluster" validate:"required"`

		// Cloud provider specific details.
		Cloud CloudConfig `yaml:"cloud" validate:"required"`

		// Kube Prometheus installation specific details.
		KubePrometheus *KubePrometheusConfig `yaml:"kubePrometheus"`

		// KubeaidStoragectl pins the kubeaid-storagectl release tag
		// used by the bare-metal preKubeadm script when carving the
		// ZFS pool and Ceph partition. Leave nil (block omitted) to
		// fall back to the clusteraid binary's own release version,
		// which is the right default for most operators — every node
		// downloads the storagectl that ships with the clusteraid
		// release that bootstrapped it. Set explicitly to override:
		//
		//   - to pin against a tag newer/older than clusteraid for
		//     testing a fix or rolling back, or
		//   - to point at an unreleased dev build when running a
		//     `go run ./cmd/clusteraid` development bootstrap (the
		//     CLI's KubeaidCLIVersion is empty there and the chart
		//     would otherwise fall through to `latest`, which 404s if
		//     no release has been published yet).
		KubeaidStoragectl *KubeaidStoragectlConfig `yaml:"kubeaidStoragectl"`

		// Obmondo customer specific details:
		//
		//   - customerID: your Obmondo customer ID.
		//   - monitoring: send this cluster's alerts to Obmondo. Needs certPath and keyPath.
		//   - certPath, keyPath: the client certificate Obmondo issued, and its private key.
		//     Set both or neither.
		Obmondo *ObmondoConfig `yaml:"obmondo"`
	}

	// KubeaidStoragectlConfig pins the kubeaid-storagectl release.
	// See GeneralConfig.KubeaidStoragectl for when to set it.
	KubeaidStoragectlConfig struct {
		// Version is the GitHub release tag of kubeaid-storagectl —
		// rendered into the chart as `global.kubeaidStoragectl.version`
		// and used to build the `releases/download/<version>/` URL the
		// node's preKubeadm wget hits. Empty string is treated as "not
		// set" and falls back to clusteraid's own version, same as
		// omitting the parent block.
		Version string `yaml:"version"`
	}

	// Git specific details, used by ClusterAid,
	// to clone repositories from and push changes to the Git server.
	// We enforce the user to use SSH, for authenticating to the Git server.
	GitConfig struct {
		// Path to a CA certificate (PEM) for a Git server behind a private CA. It doesn't work with an
		// HTTPS forkURLs.kubeaid.url yet: clusteraid checks that URL without the certificate and
		// stops. Use the fork's SSH URL, which needs no certificate, and leave this empty.
		CABundlePath string `yaml:"caBundlePath"`
		CABundle     []byte

		// SSH username.
		SSHUsername string `yaml:"sshUsername" validate:"notblank" default:"git"`

		// Either a private key file path or useSSHAgent=true. The
		// embedded struct supplies both yaml fields plus the
		// hydrated PublicKey/Fingerprint, so a YubiKey-backed agent
		// flow and a file-backed flow share one schema.
		*SSHKeyPairConfig `yaml:",inline"`

		// Additional SSH known hosts, one known_hosts line per entry.
		// Merged with known hosts of common Git repo hosting providers (like Azure DevOps, GitLab etc.)
		KnownHosts []string `yaml:"knownHosts"`

		// DisableGitHubApp stops clusteraid from logging in to GitHub for this repo: you add the
		// deploy keys and merge the pull requests yourself. config generate sets it when you pick
		// another Git server, or GitHub can't be reached in the Git step.
		DisableGitHubApp bool `yaml:"disableGitHubApp"`
	}

	// The KubeAid repo clusteraid installs from, and your kubeaid-config repo.
	ForksConfig struct {
		// The KubeAid repo: Obmondo's, or a copy of it.
		KubeaidFork KubeAidForkConfig `yaml:"kubeaid" validate:"required"`

		// Your kubeaid-config repo, which clusteraid pushes the cluster's config to.
		KubeaidConfigFork KubeaidConfigForkConfig `yaml:"kubeaidConfig" validate:"required"`
	}

	// The KubeAid repo.
	KubeAidForkConfig struct {
		// KubeAid repo URL. clusteraid only reads it, so a public HTTPS URL works.
		URL       string `yaml:"url" validate:"required"`
		ParsedURL *urlprotocol.Parsed

		// KubeAid tag or branch, for example 42.0.0. Required, except with the Local provider.
		// "latest" and commit hashes are refused.
		Version string `yaml:"version"`
	}

	// Your kubeaid-config repo.
	KubeaidConfigForkConfig struct {
		// kubeaid-config repo SSH URL. clusteraid pushes to it, over SSH only.
		URL       string `yaml:"url" validate:"required"`
		ParsedURL *urlprotocol.Parsed

		// Name of the directory inside your KubeAid Config repository's k8s folder, where the KubeAid
		// Config files for this cluster will be contained.
		//
		// When not specified, the directory name will default to the cluster name.
		//
		// So, suppose your cluster name is 'staging'. Then, the directory name will default to
		// 'staging'. Or you can customize it to something like 'staging.qa'.
		Directory string `yaml:"directory"`
	}

	ClusterConfig struct {
		// workload runs your apps. vpn hosts NetBird, with Keycloak for its login, for other clusters
		// to join: it needs the Hetzner provider in hcloud mode, plus acmeEmail, keycloak and netbird.
		Type string `yaml:"type" validate:"notblank,oneof=vpn workload" default:"workload"`

		// Name of the Kubernetes cluster.
		//
		// We don't allow using dots in the cluster name, since it can cause issues with tools like
		// ClusterAPI and Cilium : which use the cluster name to generate other configurations.
		Name string `yaml:"name" validate:"notblank"`

		// Kubernetes version, v1.35 or newer : for example v1.36.2. `cluster bootstrap` also refuses
		// end-of-life versions. The supported range is in docs/reference/kubernetes-version-support.md.
		K8sVersion string `yaml:"k8sVersion" validate:"notblank"`

		// Whether you would like to enable Kubernetes Audit Logging out of the box.
		// Suitable Kubernetes API configurations will be done for you automatically. And they can be
		// changed using cluster.apiServer. It works on the same providers as cluster.apiServer.
		//
		// Setting it to false has no effect yet: it's read as unset, and becomes true.
		EnableAuditLogging bool `yaml:"enableAuditLogging" default:"True"`

		// ACMEEmail is the contact email used to register with the ACME
		// CA (Let's Encrypt) when cert-manager's ClusterIssuer is
		// rendered. Required when cluster.type=vpn (the Keycloak and
		// NetBird Ingresses need TLS certs) and when cluster.acmeDNS01
		// is set. Used as Issuer.spec.acme.email.
		ACMEEmail string `yaml:"acmeEmail" validate:"omitempty,email"`

		// ACMEDNS01 switches the rendered ClusterIssuer's solver from
		// the HTTP-01 default to DNS-01. Required for the split-horizon
		// mesh pattern: NetBird-exposed services use real public DNS
		// names (e.g. argocd.staging.acme.com) that only resolve inside
		// the mesh — Let's Encrypt can never reach them over HTTP, but
		// proves ownership via a TXT record on the public zone instead.
		// Requires cluster.acmeEmail plus the provider credential in
		// secrets.yaml (acme.cloudflareApiToken).
		ACMEDNS01 *ACMEDNS01Config `yaml:"acmeDNS01"`

		// Configuration options for the Kubernetes API server. Used on self-managed AWS clusters,
		// Hetzner and BYOH. EKS, Azure, Bare Metal (KubeOne) and Local ignore it.
		APIServer APIServerConfig `yaml:"apiServer"`

		// Lockdown pre-answers the Host Firewall (CCNP) step at the end of
		// a Hetzner bare-metal or hybrid bootstrap. Unset = ask
		// interactively; true = apply without prompting (CI-safe);
		// false = skip the step.
		Lockdown *bool `yaml:"lockdown"`

		// Security selects the optional security ArgoCD Apps. Omitting the
		// block leaves every one of them off, so existing clusters keep
		// their current app set across an upgrade. The Bare Metal
		// (KubeOne) provider ignores it.
		Security SecurityConfig `yaml:"security"`

		// Keycloak declares the Keycloak instance a VPN cluster hosts as
		// NetBird's SSO IdP. Required on cluster.type=vpn (mode=managed →
		// clusteraid installs it; mode=external → operator runs it
		// elsewhere). Not supported on workload clusters — access there is
		// via the NetBird mesh (cluster.netbird), so a keycloak block
		// on a workload cluster is rejected.
		Keycloak *KeycloakConfig `yaml:"keycloak"`

		// NetBird describes the NetBird mesh. Required on a VPN cluster,
		// which hosts NetBird Management, with either Keycloak mode. On a
		// workload cluster, set dns and dnsZone to join the mesh of a VPN
		// cluster, or leave the block out.
		NetBird *NetBirdConfig `yaml:"netbird"`

		// Other than the root user, additional users that you would like to be created in each node.
		// The name can't be ubuntu. EKS, AKS, Bare Metal (KubeOne) and Local ignore it.
		// NOTE : Currently, we can't register additional SSH key-pairs against the root user.
		AdditionalUsers []UserConfig `yaml:"additionalUsers"`

		// ArgoCD specific details.
		ArgoCD ArgoCDConfig `yaml:"argoCD" validate:"required"`
	}

	// ACMEDNS01Config selects and scopes the ClusterIssuer's DNS-01
	// solver. Only Cloudflare is wired today (the chart's solver list
	// also knows route53; extend Provider's oneof when clusteraid
	// grows the matching credential plumbing).
	ACMEDNS01Config struct {
		Provider string `yaml:"provider" default:"cloudflare" validate:"oneof=cloudflare"`

		// DNSZones limits which zones this solver answers challenges
		// for (cert-manager's selector.dnsZones). Empty matches every
		// DNS-01 order — fine when this is the only solver.
		DNSZones []string `yaml:"dnsZones"`
	}

	// SecurityConfig selects the optional security ArgoCD Apps. Both
	// default to false so an existing cluster's app set is unchanged
	// until its config opts in.
	SecurityConfig struct {
		// VulnerabilityScanning deploys trivy-operator together with
		// version-checker. They are one switch because the chart's
		// ImageOutdatedAndVulnerable alert joins both metrics —
		// trivy-operator alone yields an alert that cannot fire.
		VulnerabilityScanning bool `yaml:"vulnerabilityScanning"`

		// RuntimeDetection deploys tetragon. Observability-only until
		// TracingPolicy resources are applied. Needs a BTF-enabled
		// kernel (>= 5.4) on every node.
		RuntimeDetection bool `yaml:"runtimeDetection"`
	}

	ArgoCDConfig struct {
		DeployKeys DeployKeysConfig `yaml:"deployKeys" validate:"required"`
	}

	// DeployKeysConfig holds the SSH keys ArgoCD reads the repos with. They're sealed into the
	// cluster, so each must be a private key file: useSSHAgent doesn't work here.
	//
	// kubeaid is only needed when forkURLs.kubeaid.url is an SSH URL. kubeaidConfig is the read-only
	// key for your kubeaid-config repo: `cluster bootstrap` refuses the key clusteraid pushes with
	// (git.privateKeyFilePath).
	DeployKeysConfig struct {
		Kubeaid       *SSHKeyPairConfig `yaml:"kubeaid"`
		KubeaidConfig SSHKeyPairConfig  `yaml:"kubeaidConfig" validate:"required"`
	}

	// REFER : https://github.com/kubernetes-sigs/cluster-api/blob/main/controlplane/kubeadm/config/crd/bases/controlplane.cluster.x-k8s.io_kubeadmcontrolplanes.yaml.
	//
	// NOTE : Generally, refer to the KubeadmControlPlane CRD instead of the corresponding GoLang
	//        source types linked below. There are some configuration options which appear in the
	//        corresponding GoLang source type, but not in the CRD. If you set those fields, then
	//        they get removed by the Kubeadm control-plane provider. This causes the capi-cluster
	//        ArgoCD App to always be in an OutOfSync state, resulting to ClusterAid not making any
	//        progress!
	APIServerConfig struct {
		ExtraArgs    map[string]string     `yaml:"extraArgs"    default:"{}"`
		ExtraVolumes []HostPathMountConfig `yaml:"extraVolumes" default:"[]"`
		Files        []FileConfig          `yaml:"files"        default:"[]"`
	}

	// KeycloakConfig declares the Keycloak instance a VPN cluster hosts as
	// NetBird's SSO IdP. The parser derives the Realm from DNS when unset
	// and validates the combination against cluster.type. The admin
	// password isn't set here: clusteraid generates it into secrets.yaml
	// (keycloak.adminPassword).
	KeycloakConfig struct {
		// Mode is "managed" (clusteraid installs Keycloak via the
		// keycloakx Helm chart on this cluster) or "external" (Keycloak
		// is already running elsewhere). External also needs
		// keycloak.netBirdBackendClientSecret in secrets.yaml.
		Mode string `yaml:"mode" validate:"oneof=managed external"`

		// DNS is the public hostname Keycloak is reachable at, e.g.
		// "keycloak.vpn.acme.com". Required. Used to derive the OIDC
		// issuer URL NetBird trusts, and (when Realm is unset) to
		// default the realm name.
		DNS string `yaml:"dns" validate:"required"`

		// Realm is the Keycloak realm name. Optional — when empty,
		// clusteraid derives it from DNS via
		// `golang.org/x/net/publicsuffix.EffectiveTLDPlusOne` and the
		// first dot-separated segment of the result. Examples:
		//   keycloak.vpn.acme.com  → "acme"
		//   keycloak.foo.co.uk     → "foo"
		// Set this explicitly to override the derivation.
		Realm string `yaml:"realm"`
	}

	// NetBirdConfig describes this cluster's relationship to the NetBird
	// mesh. It is valid for both cluster.type=vpn (which hosts NetBird
	// Mgmt) and cluster.type=workload (which only joins the mesh):
	// stunDNS, turnDNS and turnUser are meaningful only on the VPN host.
	NetBirdConfig struct {
		// DNS is the public hostname NetBird Management is reachable at,
		// e.g. "netbird.vpn.acme.com". Required for cluster.type=vpn. On a
		// workload cluster, it's the VPN cluster's NetBird, and setting it
		// installs the netbird-operator, which joins the mesh.
		DNS string `yaml:"dns" validate:"omitempty,fqdn"`

		// DNSZone is the mesh DNS domain peers resolve under, e.g.
		// "mesh.acme.com". It has no default, and validation doesn't check
		// that it's there: set it on every cluster in a mesh. VPN clusters
		// pass it to NetBird Mgmt as --dns-domain. The netbird-operator's
		// network router, which exposes services to the mesh, is only
		// installed when it's set, and needs a DNS zone of that name, which
		// you create in the NetBird dashboard.
		DNSZone string `yaml:"dnsZone" validate:"omitempty,fqdn|hostname_rfc1123"`

		// StunDNS is the public hostname Coturn answers STUN queries
		// on, e.g. "stun.vpn.acme.com". Optional: clusteraid derives
		// it as "stun.<base>" where base is DNS with the leading
		// "netbird." stripped (so netbird.vpn.acme.com → stun.vpn.acme.com).
		// Override only when STUN is exposed on a non-standard FQDN.
		StunDNS string `yaml:"stunDNS"`

		// TurnDNS is the public hostname Coturn answers TURN queries
		// on, e.g. "turn.vpn.acme.com". Optional: derived as
		// "turn.<base>" by the same logic as StunDNS.
		TurnDNS string `yaml:"turnDNS"`

		// TurnUser is the static username Coturn / NetBird Mgmt agree
		// on for TURN authentication. The matching password is
		// generated and persisted in the Secret. Optional, defaults
		// to "netbird".
		TurnUser string `yaml:"turnUser" default:"netbird"`

		// ClusterProxy configures the netbird-operator's kube-apiserver
		// proxy (operator >= 0.7.0): a mesh peer that proxies kubectl to
		// the in-cluster apiserver, impersonating the caller's NetBird
		// identity. Omit the block to leave it disabled.
		ClusterProxy *NetBirdClusterProxyConfig `yaml:"clusterProxy"`

		// Groups are extra NetBird groups this cluster OWNS (chart: groups), beyond
		// the derived k8s-<cluster> and k8s-<cluster>-access. Declare a group from ONE
		// cluster only — a duplicate wedges that operator on HTTP 409.
		Groups []string `yaml:"groups" validate:"omitempty,dive,required"`
	}

	// NetBirdClusterProxyConfig configures the netbird-operator kube-apiserver
	// proxy (netbird-operator.clusterProxy in the chart values). The proxy
	// registers under cluster.name (netbird kubernetes write-kubeconfig
	// <cluster.name>).
	NetBirdClusterProxyConfig struct {
		// Enabled toggles the cluster proxy.
		Enabled bool `yaml:"enabled"`

		// RBAC binds NetBird groups to cluster roles via the proxy's
		// identity impersonation.
		RBAC []NetBirdClusterProxyRBACConfig `yaml:"rbac" validate:"omitempty,dive"`
	}

	// NetBirdClusterProxyRBACConfig binds one NetBird group to one
	// ClusterRole through the cluster proxy.
	NetBirdClusterProxyRBACConfig struct {
		Group       string `yaml:"group"       validate:"required"`
		ClusterRole string `yaml:"clusterRole" validate:"required"`
	}

	// REFER : "sigs.k8s.io/cluster-api/bootstrap/kubeadm/api/v1beta1".HostPathMount
	HostPathMountConfig struct {
		Name      string       `yaml:"name"      validate:"notblank"`
		HostPath  string       `yaml:"hostPath"  validate:"notblank"`
		MountPath string       `yaml:"mountPath" validate:"notblank"`
		PathType  HostPathType `yaml:"pathType"  validate:"required"`

		// Whether the mount should be read-only. Setting it to false has no effect yet: it's read as
		// unset, and becomes true.
		ReadOnly bool `yaml:"readOnly" default:"true"`
	}

	// REFER : "sigs.k8s.io/cluster-api/bootstrap/kubeadm/api/v1beta1".File.
	FileConfig struct {
		Path    string `yaml:"path"    validate:"notblank"`
		Content string `yaml:"content" validate:"notblank"`
	}

	UserConfig struct {
		Name         string `yaml:"name"         validate:"required"`
		SSHPublicKey string `yaml:"sshPublicKey" validate:"required"`
	}

	NodeGroup struct {
		// Nodegroup name.
		Name string `yaml:"name" validate:"notblank"`

		// Labels that you want to be propagated to each node in the nodegroup.
		//
		// Each label should meet one of the following criterias to propagate to each of the nodes :
		//
		//   1. Has node-role.kubernetes.io as prefix.
		//   2. Belongs to node-restriction.kubernetes.io domain.
		//   3. Belongs to node.cluster.x-k8s.io domain.
		//
		// REFER : https://cluster-api.sigs.k8s.io/developer/architecture/controllers/metadata-propagation#machine.
		Labels map[string]string `yaml:"labels" default:"{}"`

		// Taints that you want to be propagated to each node in the nodegroup.
		Taints []*Taint `yaml:"taints" default:"[]"`
	}

	AutoScalableNodeGroup struct {
		NodeGroup `yaml:",inline"`

		CPU    uint32 `validate:"required"`
		Memory uint32 `validate:"required"`

		// Minimum number of replicas in the nodegroup. HCloud node groups need at least 1.
		MinSize uint `yaml:"minSize" validate:"required"`

		// Maximum number of replicas in the nodegroup.
		Maxsize uint `yaml:"maxSize" validate:"required"`
	}

	// CloudConfig holds the provider's settings. Set exactly one of aws, azure, hetzner, bare-metal,
	// byoh and local: with more than one, clusteraid uses the first in that order.
	CloudConfig struct {
		AWS     *AWSConfig     `yaml:"aws"`
		Azure   *AzureConfig   `yaml:"azure"`
		Hetzner *HetznerConfig `yaml:"hetzner"`

		// The Bare Metal (KubeOne) provider is deprecated : it stays on K8s v1.35 - v1.36.
		BareMetal *BareMetalConfig `yaml:"bare-metal"`
		BYOH      *BYOHConfig      `yaml:"byoh"`
		Local     *LocalConfig     `yaml:"local"`

		// Backups, and what `cluster recover` rebuilds the cluster from. Not supported on AKS.
		DisasterRecovery *DisasterRecoveryConfig `yaml:"disasterRecovery"`
	}

	// DisasterRecoveryConfig says where the cluster's backups go.
	//
	// veleroBackups is for Velero's volume backups, on AWS and Azure: clusteraid doesn't install
	// Velero with the other providers. sealedSecretsBackups is for the backups of the sealed-secrets
	// keys, which `cluster recover` needs. On AWS, set both bucket names: bootstrap creates both
	// buckets, and fails if a name is empty. On Azure, name the buckets velero-backups and
	// sealed-secrets-backups. Elsewhere, AWS included, the key backup only runs with keys under
	// disasterRecovery.sealedSecretsBackups in secrets.yaml.
	DisasterRecoveryConfig struct {
		// VeleroBackups is where Velero keeps its backups, on AWS and Azure.
		VeleroBackups VeleroBackupsConfig `yaml:"veleroBackups"`

		// SealedSecretsBackups is where the sealed-secrets keys are backed up. The bucket's access
		// keys are in secrets.yaml, under disasterRecovery.sealedSecretsBackups.
		SealedSecretsBackups SealedSecretsBackupsConfig `yaml:"sealedSecretsBackups"`

		// DatabaseBackups is where the Postgres databases ClusterAid sets up, Keycloak's and
		// NetBird's, keep their backups. Its keys are in secrets.yaml, under
		// disasterRecovery.databaseBackups.
		DatabaseBackups *DatabaseBackupsConfig `yaml:"databaseBackups"`
	}

	// VeleroBackupsConfig is Velero's bucket. The name is required on AWS and Azure.
	VeleroBackupsConfig struct {
		BucketName string `yaml:"bucketName"`
	}

	// SealedSecretsBackupsConfig is the sealed-secrets bucket. The name is required on AWS and Azure.
	// With the other providers, an empty name means there is none.
	SealedSecretsBackupsConfig struct {
		// BucketName is the bucket. On an S3 store other than AWS, it may end in a folder, such as
		// keys/sealed-secrets, when the key backups are there instead of at the bucket's top level.
		BucketName string `yaml:"bucketName"`

		// Endpoint is the URL of the S3 store, such as https://s3.example.com. Empty means AWS.
		Endpoint string `yaml:"endpoint" validate:"omitempty,url"`

		// Region is the bucket's region. Empty means us-east-1, which most S3 stores other than
		// AWS accept.
		Region string `yaml:"region"`
	}

	// DatabaseBackupsConfig is the bucket each database backs up to, in its own folder
	// cnpg/<namespace>/<instance>/: point-in-time backups (base backups and WAL) in revision-N/, and
	// nightly dumps in logical_backups/.
	DatabaseBackupsConfig struct {
		// Endpoint is the URL of the S3 store, such as https://s3.example.com. Empty means AWS.
		Endpoint string `yaml:"endpoint" validate:"omitempty,url"`

		// BucketName is the bucket. Give each cluster its own: their folders have the same names.
		BucketName string `yaml:"bucketName" validate:"required"`

		// Region is the bucket's region. Empty means us-east-1.
		Region string `yaml:"region"`

		// Revisions is the point-in-time folder, revision-N, each database archives into,
		// by instance name (keycloak, netbird). A database missing here uses 1. Recovery
		// raises it, because a new database refuses to archive into a folder that holds backups.
		Revisions map[string]int `yaml:"revisions" validate:"dive,gte=0"`
	}

	SSHKeyPairConfig struct {
		// PrivateKeyFilePath is the on-disk SSH private key
		// clusteraid reads to derive PublicKey + Fingerprint and
		// (for cloud-side SSH connections like the Hetzner NAT
		// gateway setup) to authenticate the SSH session. Required
		// when UseSSHAgent is false, and asked for on a terminal if
		// empty; ignored when UseSSHAgent is true (the agent owns
		// the private key — yubikey case — so there's nothing on
		// disk to point at). The key must be in OpenSSH format and
		// have no passphrase.
		PrivateKeyFilePath string `yaml:"privateKeyFilePath"`

		// UseSSHAgent flips the SSH key sourcing from "read a file
		// from PrivateKeyFilePath" to "dial $SSH_AUTH_SOCK and ask
		// the agent for its loaded identities". The first identity
		// supplies PublicKey + Fingerprint; the SSH client (kubeone)
		// signs through the agent socket so yubikey-resident
		// private keys never need to be exported.
		UseSSHAgent bool `yaml:"useSSHAgent"`

		//nolint:gosec // This struct intentionally stores hydrated SSH key material.
		PrivateKey,

		PublicKey,
		Fingerprint string
	}

	// KubePrometheusConfig picks the kube-prometheus release (version), for example v0.19.0. It must
	// support the cluster's Kubernetes version. Unset, clusteraid uses the newest one that does.
	//
	// grafanaURL is Grafana's root URL. It's only used when version is set too.
	KubePrometheusConfig struct {
		Version    string `yaml:"version"`
		GrafanaURL string `yaml:"grafanaURL"`
	}
)

// ObmondoConfig is defined in pkg/render, because render.PromptedConfig
// embeds it and that package must stay importable without dragging this one
// (~1180 transitive packages) along with it. Aliased rather than moved
// outright so this package's own callers, and the yaml tags they unmarshal
// through, are unchanged.
type ObmondoConfig = render.ObmondoConfig

// AWS specific.
type (
	// AWSConfig holds the AWS provider's settings. Without eks, sshKeyName (an EC2 key pair in the
	// region) and controlPlane are required.
	//
	// vpcID isn't used yet: a new VPC is always created. Setting bastionEnabled to false has no effect
	// yet either: it's read as unset, and becomes true.
	AWSConfig struct {
		Region string `yaml:"region" validate:"notblank"`

		// EKS flips the cluster to an AWS managed (EKS) control plane,
		// provisioned via CAPA's AWSManagedControlPlane. Workers stay
		// self-managed MachineDeployments (CAPA's stable EKS worker
		// path), bootstrapped with NodeadmConfig on AL2023 AMIs that
		// CAPA resolves itself — so sshKeyName, controlPlane and
		// per-node-group AMIs must be left unset. Cross-field rules
		// live in pkg/config/parser/validate.go (validateAWSConfig).
		EKS bool `yaml:"eks"`

		SSHKeyName     string                     `yaml:"sshKeyName"`
		VPCID          *string                    `yaml:"vpcID"`
		BastionEnabled bool                       `yaml:"bastionEnabled"         default:"True"`
		ControlPlane   *AWSControlPlane           `yaml:"controlPlane,omitempty"`
		NodeGroups     []AWSAutoScalableNodeGroup `yaml:"nodeGroups"`
	}

	AWSControlPlane struct {
		LoadBalancerScheme string    `yaml:"loadBalancerScheme" default:"internet-facing" validate:"notblank"`
		Replicas           uint32    `yaml:"replicas"                                     validate:"required"`
		InstanceType       string    `yaml:"instanceType"                                 validate:"notblank"`
		AMI                AMIConfig `yaml:"ami"                                          validate:"required"`
	}

	// AWSAutoScalableNodeGroup is a group of EC2 workers. Without eks, ami and sshKeyName are required,
	// and the AMI must match the instance type's CPU architecture. rootVolumeSize is in GB.
	AWSAutoScalableNodeGroup struct {
		AutoScalableNodeGroup `yaml:",inline"`

		AMI            *AMIConfig `yaml:"ami,omitempty"`
		InstanceType   string     `yaml:"instanceType"         validate:"notblank"`
		RootVolumeSize uint32     `yaml:"rootVolumeSize"       validate:"required"`
		SSHKeyName     string     `yaml:"sshKeyName,omitempty"`
	}

	AMIConfig struct {
		ID string `yaml:"id" validate:"notblank"`
	}
)

// Azure specific.
type (
	// AzureConfig holds the Azure provider's settings. Without aks, all of aadApplication,
	// storageAccount, workloadIdentity, sshPublicKey, canonicalUbuntuImage and controlPlane are
	// required.
	AzureConfig struct {
		TenantID       string          `yaml:"tenantID"       validate:"notblank"`
		SubscriptionID string          `yaml:"subscriptionID" validate:"notblank"`
		AADApplication *AADApplication `yaml:"aadApplication"`
		Location       string          `yaml:"location"       validate:"notblank"`

		// AKS flips the cluster to an Azure managed (AKS) control plane,
		// provisioned via CAPZ's AzureManagedControlPlane. Workers become
		// AKS agent pools (AzureManagedMachinePool — CAPZ managed clusters
		// support no other worker shape), scaled by AKS's built-in cluster
		// autoscaler. The control plane, node images and SSH keys are all
		// Azure-managed, and CAPZ authenticates with the AAD service
		// principal directly — so controlPlane, sshPublicKey,
		// canonicalUbuntuImage, storageAccount, workloadIdentity and
		// aadApplication must be left unset. Cross-field rules live in
		// pkg/config/parser/validate.go (validateAzureConfig).
		AKS bool `yaml:"aks"`

		// Name of the storage account created for the cluster's OIDC provider and its backups.
		StorageAccount string `yaml:"storageAccount"`

		WorkloadIdentity *WorkloadIdentity `yaml:"workloadIdentity"`

		SSHPublicKey string `yaml:"sshPublicKey"`

		CanonicalUbuntuImage *CanonicalUbuntuImage `yaml:"canonicalUbuntuImage"`

		ControlPlane *AzureControlPlane           `yaml:"controlPlane,omitempty"`
		NodeGroups   []AzureAutoScalableNodeGroup `yaml:"nodeGroups"`
	}

	AADApplication struct {
		// Object ID of the application's service principal, not its client ID.
		PrincipalID string `yaml:"principalID" validate:"notblank"`
	}

	WorkloadIdentity struct {
		OpenIDProviderSSHKeyPair OpenIDProviderSSHKeyPairConfig `yaml:"openIDProviderSSHKeyPair" validate:"required"`
	}

	OpenIDProviderSSHKeyPairConfig struct {
		SSHKeyPairConfig  `       yaml:",inline"`
		PublicKeyFilePath string `yaml:"publicKeyFilePath" validate:"notblank"`
	}

	CanonicalUbuntuImage struct {
		Offer string `yaml:"offer" validate:"notblank"`
		SKU   string `yaml:"sku"   validate:"notblank"`
	}

	// AzureControlPlane sizes the control-plane VMs. diskSizeGB must be more than 100.
	AzureControlPlane struct {
		LoadBalancerType string `yaml:"loadBalancerType" validate:"notblank"        default:"Public"`
		DiskSizeGB       uint32 `yaml:"diskSizeGB"       validate:"required,gt=100"`
		VMSize           string `yaml:"vmSize"           validate:"notblank"`
		Replicas         uint32 `yaml:"replicas"         validate:"required,gt=0"`
	}

	AzureAutoScalableNodeGroup struct {
		AutoScalableNodeGroup `yaml:",inline"`

		VMSize     string `yaml:"vmSize"     validate:"notblank"`
		DiskSizeGB uint32 `yaml:"diskSizeGB" validate:"required"`
	}
)

// Hetzner specific.
type (
	HetznerConfig struct {
		/*
			The Hetzner mode to use :

			  (1) hcloud : Both the control-plane and the nodegroups will be in HCloud.

			  (2) bare-metal : Both the control-plane and the nodegroups will be in Hetzner Bare Metal.

			  (3) hybrid : The control-plane will be in HCloud, and each node-group can be either in
			               HCloud or Hetzner Bare Metal.
		*/
		Mode string `yaml:"mode" default:"hcloud" validate:"notblank,oneof=bare-metal hcloud hybrid"`

		// The VPN cluster this workload cluster is reached through, when you have one in HCloud. Its
		// servers are attached to this cluster's network, and the load balancers of its
		// Services get no public address. Ignored on VPN clusters.
		HCloudVPNCluster *HCloudVPNClusterConfig `yaml:"hcloudVPNCluster"`

		// Details about the SSH keypair which will be used to SSH into the HCloud or / and Hetzner
		// Bare Metal server.
		// ClusterAid will create the corresponding HCloud or / and Hetzner Bare Metal SSH keypairs,
		// if it / they doesn't already exist.
		SSHKeyPair HetznerSSHKeyPair `yaml:"sshKeyPair" validate:"required"`

		// HCloud specific details.
		HCloud *HCloudConfig `yaml:"hcloud"`

		// Hetzner bare-metal specific details.
		BareMetal *HetznerBareMetalConfig `yaml:"bareMetal"`

		// Control-plane specific details.
		ControlPlane HetznerControlPlane `yaml:"controlPlane" validate:"required"`

		// Details about the node-groups.
		NodeGroups HetznerNodeGroups `yaml:"nodeGroups"`
	}

	HCloudVPNClusterConfig struct {
		// The VPN cluster's cluster.name.
		Name string `yaml:"name" validate:"notblank"`
	}

	HetznerSSHKeyPair struct {
		Name             string `yaml:"name"    validate:"notblank"`
		SSHKeyPairConfig `       yaml:",inline"`
	}

	HCloudConfig struct {
		// Hetzner network zone, for example eu-central. Not a location like hel1.
		Zone      string `yaml:"zone"      validate:"notblank"`
		ImageName string `yaml:"imageName" validate:"notblank" default:"ubuntu-26.04"`

		// NATGatewayServerType is the HCloud server type for the NAT gateway
		// that fronts the private network during bootstrap. cpx22 is a small,
		// cost-optimised x86 box — ample for NAT. Override it if cpx22 is out
		// of stock / not offered in your locations, or you need more throughput
		// (`hcloud server-type list` shows what's available).
		NATGatewayServerType string `yaml:"natGatewayServerType" validate:"notblank" default:"cpx22"`

		// Hetzner Network specific details.
		HetznerNetwork HetznerNetworkConfig `yaml:"hetznerNetwork" validate:"required"`
	}

	HetznerNetworkConfig struct {
		CIDR                    string `yaml:"cidr"                    validate:"cidrv4"`
		HCloudServersSubnetCIDR string `yaml:"hcloudServersSubnetCIDR" validate:"cidrv4"`
	}

	HetznerBareMetalConfig struct {
		// Erase every disk on each server before the OS is installed. An OS upgrade reinstalls the
		// servers too, so set it back to false after the first install: it would erase the Ceph and
		// ZFS data.
		WipeDisks    bool               `yaml:"wipeDisks"    default:"false"`
		InstallImage InstallImageConfig `yaml:"installImage"`

		// Firewall configures the Cilium host-firewall policy (CiliumClusterwideNetworkPolicy)
		// that locks down each bare-metal node's public NIC. Enabled controls whether
		// clusteraid renders the policy at all; AllowSSHFrom feeds the per-CIDR SSH ingress
		// rule. See docs/architecture/hetzner-bare-metal-network-surface.md.
		Firewall FirewallConfig `yaml:"firewall"`

		// ZFS specific configuration.
		// Every node runs a ZFS pool, named primary. We carve out storage for container images, pod
		// logs and pod ephemeral volumes from that ZFS pool, as required.
		// The ZFS pool is a 2-disk mirror, which means it can survive single disk failure.
		// Its size is the default for control-plane / node-group entries that don't set their own.
		ZFS ZFSConfig `yaml:"zfs" validate:"required"`

		// Details about the VSwitch which'll be used to connect the Hetzner Bare Metal servers with
		// the Hetzner Network.
		VSwitch *VSwitchConfig `yaml:"vSwitch"`
	}

	InstallImageConfig struct {
		ImagePath string    `yaml:"imagePath" default:"/root/.oldroot/nfs/images/Ubuntu-2604-resolute-amd64-base.tar.zst" validate:"notblank"`
		VG0       VG0Config `yaml:"vg0"`
	}

	// VG0Config sizes vg0, the LVM volume group the OS is installed in, and the root volume inside it.
	// Both are in GB.
	VG0Config struct {
		Size           int `yaml:"size"           validate:"notblank" default:"80"`
		RootVolumeSize int `yaml:"rootVolumeSize" validate:"notblank" default:"50"`
	}

	VSwitchConfig struct {
		// VLANID is the Hetzner vSwitch VLAN ID. Hetzner's webservice only
		// accepts 4000-4091 (inclusive) — matches
		// pkg/config/validate.{Min,Max}HetznerVLANID, enforced again here
		// (not just at prompt time) so a config from outside the prompt
		// (hand-written, or rendered by the Obmondo API) still fails fast
		// instead of erroring against Hetzner's API mid-bootstrap.
		VLANID int    `yaml:"vlanID" validate:"min=4000,max=4091"`
		Name   string `yaml:"name"   validate:"notblank"`

		// SubnetCIDRBlock is the vSwitch subnet attached to the Hetzner Network.
		// The IP written here doubles as the subnet's gateway (net.ParseCIDR's
		// first return), so "10.0.1.0/24" yields gateway 10.0.1.0 — write the IP
		// you want as the gateway, not just any address in the range.
		SubnetCIDRBlock string `yaml:"subnetCIDRBlock" validate:"cidrv4"`
	}

	// FirewallConfig drives the Cilium host-firewall policy rendered by clusteraid
	// for Hetzner bare-metal clusters. The resulting CiliumClusterwideNetworkPolicy
	// selects every node and locks down the public NIC via eBPF host-endpoint rules.
	// See docs/architecture/hetzner-bare-metal-network-surface.md.
	FirewallConfig struct {
		// Enabled gates whether clusteraid renders the Cilium host-firewall
		// CiliumClusterwideNetworkPolicy at all. Defaults to true; set false to
		// opt out — e.g. a separate upstream L3 firewall appliance already fronts
		// the cluster. A pointer so an explicit "enabled: false" is distinguishable
		// from unset and honoured.
		Enabled *bool `yaml:"enabled"`

		// AllowSSHFrom restricts inbound SSH (22/tcp) on every bare-metal node to
		// these sources. Rendered as a fromCIDR rule in the CCNP. Empty (the
		// default) allows SSH from anywhere — matching the bare-metal posture where
		// nodes are not NetBird peers and have no mesh fallback path. Each entry is
		// an IPv4 address or CIDR (e.g. "203.0.113.4" or "203.0.113.0/24"); a bare
		// address is treated as /32.
		AllowSSHFrom []string `yaml:"allowSshFrom" validate:"omitempty,dive,ipv4|cidrv4"`

		// AllowPublic is a legacy field from the (removed) Hetzner Robot firewall.
		// It is parsed and validated but NOT rendered into the Cilium host-firewall
		// policy — parser.validateHetznerConfig only logs a warning when it is set.
		// The policy's world-facing ports come from hostNetworkPolicy.publicPorts
		// (chart default [80, 443]); 6443 is never world-public — it is a separate
		// rule restricted to hostNetworkPolicy.apiserverSourceCIDRs (the node IPs).
		// To open extra ports to the world, add them to hostNetworkPolicy.publicPorts
		// in the cilium chart values overlay, not here.
		AllowPublic []FirewallPort `yaml:"allowPublic" validate:"omitempty,dive"`
	}

	// FirewallPort is one {port, protocol} entry in FirewallConfig.AllowPublic.
	FirewallPort struct {
		// Port is a single port ("25") or an inclusive range ("30000-32767").
		Port string `yaml:"port" validate:"notblank"`

		// Protocol is "tcp", "udp", or omitted for any protocol.
		Protocol string `yaml:"protocol" validate:"omitempty,oneof=tcp udp"`
	}

	HetznerControlPlane struct {
		HCloud    *HCloudControlPlane           `yaml:"hcloud"`
		BareMetal *HetznerBareMetalControlPlane `yaml:"bareMetal"`

		// Regions is the list of Hetzner regions (lower-case IDs: "fsn1", "hel1", "ash", ...)
		// the CAPH chart constrains control-plane placement to. At least one is required.
		Regions []string `yaml:"regions" validate:"required,min=1,dive,notblank"`

		// ExtraCertSANs are additional DNS names added to the apiserver's
		// TLS cert SAN list, on every Hetzner mode (hcloud, bare-metal,
		// hybrid). The chart merges these with endpoint.host into kubeadm's
		// apiServer.certSANs. Use for any additional hostnames clients reach
		// the apiserver under.
		ExtraCertSANs []string `yaml:"extraCertSANs,omitempty" validate:"omitempty,dive,fqdn|hostname_rfc1123"`
	}

	HCloudControlPlane struct {
		MachineType  string                         `yaml:"machineType"  validate:"notblank"`
		Replicas     uint                           `yaml:"replicas"     validate:"notblank"`
		LoadBalancer HCloudControlPlaneLoadBalancer `yaml:"loadBalancer" validate:"required"`
	}

	HetznerBareMetalControlPlane struct {
		Endpoint       HetznerBareMetalControlPlaneEndpoint `yaml:"endpoint"       validate:"required"`
		BareMetalHosts []*HetznerBareMetalHost              `yaml:"bareMetalHosts" validate:"required,gt=0"`

		// ZFS pool size on each control-plane node. See ZFSConfig.Size for sizing rules.
		// Unset, it inherits cloud.hetzner.bareMetal.zfs.size.
		ZFS ZFSConfig `yaml:"zfs" validate:"required"`

		StoragePlan storagetypes.StoragePlan `yaml:"-"`
	}

	// HetznerBareMetalControlPlaneEndpoint is the IP address of the Kubernetes API (host). Set
	// isFailoverIP when it's a Hetzner failover IP: clusteraid then points it at the first control-plane
	// server, and installs the hetzner-robot app, which keeps it on a working one.
	HetznerBareMetalControlPlaneEndpoint struct {
		IsFailoverIP bool   `yaml:"isFailoverIP"`
		Host         string `yaml:"host"         validate:"ip"`
	}

	// HCloudControlPlaneLoadBalancer sets up the load balancer in front of the Kubernetes API. enabled
	// must be true, even for a single-node cluster, which gets no load balancer. region is a Hetzner
	// location, for example hel1.
	HCloudControlPlaneLoadBalancer struct {
		Enabled bool   `yaml:"enabled" validate:"required"`
		Region  string `yaml:"region"  validate:"notblank"`

		// Endpoint is the FQDN clients use to reach kube-apiserver
		// (CAPI's controlPlaneEndpoint.host, kubeadm cert SAN,
		// kubeconfig server URL). DNS resolution is the operator's
		// responsibility.
		//
		// Required for a single-node cluster (one control-plane
		// replica, no HCloud node groups, no hcloudVPNCluster, mode
		// hcloud): point it at the node's public IP.
		//
		// Optional for other VPN clusters, and for workload clusters
		// with hcloudVPNCluster: when omitted, the LB private IP is
		// used as the control-plane endpoint directly (no public
		// interface, no DNS wait). When set, the LB gets a public
		// interface during bootstrap and clusteraid waits for the
		// operator's DNS A-record to land before continuing.
		//
		// Ignored for the remaining workload clusters.
		Endpoint string `yaml:"endpoint" validate:"omitempty,fqdn"`
	}

	// Details about node-groups in Hetzner.
	HetznerNodeGroups struct {
		// Details about node-groups in HCloud.
		HCloud []HCloudAutoScalableNodeGroup `yaml:"hcloud" validate:"dive"`

		// Details about node-groups in Hetzner Bare Metal.
		BareMetal []*HetznerBareMetalNodeGroup `yaml:"bareMetal"`
	}

	// Details about (autoscalable) node-groups in HCloud.
	HCloudAutoScalableNodeGroup struct {
		AutoScalableNodeGroup `yaml:",inline"`

		// HCloud machine type.
		// You can browse all available HCloud machine types here : https://hetzner.com/cloud.
		MachineType string `yaml:"machineType" validate:"notblank"`

		// Leave it out: clusteraid sets it to the machine type's disk size, whatever you write here.
		RootVolumeSize uint32 `yaml:"rootVolumeSize" validate:"required"`
	}

	HetznerBareMetalNodeGroup struct {
		NodeGroup `yaml:",inline"`

		BareMetalHosts []*HetznerBareMetalHost `yaml:"bareMetalHosts" validate:"required,gt=0"`

		// ZFS pool size on each node in this node-group. See ZFSConfig.Size for sizing rules.
		// Unset, it inherits cloud.hetzner.bareMetal.zfs.size.
		ZFS ZFSConfig `yaml:"zfs" validate:"required"`

		StoragePlan storagetypes.StoragePlan `yaml:"-"`
	}

	// HetznerBareMetalHost is one server: its ID in Hetzner Robot, and the address it gets on the
	// vSwitch, a free one in vSwitch.subnetCIDRBlock.
	HetznerBareMetalHost struct {
		ServerID  string `yaml:"serverID"  validate:"notblank"`
		PrivateIP string `yaml:"privateIP" validate:"ipv4"`
		WWNs      []string
	}

	ZFSConfig struct {
		// ZFS pool size (in GB), on each node in the corresponding node-group.
		// Any positive size is accepted; the storage planner checks that it fits on the disks.
		// Recommended >= 200 GB : 100 GB for container images, 50 GB for pod logs and 50 GB for
		// pod ephemeral volumes, plus the node-local storage your workloads (like Redis) need.
		Size int `yaml:"size" validate:"required,gt=0" default:"220"`
	}
)

// Bare Metal specific.
type (
	// BareMetalConfig configures the deprecated Bare Metal (KubeOne) provider. It stays on
	// K8s v1.35 - v1.36.
	BareMetalConfig struct {
		SSH BareMetalSSHConfig `yaml:"ssh"`

		// Kubelet tuning applied to every host (control-plane and workers).
		Kubelet *BareMetalKubeletConfig `yaml:"kubelet"`

		ControlPlane BareMetalControlPlane `yaml:"controlPlane" validate:"required"`
		NodeGroups   []BareMetalNodeGroup  `yaml:"nodeGroups"`
	}

	// BareMetalKubeletConfig mirrors KubeOne's per-host KubeletConfig.
	// REFER : https://docs.kubermatic.com/kubeone/v1.13/references/kubeone-cluster-v1beta2/#kubeletconfig
	BareMetalKubeletConfig struct {
		SystemReserved map[string]string `yaml:"systemReserved,omitempty"`
		KubeReserved   map[string]string `yaml:"kubeReserved,omitempty"`
		EvictionHard   map[string]string `yaml:"evictionHard,omitempty"`
		MaxPods        *int32            `yaml:"maxPods,omitempty"`
	}

	// BareMetalSSHConfig says how to SSH into the hosts, as root. With neither privateKeyFilePath nor
	// useSSHAgent, the SSH agent is used.
	BareMetalSSHConfig struct {
		Port              uint `yaml:"port"    validate:"required" default:"22"`
		*SSHKeyPairConfig `     yaml:",inline"`

		// The servers' SSH host keys, one known_hosts line each, as ssh-keyscan prints them.
		// clusteraid refuses a server that isn't listed, or shows another key. config generate
		// fills this in.
		KnownHosts []string `yaml:"knownHosts"`
	}

	BareMetalControlPlane struct {
		Endpoint BareMetalControlPlaneEndpoint `yaml:"endpoint" validate:"required"`
		Hosts    []*BareMetalHost              `yaml:"hosts"    validate:"required"`
	}

	BareMetalControlPlaneEndpoint struct {
		Host string `yaml:"host" validate:"notblank"`
		Port uint   `yaml:"port" validate:"required" default:"6443"`
	}

	BareMetalNodeGroup struct {
		NodeGroup `yaml:",inline"`

		Hosts []*BareMetalHost `yaml:"hosts" validate:"required"`
	}

	// BareMetalHost needs publicAddress, privateAddress or both. clusteraid SSHes to the public one
	// first.
	BareMetalHost struct {
		PublicAddress  *string `yaml:"publicAddress"  validate:"notblank"`
		PrivateAddress *string `yaml:"privateAddress" validate:"notblank"`

		// Overrides the top-level SSH settings for this host.
		SSH *BareMetalSSHConfig `yaml:"ssh"`
	}
)

// BYOH (Platform9 Cluster API Provider Bring Your Own Host) specific. Experimental.
// See docs/architecture/byoh-provisioning.md.
type (
	BYOHConfig struct {
		// SSH settings for reaching the hosts as root. Each host can override them.
		SSH BareMetalSSHConfig `yaml:"ssh"`

		// How the hosts reach the management cluster's Kubernetes API. The BYOH agent on every
		// host talks to it until clusterctl move, or for as long as the cluster exists with
		// --skip-clusterctl-move.
		ManagementCluster BYOHManagementClusterConfig `yaml:"managementCluster" validate:"required"`

		// Ubuntu release on the hosts. Platform9 builds Kubernetes bundles per release.
		OS BYOHOSConfig `yaml:"os"`

		// Registry Platform9's Kubernetes bundles are pulled from.
		BundleRegistry string `yaml:"bundleRegistry" validate:"notblank" default:"quay.io/platform9"`

		// Install Kubernetes from those bundles. Set to false for golden images that already have
		// containerd, kubeadm and kubelet at the cluster's Kubernetes version.
		InstallKubernetes *bool `yaml:"installKubernetes" default:"true"`

		// BYOH agent package (OCI bundle) installed on the hosts. Defaults to the version the
		// BYOH controller is pinned to.
		AgentBundle string `yaml:"agentBundle"`

		// Kubelet tuning applied to every node, like the Bare Metal (KubeOne) provider's. Changing it
		// replaces every node, one at a time : BYOH reinstalls a host to change its kubelet.
		Kubelet *BareMetalKubeletConfig `yaml:"kubelet"`

		ControlPlane BYOHControlPlane `yaml:"controlPlane" validate:"required"`
		NodeGroups   []BYOHNodeGroup  `yaml:"nodeGroups"`
	}

	BYOHManagementClusterConfig struct {
		// Address of the machine running clusteraid, as the hosts see it (an IP or a DNS name).
		// When it's an IPv4 address of this machine, the API listens only there; otherwise (a
		// DNS name, or an address NAT maps to this machine) it listens on every address.
		APIServerHost string `yaml:"apiServerHost" validate:"notblank"`

		// Port the K3D management cluster's Kubernetes API is published on.
		APIServerPort uint `yaml:"apiServerPort" validate:"required" default:"6550"`
	}

	BYOHOSConfig struct {
		Version string `yaml:"version" validate:"oneof=22.04 24.04 26.04" default:"24.04"`
		Arch    string `yaml:"arch"    validate:"oneof=amd64"             default:"amd64"`
	}

	BYOHControlPlane struct {
		// Virtual IP for the Kubernetes API, held by kube-vip on one control-plane host at a time.
		// Must be a free address on the hosts' subnet, outside any DHCP range.
		Endpoint BareMetalControlPlaneEndpoint `yaml:"endpoint" validate:"required"`

		// Hosts the control plane may run on.
		Hosts []*BYOHHost `yaml:"hosts" validate:"required"`

		// Number of control-plane nodes. Defaults to one per host. Hosts beyond it are spares : with
		// fewer than 3 control-plane nodes, an upgrade replaces a node by first adding one on a
		// spare host, so keep one.
		Replicas *uint `yaml:"replicas"`
	}

	BYOHNodeGroup struct {
		NodeGroup `yaml:",inline"`

		// Hosts the node group's workers may run on.
		Hosts []*BYOHHost `yaml:"hosts" validate:"required"`

		// Number of workers. Defaults to one per host. With a spare host (more hosts than
		// replicas), rollouts add each new node before removing an old one, instead of replacing
		// nodes in place.
		Replicas *uint `yaml:"replicas"`
	}

	BYOHHost struct {
		// Address clusteraid SSHes to.
		Address string `yaml:"address" validate:"notblank"`

		// The host's IP on the network the cluster's nodes talk to each other over, for hosts with
		// more than one network (like a public and a private one). The node registers with it as
		// its InternalIP. Defaults to the address of the host's default route.
		PrivateAddress string `yaml:"privateAddress" validate:"omitempty,ip"`

		// Overrides the top-level SSH settings for this host.
		SSH *BareMetalSSHConfig `yaml:"ssh"`
	}
)

// Local specific.
type (
	LocalConfig struct {
		// What runs the cluster : k3d (K3s in Docker) or k0s (installed on this machine, Linux only).
		Distribution string `yaml:"distribution" default:"k3d" validate:"omitempty,oneof=k3d k0s"`

		// The cluster's network, with k0s only : cilium, the default, or kube-router, k0s's own. It
		// can't change once the cluster is installed.
		Network string `yaml:"network" validate:"omitempty,oneof=cilium kube-router"`

		// Address other machines on the LAN reach this one on. Empty means only this machine. With k0s,
		// the API listens on every interface either way, like any Kubernetes node's : the address only
		// goes in its certificate and in a kubeconfig for the other machines.
		LANAddress string `yaml:"lanAddress" validate:"omitempty,lan_address"`
	}
)
