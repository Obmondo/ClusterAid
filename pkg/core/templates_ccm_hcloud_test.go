// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// TestCCMHCloudValuesTemplateLoadBalancerEnv exercises the
// HCLOUD_LOAD_BALANCERS_DISABLE_PUBLIC_NETWORK / HCLOUD_LOAD_BALANCERS_USE_PRIVATE_IP
// gates in values-ccm-hcloud.yaml.tmpl.
//
// All the servers share the same Hetzner Network, so USE_PRIVATE_IP — which controls
// how ccm-hcloud attaches LB *backend* targets — and networking must always render.
// DISABLE_PUBLIC_NETWORK controls the LB *frontend* and is workload-behind-VPN only:
// a vpn-type cluster hosts its own public-facing LBs (Keycloak / NetBird ingress).
func TestCCMHCloudValuesTemplateLoadBalancerEnv(t *testing.T) {
	const tmplPath = "templates/argocd-apps/values-ccm-hcloud.yaml.tmpl"

	tests := []struct {
		name            string
		tmplValues      TemplateValues
		wantContains    []string
		wantNotContains []string
	}{
		{
			name: "vpn-type cluster: USE_PRIVATE_IP + networking set, DISABLE_PUBLIC_NETWORK not set",
			tmplValues: TemplateValues{
				ClusterConfig: config.ClusterConfig{Type: constants.ClusterTypeVPN},
				HetznerConfig: &config.HetznerConfig{
					HCloud: &config.HCloudConfig{Zone: "eu-central"},
				},
			},
			wantContains: []string{
				"HCLOUD_LOAD_BALANCERS_USE_PRIVATE_IP:",
				"networking:",
			},
			wantNotContains: []string{
				"HCLOUD_LOAD_BALANCERS_DISABLE_PUBLIC_NETWORK:",
			},
		},
		{
			name: "workload cluster fronted by VPN: both env vars set",
			tmplValues: TemplateValues{
				ClusterConfig: config.ClusterConfig{Type: constants.ClusterTypeWorkload},
				HetznerConfig: &config.HetznerConfig{
					HCloud:           &config.HCloudConfig{Zone: "eu-central"},
					HCloudVPNCluster: &config.HCloudVPNClusterConfig{Name: "vpn-cluster"},
				},
			},
			wantContains: []string{
				"HCLOUD_LOAD_BALANCERS_USE_PRIVATE_IP:",
				"HCLOUD_LOAD_BALANCERS_DISABLE_PUBLIC_NETWORK:",
			},
		},
		{
			name: "standalone workload cluster (no VPN): USE_PRIVATE_IP + networking set, DISABLE_PUBLIC_NETWORK not set",
			tmplValues: TemplateValues{
				ClusterConfig: config.ClusterConfig{Type: constants.ClusterTypeWorkload},
				HetznerConfig: &config.HetznerConfig{
					HCloud: &config.HCloudConfig{Zone: "eu-central"},
				},
			},
			wantContains: []string{
				"HCLOUD_LOAD_BALANCERS_USE_PRIVATE_IP:",
				"networking:",
			},
			wantNotContains: []string{
				"HCLOUD_LOAD_BALANCERS_DISABLE_PUBLIC_NETWORK:",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rendered := renderEmbeddedTemplate(t, tmplPath, tc.tmplValues)

			for _, want := range tc.wantContains {
				assert.Contains(t, rendered, want, "expected %q in rendered output", want)
			}
			for _, notWant := range tc.wantNotContains {
				assert.NotContains(t, rendered, notWant, "expected %q absent from rendered output", notWant)
			}
		})
	}
}
