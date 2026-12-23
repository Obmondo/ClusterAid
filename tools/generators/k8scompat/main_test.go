// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
)

// From Cluster API's versions page on main, December 2026.
const clusterAPIPage = `### Core provider (` + "`cluster-api-controller`" + `)

|                  | v1.13, _Maintenance Mode_ | v1.14             | v1.15             |
|------------------|---------------------------|-------------------|-------------------|
| Kubernetes v1.31 | ✓ (only workload)         | ✓ (only workload) |                   |
| Kubernetes v1.35 | ✓                         | ✓                 | ✓                 |
| Kubernetes v1.36 | ✓ >= v1.13.1              | ✓                 | ✓                 |
| Kubernetes v1.37 | ✓ >= v1.13.6              | ✓ >= v1.14.1      | ✓                 |
| Kubernetes v1.38 |                           | ✓ >= v1.14.6      | ✓ >= v1.15.1      |

### Kubeadm Bootstrap provider
| Kubernetes v1.99 | ✓ | ✓ | ✓ |
`

// From kube-prometheus's README, December 2026.
const kubePrometheusReadme = `## Compatibility

| kube-prometheus stack | Kubernetes 1.35 | Kubernetes 1.36 | Kubernetes 1.37 |
|-----------------------|-----------------|-----------------|-----------------|
| [` + "`release-0.18`" + `](https://github.com/prometheus-operator/kube-prometheus/tree/release-0.18) | ✔ | ✔ | x |
| [` + "`release-0.19`" + `](https://github.com/prometheus-operator/kube-prometheus/tree/release-0.19) | ✔ | ✔ | ✔ |
| [` + "`main`" + `](https://github.com/prometheus-operator/kube-prometheus/tree/main) | ✔ | ✔ | ✔ |
`

func TestParseClusterAPITable(t *testing.T) {
	assert.Equal(t, []compatibility.ClusterAPIRow{
		{From: "v1.13.0", Kubernetes: "v1.35"},
		{From: "v1.13.1", Kubernetes: "v1.36"},
		{From: "v1.13.6", Kubernetes: "v1.37"},
		{From: "v1.14.0", Kubernetes: "v1.36"},
		{From: "v1.14.1", Kubernetes: "v1.37"},
		{From: "v1.14.6", Kubernetes: "v1.38"},
		{From: "v1.15.0", Kubernetes: "v1.37"},
		{From: "v1.15.1", Kubernetes: "v1.38"},
	}, parseClusterAPITable([]byte(clusterAPIPage)), "only the core provider table, without only-workload rows")
}

func TestMergeClusterAPIRows(t *testing.T) {
	existing := []compatibility.ClusterAPIRow{
		{From: "v1.11.1", Kubernetes: "v1.34"},
		{From: "v1.13.6", Kubernetes: "v1.37"},
	}
	fetched := []compatibility.ClusterAPIRow{
		{From: "v1.13.6", Kubernetes: "v1.37"},
		{From: "v1.15.1", Kubernetes: "v1.38"},
	}
	assert.Equal(t, []compatibility.ClusterAPIRow{
		{From: "v1.11.1", Kubernetes: "v1.34"},
		{From: "v1.13.6", Kubernetes: "v1.37"},
		{From: "v1.15.1", Kubernetes: "v1.38"},
	}, mergeClusterAPIRows(existing, fetched), "releases no longer on the page stay")
}

func TestParseKubePrometheusTable(t *testing.T) {
	assert.Equal(t, map[string][]string{
		"release-0.18": {"v1.35", "v1.36"},
		"release-0.19": {"v1.35", "v1.36", "v1.37"},
	}, func() map[string][]string { s, _ := parseKubePrometheusTable([]byte(kubePrometheusReadme)); return s }())
}

func TestParseCAPIClusterValues(t *testing.T) {
	clusterAPI, byoh, err := parseCAPIClusterValues([]byte(
		"global:\n  clusterAPI:\n    version: v1.13.8\n  byoh:\n    version: v2026.12.0-55-g70b60ec5\n"))
	require.NoError(t, err)
	assert.Equal(t, "v1.13.8", clusterAPI)
	assert.Equal(t, "v2026.12.0-55-g70b60ec5", byoh)

	_, _, err = parseCAPIClusterValues([]byte("global:\n  byoh:\n    version: v1\n"))
	require.ErrorContains(t, err, "global.clusterAPI.version")
}

// The built-in file is what render writes, so a refresh only changes what changed.
func TestRenderRoundTrips(t *testing.T) {
	file, err := compatibility.Load()
	require.NoError(t, err)
	parsed, err := compatibility.Parse(render(file))
	require.NoError(t, err)
	assert.Equal(t, file, parsed)
}

func TestWriteNotes(t *testing.T) {
	path := t.TempDir() + "/output"
	require.NoError(t, writeNotes(path, []string{"BYOH moved to v2", "kube-prometheus v0.20.0 : check"}))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "notes<<K8SCOMPAT_NOTES\n- BYOH moved to v2\n- kube-prometheus v0.20.0 : check\nK8SCOMPAT_NOTES\n",
		string(content))

	require.NoError(t, writeNotes("", []string{"only logged"}), "outside GitHub Actions")
}

func TestParseClusterAPITableOfAnotherPage(t *testing.T) {
	assert.Empty(t, parseClusterAPITable([]byte("# a page without the table\n")), "refresh fails on it")
}

// The README's table shows the newest five minor versions : when it moves on, a release keeps the
// older ones it supported.
func TestMergeKubePrometheusMinors(t *testing.T) {
	_, window := parseKubePrometheusTable([]byte(kubePrometheusReadme))
	assert.Equal(t, []string{"v1.35", "v1.36", "v1.37"}, window)
	assert.Equal(t, []string{"v1.33", "v1.34", "v1.35", "v1.36"},
		mergeKubePrometheusMinors([]string{"v1.33", "v1.34", "v1.35", "v1.36"}, []string{"v1.35", "v1.36"}, window),
		"v1.33 and v1.34 are left of the window")
	assert.Equal(t, []string{"v1.35"},
		mergeKubePrometheusMinors([]string{"v1.35", "v1.36"}, []string{"v1.35"}, window),
		"v1.36 is in the window, and no longer ticked")
}
