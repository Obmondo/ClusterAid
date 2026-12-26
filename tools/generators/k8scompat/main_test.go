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

func TestRowsByLine(t *testing.T) {
	existing := []compatibility.ClusterAPIRow{
		{From: "v1.11.1", Kubernetes: "v1.34"},
		{From: "v1.14.6", Kubernetes: "v1.38"},
	}
	mainPage := []compatibility.ClusterAPIRow{
		{From: "v1.14.7", Kubernetes: "v1.38"},
		{From: "v1.15.1", Kubernetes: "v1.38"},
	}
	branchPage := []compatibility.ClusterAPIRow{
		{From: "v1.13.0", Kubernetes: "v1.35"},
		{From: "v1.14.1", Kubernetes: "v1.37"},
	}
	assert.Equal(t, []compatibility.ClusterAPIRow{
		{From: "v1.11.1", Kubernetes: "v1.34"},
		{From: "v1.13.0", Kubernetes: "v1.35"},
		{From: "v1.14.7", Kubernetes: "v1.38"},
		{From: "v1.15.1", Kubernetes: "v1.38"},
	}, rowsByLine(existing, mainPage, branchPage),
		"main's v1.14 line replaces the stale v1.14.6 row and the branch's; v1.11, on no page, stays")
}

// From CAPH's compatibility page, December 2026.
const caphPage = `| CAPI Version | Hetzner Provider ` + "`v1.0.x`" + ` | Hetzner Provider ` + "`v1.1.x`" + ` |
| ` + "`v1.13.x`" + ` | ❌ | ✅ |

|                   | Hetzner Provider ` + "`v1.0.x`" + ` | Hetzner Provider ` + "`v1.1.x`" + ` |
| ----------------- | ------------------------- | ------------------------- |
| Kubernetes 1.34.x | ✅                        | ✅                        |
| Kubernetes 1.35.x | ❔                        | ✅                        |
| Kubernetes 1.37.x | ❔                        | ✅                        |
`

func TestParseProviderK8sTable(t *testing.T) {
	assert.Equal(t, []compatibility.ClusterAPIRow{
		{From: "v1.0.0", Kubernetes: "v1.34"},
		{From: "v1.1.0", Kubernetes: "v1.37"},
	}, parseProviderK8sTable([]byte(caphPage)), "only tested (✅) counts")
}

func TestParseKubePrometheusTable(t *testing.T) {
	assert.Equal(t, map[string][]string{
		"release-0.18": {"v1.35", "v1.36"},
		"release-0.19": {"v1.35", "v1.36", "v1.37"},
	}, func() map[string][]string { s, _ := parseKubePrometheusTable([]byte(kubePrometheusReadme)); return s }())
}

func TestParseCAPIClusterValues(t *testing.T) {
	pins, err := parseCAPIClusterValues([]byte("global:\n  clusterAPI:\n    version: v1.13.8\n" +
		"  byoh:\n    version: v2026.12.0-55-g70b60ec5\n  capa:\n    version: v2.13.1\n" +
		"  caph:\n    version: v1.1.14\n  capz:\n    version: v1.26.2\n"))
	require.NoError(t, err)
	assert.Equal(t, compatibility.CAPIClusterPins{
		ClusterAPI: "v1.13.8", BYOH: "v2026.12.0-55-g70b60ec5",
		Providers: map[string]string{"capa": "v2.13.1", "caph": "v1.1.14", "capz": "v1.26.2"},
	}, pins)

	_, err = parseCAPIClusterValues([]byte("global:\n  byoh:\n    version: v1\n"))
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

// GitHub lists the release published last first : a backport to an older line mustn't win.
func TestHighestRelease(t *testing.T) {
	got, err := highestRelease([]byte(`[
		{"tag_name": "41.3.1", "draft": false, "prerelease": false},
		{"tag_name": "43.0.0-rc1", "draft": false, "prerelease": true},
		{"tag_name": "44.0.0", "draft": true, "prerelease": false},
		{"tag_name": "42.0.0", "draft": false, "prerelease": false},
		{"tag_name": "kd-50.0.0", "draft": false, "prerelease": false},
		{"tag_name": "39.0.1", "draft": false, "prerelease": false}
	]`))
	require.NoError(t, err)
	assert.Equal(t, "42.0.0", got)

	_, err = highestRelease([]byte(`[]`))
	require.Error(t, err)
}
