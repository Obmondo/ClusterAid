// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/templates"
)

// capiClusterTV returns a TemplateValues for an HCloud VPN cluster with a
// single control-plane replica, ready to render values-capi-cluster.yaml.tmpl.
func capiClusterTV() TemplateValues {
	tv := TemplateValues{
		ClusterConfig: config.ClusterConfig{
			Name: "demo", Type: constants.ClusterTypeVPN, K8sVersion: "v1.31.0",
		},
		ControlPlaneEndpoint: "api.demo.example.com",
		HetznerConfig: &config.HetznerConfig{
			Mode:       constants.HetznerModeHCloud,
			SSHKeyPair: config.HetznerSSHKeyPair{Name: "demo"},
			HCloud: &config.HCloudConfig{
				Zone:      "eu-central",
				ImageName: "ubuntu-24.04",
				HetznerNetwork: config.HetznerNetworkConfig{
					CIDR: "10.0.0.0/16", HCloudServersSubnetCIDR: "10.0.0.0/24",
				},
			},
			ControlPlane: config.HetznerControlPlane{
				HCloud: &config.HCloudControlPlane{
					MachineType: "cpx41",
					Replicas:    1,
					LoadBalancer: config.HCloudControlPlaneLoadBalancer{
						Region: "hel1", Endpoint: "api.demo.example.com",
					},
				},
			},
		},
	}
	tv.ControlPlaneLBPrivateIP = "10.0.0.5"
	tv.KubeaidFork = config.KubeAidForkConfig{URL: "https://example.test/KubeAid.git", Version: "master"}
	tv.KubeaidConfigFork = config.KubeaidConfigForkConfig{URL: "https://example.test/cfg.git", Directory: "demo"}
	return tv
}

// Even a single-node VPN cluster is in the Hetzner Network, behind the pre-created
// control-plane LB.
func TestCapiClusterValuesPreCreatedLB(t *testing.T) {
	out := renderEmbeddedTemplate(t, "templates/argocd-apps/values-capi-cluster.yaml.tmpl", capiClusterTV())

	// Parse the output so indentation bugs (which a string match would
	// miss) surface as a structural mismatch or an unmarshal error.
	var parsed struct {
		Hetzner struct {
			Network      map[string]any `json:"network"`
			ControlPlane struct {
				Endpoint     map[string]any `json:"endpoint"`
				LoadBalancer map[string]any `json:"loadBalancer"`
				HCloud       struct {
					LoadBalancer map[string]any `json:"loadBalancer"`
				} `json:"hcloud"`
			} `json:"controlPlane"`
		} `json:"hetzner"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(out), &parsed),
		"rendered capi-cluster values must be valid YAML:\n%s", out)

	assert.Empty(t, parsed.Hetzner.Network, "must stay on the chart's default private network")

	controlPlane := parsed.Hetzner.ControlPlane
	assert.Equal(t, "api.demo.example.com", controlPlane.Endpoint["host"])
	assert.Equal(t, "10.0.0.5", controlPlane.LoadBalancer["privateIP"])
	assert.Equal(t, false, controlPlane.HCloud.LoadBalancer["enabled"], "CAPH must not create its own control-plane LB")
}

// The audit policy clusteraid injects into APIServer.Files separates its rule
// groups with blank lines, which `nindent 8` turns into lines of 8 spaces.
func TestCapiClusterValuesNoTrailingWhitespace(t *testing.T) {
	tv := capiClusterTV()
	tv.APIServer = config.APIServerConfig{
		Files: []config.FileConfig{{
			Path:    "/etc/kubernetes/audit-policy.yaml",
			Content: "rules:\n  - level: None\n\n  - level: Metadata\n",
		}},
	}

	out := templates.ParseAndExecuteTemplate(
		context.Background(),
		&KubeaidConfigFileTemplates,
		"templates/argocd-apps/values-capi-cluster.yaml.tmpl",
		tv,
	)

	assert.Empty(t, regexp.MustCompile(`(?m)[ \t]+$`).FindAllString(string(out), -1),
		"rendered values-capi-cluster.yaml:\n%s", out)
}
