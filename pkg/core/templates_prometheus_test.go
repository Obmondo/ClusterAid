// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

func TestPrometheusScrapeNamespaces(t *testing.T) {
	tests := []struct {
		name            string
		vpnCluster      bool
		managedKeycloak bool
		want            []string
	}{
		{name: "workload cluster: no CNPG", want: nil},
		{
			name:       "VPN cluster with an external Keycloak",
			vpnCluster: true,
			want:       []string{constants.NamespaceCloudNativePG, constants.NamespaceNetBird},
		},
		{
			name:            "VPN cluster with a managed Keycloak",
			vpnCluster:      true,
			managedKeycloak: true,
			want:            []string{constants.NamespaceCloudNativePG, constants.NamespaceNetBird, constants.NamespaceKeycloak},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, prometheusScrapeNamespaces(tt.vpnCluster, tt.managedKeycloak))
		})
	}
}

func TestClusterVarsListsScrapeNamespaces(t *testing.T) {
	values := TemplateValues{
		KubePrometheusConfig:       &config.KubePrometheusConfig{Version: "v0.17.0"},
		PrometheusScrapeNamespaces: []string{constants.NamespaceCloudNativePG, constants.NamespaceNetBird},
	}

	out := renderEmbeddedTemplate(t, "templates/cluster-vars.jsonnet.tmpl", values)

	assert.Contains(t, out, `  prometheus_scrape_namespaces: [
    "cnpg-operator",
    "netbird",
  ],`)
}

func TestClusterVarsWithoutScrapeNamespaces(t *testing.T) {
	values := TemplateValues{
		KubePrometheusConfig: &config.KubePrometheusConfig{Version: "v0.17.0"},
	}

	out := renderEmbeddedTemplate(t, "templates/cluster-vars.jsonnet.tmpl", values)

	assert.Contains(t, out, "  prometheus_scrape_namespaces: [\n  ],")
}

func TestCloudNativePGValuesTurnOnBackupAlerts(t *testing.T) {
	out := renderEmbeddedTemplate(t, "templates/argocd-apps/values-cloudnative-pg.yaml.tmpl", TemplateValues{})

	var values struct {
		CloudNativePG struct {
			Monitoring struct {
				PrometheusRule struct {
					Enabled bool `json:"enabled"`
				} `json:"prometheusRule"`
			} `json:"monitoring"`
		} `json:"cloudnative-pg"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(out), &values), out)
	assert.True(t, values.CloudNativePG.Monitoring.PrometheusRule.Enabled)
}
