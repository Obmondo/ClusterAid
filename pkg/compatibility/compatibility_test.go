// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package compatibility

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuiltInFile(t *testing.T) {
	file, err := Load()
	require.NoError(t, err, "k8s-compatibility.yaml is what `make fetch-k8s-eol` writes")

	assert.NotEmpty(t, file.KubeAid.Release)
	assert.NotEmpty(t, file.KubeAid.BYOH.Version)
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, file.KubeAid.BYOH.AgentBundleDigest)
	require.NoError(t, file.CheckPins(), "every version KubeAid pins needs a row")
	assert.NotEmpty(t, file.KubePrometheus)
}

func TestParse(t *testing.T) {
	t.Run("an unknown field", func(t *testing.T) {
		_, err := Parse([]byte("kubeaid: {clusterAPI: v1.13.8}\nkubePrometeus: {}\n"))
		require.ErrorContains(t, err, "kubePrometeus")
	})

	t.Run("a bad version", func(t *testing.T) {
		_, err := Parse([]byte("kubeaid: {clusterAPI: v1.13.8}\nclusterAPI: [{from: v1.13, kubernetes: v1.37}]\n"))
		require.ErrorContains(t, err, `the clusterAPI row from "v1.13"`)
	})

	t.Run("no Cluster API pin", func(t *testing.T) {
		_, err := Parse([]byte("kubeaid: {release: 42.0.0}\n"))
		require.ErrorContains(t, err, "KubeAid's Cluster API")
	})
}

func TestMaxK8sForClusterAPI(t *testing.T) {
	file := File{ClusterAPI: []ClusterAPIRow{
		{From: "v1.13.0", Kubernetes: "v1.35"},
		{From: "v1.13.1", Kubernetes: "v1.36"},
		{From: "v1.13.6", Kubernetes: "v1.37"},
		{From: "v1.14.0", Kubernetes: "v1.36"},
		{From: "v1.14.6", Kubernetes: "v1.38"},
	}}

	for clusterAPI, want := range map[string]string{
		"v1.13.0": "v1.35",
		"v1.13.5": "v1.36",
		"v1.13.8": "v1.37",
		"v1.14.5": "v1.36",
		"v1.14.6": "v1.38",
	} {
		got, ok := file.MaxK8sForClusterAPI(clusterAPI)
		assert.True(t, ok, clusterAPI)
		assert.Equal(t, want, got, clusterAPI)
	}

	for _, clusterAPI := range []string{"v1.11.11", "v1.16.0", "not-a-version"} {
		_, ok := file.MaxK8sForClusterAPI(clusterAPI)
		assert.False(t, ok, "%s has no row", clusterAPI)
	}
}

func TestKubePrometheusFor(t *testing.T) {
	file := File{KubePrometheus: map[string][]string{
		"v0.19.0": {"v1.35", "v1.36", "v1.37"},
		"v0.17.0": {"v1.33", "v1.34", "v1.35"},
		"v0.18.0": {"v1.33", "v1.34", "v1.35", "v1.36"},
	}}

	assert.Equal(t, []string{"v0.17.0", "v0.18.0", "v0.19.0"}, file.KubePrometheusFor("v1.35"), "oldest first")
	assert.Equal(t, []string{"v0.19.0"}, file.KubePrometheusFor("v1.37"))
	assert.Empty(t, file.KubePrometheusFor("v1.38"))
}

func TestCheckPins(t *testing.T) {
	file := File{
		KubeAid:    KubeAid{Release: "43.0.0", ClusterAPI: "v1.13.8", Providers: map[string]string{ProviderCAPH: "v1.2.0"}},
		ClusterAPI: []ClusterAPIRow{{From: "v1.13.6", Kubernetes: "v1.37"}},
		Providers:  map[string][]ClusterAPIRow{ProviderCAPH: {{From: "v1.1.0", Kubernetes: "v1.37"}}},
	}
	require.EqualError(t, file.CheckPins(),
		"KubeAid 43.0.0 pins caph v1.2.0, which has no row in caph's compatibility table yet",
		"KubeAid moved to a CAPH line before CAPH's docs have it")

	file.KubeAid.Providers[ProviderCAPH] = "v1.1.14"
	require.NoError(t, file.CheckPins())

	file.KubeAid.ClusterAPI = "v1.16.0"
	require.ErrorContains(t, file.CheckPins(), "pins Cluster API v1.16.0, which has no row")
}
