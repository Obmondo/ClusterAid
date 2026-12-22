// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/render"
)

func TestPromptSteps(t *testing.T) {
	local := &PromptedConfig{CloudProvider: constants.CloudProviderLocal, ClusterType: constants.ClusterTypeWorkload}
	assert.Equal(t, []string{stepBasics, stepK8sVersion, "Local cluster access", stepGit}, promptSteps(local))

	// k0s is a cluster someone keeps: it's asked about NetBird, security and Obmondo support.
	k0s := &PromptedConfig{CloudProvider: constants.CloudProviderLocal, LocalDistribution: constants.LocalDistributionK0s}
	assert.Equal(t, []string{
		stepBasics, stepK8sVersion, stepNetBird, "Local cluster access", stepSecurity, stepGit, stepObmondo,
	}, promptSteps(k0s))
	scans, _ := securityDefaults(k0s)
	assert.True(t, scans, "risk scans start on, as on the cloud providers")

	aws := &PromptedConfig{CloudProvider: constants.CloudProviderAWS, ClusterType: constants.ClusterTypeWorkload}
	assert.Equal(t, []string{
		stepBasics, stepK8sVersion, stepNetBird, "AWS settings", stepSecurity, stepGit, stepObmondo,
	}, promptSteps(aws))

	vpn := &PromptedConfig{CloudProvider: constants.CloudProviderHetzner, ClusterType: constants.ClusterTypeVPN}
	assert.Equal(t, []string{
		stepBasics, stepK8sVersion, stepVPN, "Hetzner settings", stepSecurity, stepBackups, stepGit, stepObmondo,
	}, promptSteps(vpn))
}

func TestStepHeader(t *testing.T) {
	// The provider isn't picked yet, so there's no total, but the basics are first for all.
	assert.Contains(t, stepHeader(&PromptedConfig{}, stepBasics), "● [1] Cluster basics")

	// The version comes once the provider is known, so it has the total.
	k0s := &PromptedConfig{CloudProvider: constants.CloudProviderLocal, LocalDistribution: constants.LocalDistributionK0s}
	assert.Contains(t, stepHeader(k0s, stepK8sVersion), "● [2/7] Kubernetes version")

	local := &PromptedConfig{CloudProvider: constants.CloudProviderLocal}
	assert.Contains(t, stepHeader(local, stepGit), "● [4/4] Git repo and keys")

	hetzner := &PromptedConfig{CloudProvider: constants.CloudProviderHetzner, ClusterType: constants.ClusterTypeWorkload}
	assert.Contains(t, stepHeader(hetzner, "Hetzner settings"), "● [4/8] Hetzner settings")
}

// A step the plan doesn't have, like NetBird on Local, gets no number rather than a wrong one.
func TestStepHeaderOutsideThePlan(t *testing.T) {
	local := &PromptedConfig{CloudProvider: constants.CloudProviderLocal}
	header := stepHeader(local, stepNetBird)
	assert.Contains(t, header, stepNetBird)
	assert.NotContains(t, header, "[")
}

// Local only skips the NetBird and Obmondo questions when there's nothing to keep: a mesh or support
// it already has gets its form, pre-filled, so a half-filled block is finished, not kept as it is.
func TestLocalNetBirdAndObmondoQuestions(t *testing.T) {
	restoreJoin, restoreObmondo := runNetBirdJoinForm, runObmondoSupportFormFn
	t.Cleanup(func() { runNetBirdJoinForm, runObmondoSupportFormFn = restoreJoin, restoreObmondo })
	joinAsked, obmondoAsked := false, false
	runNetBirdJoinForm = func(*PromptedConfig) (bool, error) { joinAsked = true; return true, nil }
	runObmondoSupportFormFn = func(*PromptedConfig) error { obmondoAsked = true; return nil }

	local := func() *PromptedConfig {
		return &PromptedConfig{CloudProvider: constants.CloudProviderLocal, ClusterType: constants.ClusterTypeWorkload}
	}

	// Nothing set: neither is asked.
	session := &promptSession{cfg: local(), state: &promptState{}}
	require.NoError(t, session.collectWorkloadNetBirdIfNeeded())
	require.NoError(t, session.collectObmondoSupportIfNeeded())
	assert.False(t, joinAsked)
	assert.False(t, obmondoAsked)

	// A half-filled mesh, from general.yaml or an earlier round on another provider: asked again.
	halfMesh := local()
	halfMesh.NetBirdDNS = "netbird.example.com"
	session = &promptSession{cfg: halfMesh, state: &promptState{}}
	require.NoError(t, session.collectWorkloadNetBirdIfNeeded())
	assert.True(t, joinAsked)
	assert.Equal(t, "netbird.example.com", halfMesh.NetBirdDNS, "the form starts from what's there")

	// Support on without its cert and key: asked, or bootstrap would fail on it.
	noCert := local()
	noCert.Obmondo = &render.ObmondoConfig{CustomerID: "acme", Monitoring: true}
	session = &promptSession{cfg: noCert, state: &promptState{}}
	require.NoError(t, session.collectObmondoSupportIfNeeded())
	assert.True(t, obmondoAsked)

	// Support that's complete stays as it is.
	obmondoAsked = false
	complete := local()
	complete.Obmondo = &render.ObmondoConfig{CustomerID: "acme", Monitoring: true, CertPath: "/c.pem", KeyPath: "/k.pem"}
	session = &promptSession{cfg: complete, state: &promptState{}}
	require.NoError(t, session.collectObmondoSupportIfNeeded())
	assert.False(t, obmondoAsked)
	assert.Equal(t, "acme", complete.Obmondo.CustomerID)
}

// The security questions start on the config's answers. Without them, Local starts with both off.
func TestSecurityDefaults(t *testing.T) {
	scan, tetragon := securityDefaults(&PromptedConfig{CloudProvider: constants.CloudProviderHetzner})
	assert.True(t, scan)
	assert.False(t, tetragon)

	scan, tetragon = securityDefaults(&PromptedConfig{CloudProvider: constants.CloudProviderLocal})
	assert.False(t, scan)
	assert.False(t, tetragon)

	on := true
	scan, tetragon = securityDefaults(&PromptedConfig{
		CloudProvider: constants.CloudProviderLocal, VulnerabilityScanning: &on, RuntimeDetection: &on,
	})
	assert.True(t, scan)
	assert.True(t, tetragon)
}

func TestKubePrometheusFor(t *testing.T) {
	file, err := compatibility.Load()
	require.NoError(t, err)
	minors := map[string]bool{}
	for _, supported := range file.KubePrometheus {
		for _, minor := range supported {
			minors[minor] = true
		}
	}
	for minor := range minors {
		compatible := file.KubePrometheusFor(minor)
		k8s := minor + ".0"
		for _, version := range compatible {
			assert.Equal(t, version, kubePrometheusFor(k8s, version), "a compatible version is kept")
		}
		assert.Equal(t, compatible[len(compatible)-1], kubePrometheusFor(k8s, "v0.1.0"),
			"an incompatible one is replaced by the newest that works")
	}
	assert.Equal(t, "v0.18.0", kubePrometheusFor("not-a-version", "v0.18.0"))
}

// A new key is always recommended. An earlier run's key is offered second, by its path.
func TestKeyOptions(t *testing.T) {
	fresh := keyOptions("")
	assert.Equal(t, "Create a new key (recommended)", fresh[0].Key)
	assert.Equal(t, keyCreate, fresh[0].Value)
	assert.Equal(t, "Use a key file I already have", fresh[1].Key)

	found := keyOptions("~/.ssh/kubeaid-test-argocd")
	assert.Equal(t, "Create a new key (recommended)", found[0].Key)
	assert.Equal(t, "Use the key from an earlier run: ~/.ssh/kubeaid-test-argocd", found[1].Key)
	assert.Equal(t, keyExisting, found[1].Value)
}

func TestFreeKeyPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, createClusterKey("~/.ssh/kubeaid-demo-argocd", "kubeaid-demo-argocd"))
	assert.Equal(t, "~/.ssh/kubeaid-demo-argocd-2", freeKeyPath("~/.ssh/kubeaid-demo-argocd"))

	require.NoError(t, createClusterKey("~/.ssh/kubeaid-demo-argocd-2", "kubeaid-demo-argocd"))
	assert.Equal(t, "~/.ssh/kubeaid-demo-argocd-3", freeKeyPath("~/.ssh/kubeaid-demo-argocd"))
}

func TestNewestStableTag(t *testing.T) {
	assert.Equal(t, "40.0.0", newestStableTag([]string{"v1.0.2", "39.0.1", "40.0.0", "kd-32.9.1", "41.0.0-rc1"}))
	assert.Empty(t, newestStableTag([]string{"kd-32.9.1"}))
}

func TestKubeAidSummary(t *testing.T) {
	assert.Equal(t, "40.0.0", kubeAidSummary(&PromptedConfig{
		KubeaidForkURL: constants.KubeAidPublicHTTPSURL, KubeaidVersion: "40.0.0",
	}))
	assert.Equal(t, "40.0.0 from https://github.com/acme/KubeAid.git", kubeAidSummary(&PromptedConfig{
		KubeaidForkURL: "https://github.com/acme/KubeAid.git", KubeaidVersion: "40.0.0",
	}))
	assert.Contains(t, kubeAidSummary(&PromptedConfig{KubeaidForkURL: constants.KubeAidPublicHTTPSURL}),
		"set forkURLs.kubeaid.version")
}
