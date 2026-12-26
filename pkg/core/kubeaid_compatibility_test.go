// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// fakeKubeAid is a KubeAid checkout pinning clusterAPI and vendoring kubePrometheus.
func fakeKubeAid(t *testing.T, clusterAPI string, kubePrometheus ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, release := range kubePrometheus {
		require.NoError(t, os.MkdirAll(kubeAidKubePrometheusDir(dir, release), 0o750))
	}
	if clusterAPI != "" {
		values := filepath.Join(dir, "argocd-helm-charts", "capi-cluster", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(values), 0o750))
		require.NoError(t, os.WriteFile(values,
			[]byte("global:\n  kubernetes:\n    version: v1.33.0\n  clusterAPI:\n    version: "+clusterAPI+"\n"), 0o600))
	}
	return dir
}

// checkingProviderVersions sets parser.CheckProviderK8sVersion, as bootstrap, upgrade and config
// check do.
func checkingProviderVersions(t *testing.T, on bool) {
	t.Helper()
	prev := parser.CheckProviderK8sVersion
	t.Cleanup(func() { parser.CheckProviderK8sVersion = prev })
	parser.CheckProviderK8sVersion = on
}

func TestCheckKubeAidCanRun(t *testing.T) {
	ctx := context.Background()
	checkingProviderVersions(t, true)
	builtIn := compatibility.MustLoad().KubeAid

	t.Run("a KubeAid that can run it", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.13.8", "v0.19.0"), Version: "42.0.0",
			Provider: constants.CloudProviderHetzner, K8sVersion: "v1.37.4", KubePrometheus: "v0.19.0",
		})
		require.NoError(t, err)
	})

	t.Run("an older Cluster API refuses a newer Kubernetes", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.11.11", "v0.19.0"), Version: "39.0.0",
			Provider: constants.CloudProviderAWS, K8sVersion: "v1.37.4", KubePrometheus: "v0.19.0",
		})
		require.EqualError(t, err, "KubeAid 39.0.0 pins Cluster API v1.11.11, which stops below Kubernetes v1.35, "+
			"the oldest this clusteraid runs : set forks.kubeaid.version to a newer KubeAid release, like "+
			builtIn.Release+" (Cluster API "+builtIn.ClusterAPI+")", "no cluster.k8sVersion helps : KubeAid 39.0.0's v1.11 stops at v1.34")
	})

	t.Run("a Cluster API refuses a Kubernetes newer than it supports", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.13.8", "v0.19.0"), Version: "42.0.0",
			Provider: constants.CloudProviderAWS, K8sVersion: "v1.38.1", KubePrometheus: "v0.19.0",
		})
		require.EqualError(t, err, "KubeAid 42.0.0 pins Cluster API v1.13.8, which supports Kubernetes up to v1.37 : "+
			"set cluster.k8sVersion to v1.37 or older, or forks.kubeaid.version to a KubeAid with a newer Cluster API")
	})

	t.Run("a Cluster API this clusteraid doesn't know is refused, with what to do", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.99.0"), Version: "99.0.0",
			Provider: constants.CloudProviderAzure, K8sVersion: "v1.37.4",
		})
		require.ErrorContains(t, err, "KubeAid 99.0.0 pins Cluster API v1.99.0, and this clusteraid doesn't know")
		require.ErrorContains(t, err, "use a newer clusteraid")
	})

	t.Run("a Cluster API older than any row says to use a newer KubeAid", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.10.4"), Version: "37.0.0",
			Provider: constants.CloudProviderHetzner, K8sVersion: "v1.36.8",
		})
		require.ErrorContains(t, err, "KubeAid 37.0.0 pins Cluster API v1.10.4, which stops below Kubernetes v1.35")
		require.ErrorContains(t, err, "set forks.kubeaid.version to a newer KubeAid release")
		require.NotContains(t, err.Error(), "use a newer clusteraid")
	})

	t.Run("an unreadable chart only warns", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, ""), Version: "fork", Provider: constants.CloudProviderBYOH, K8sVersion: "v1.37.4",
		})
		require.NoError(t, err)
	})

	t.Run("local providers don't run Cluster API", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.11.11", "v0.19.0"), Version: "39.0.0",
			Provider: constants.CloudProviderLocal, K8sVersion: "v1.37.4", KubePrometheus: "v0.19.0",
		})
		require.NoError(t, err)
	})

	t.Run("a kube-prometheus KubeAid doesn't vendor", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.13.8", "v0.17.0", "v0.18.0"), Version: "39.0.0",
			Provider: constants.CloudProviderLocal, K8sVersion: "v1.37.4", KubePrometheus: "v0.19.0",
		})
		require.EqualError(t, err, "KubeAid 39.0.0 doesn't have kube-prometheus v0.19.0 "+
			"(build/kube-prometheus/libraries/v0.19.0) : set kubePrometheus.version to one it has, v0.17.0, v0.18.0")
	})
}

func TestKubeAidPins(t *testing.T) {
	got, err := kubeAidPins(fakeKubeAidWithCAPH(t, "v1.1.14"))
	require.NoError(t, err)
	assert.Equal(t, "v1.15.1", got.ClusterAPI)
	assert.Equal(t, "v1.1.14", got.Providers["caph"], "read past global's bool and list, as in KubeAid's chart")

	_, err = kubeAidPins(t.TempDir())
	require.Error(t, err)
}

// fakeKubeAidWithCAPH is a KubeAid checkout pinning Cluster API v1.15.1, which supports 1.38, and
// CAPH caph. Its global also holds a bool and a list, as KubeAid's real chart does.
func fakeKubeAidWithCAPH(t *testing.T, caph string) string {
	t.Helper()
	dir := fakeKubeAid(t, "", "v0.19.0")
	values := filepath.Join(dir, "argocd-helm-charts", "capi-cluster", "values.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(values), 0o750))
	require.NoError(t, os.WriteFile(values, []byte("global:\n  clusterAPI:\n    version: v1.15.1\n"+
		"  enableClusterAutoscaler: true\n  caph:\n    version: "+caph+"\n  capa:\n    version: v2.13.1\n"+
		"  additionalUsers:\n    - name: ops\n"), 0o600))
	return dir
}

func TestCheckKubeAidInfrastructureProvider(t *testing.T) {
	ctx := context.Background()
	checkingProviderVersions(t, true)

	err := checkKubeAidCanRun(ctx, kubeAidCheck{
		Dir: fakeKubeAidWithCAPH(t, "v1.1.14"), Version: "43.0.0",
		Provider: constants.CloudProviderHetzner, K8sVersion: "v1.38.1",
	})
	require.EqualError(t, err, "KubeAid 43.0.0 pins CAPH v1.1.14, which supports Kubernetes up to v1.37 : "+
		"set cluster.k8sVersion to v1.37 or older, or forks.kubeaid.version to a KubeAid with a newer CAPH",
		"Cluster API v1.15.1 supports 1.38, CAPH v1.1.x doesn't")

	err = checkKubeAidCanRun(ctx, kubeAidCheck{
		Dir: fakeKubeAidWithCAPH(t, "v1.9.0"), Version: "50.0.0",
		Provider: constants.CloudProviderHetzner, K8sVersion: "v1.37.4",
	})
	require.ErrorContains(t, err, "KubeAid 50.0.0 pins CAPH v1.9.0, and this clusteraid doesn't know")

	require.NoError(t, checkKubeAidCanRun(ctx, kubeAidCheck{
		Dir: fakeKubeAidWithCAPH(t, "v1.1.14"), Version: "43.0.0",
		Provider: constants.CloudProviderAWS, K8sVersion: "v1.38.1",
	}), "CAPA follows Cluster API")
}

// recover and devenv create act on a cluster that already runs : an unknown Cluster API or CAPH
// line mustn't lock it out, but a kube-prometheus KubeAid doesn't vendor still can't run.
func TestCheckKubeAidCanRunWithoutTheProviderCheck(t *testing.T) {
	ctx := context.Background()
	checkingProviderVersions(t, false)

	require.NoError(t, checkKubeAidCanRun(ctx, kubeAidCheck{
		Dir: fakeKubeAid(t, "v1.99.0"), Version: "99.0.0",
		Provider: constants.CloudProviderAzure, K8sVersion: "v1.37.4",
	}))
	require.NoError(t, checkKubeAidCanRun(ctx, kubeAidCheck{
		Dir: fakeKubeAidWithCAPH(t, "v1.9.0"), Version: "50.0.0",
		Provider: constants.CloudProviderHetzner, K8sVersion: "v1.37.4",
	}))
	require.ErrorContains(t, checkKubeAidCanRun(ctx, kubeAidCheck{
		Dir: fakeKubeAid(t, "v1.13.8", "v0.18.0"), Version: "42.0.0",
		Provider: constants.CloudProviderHetzner, K8sVersion: "v1.37.4", KubePrometheus: "v0.19.0",
	}), "doesn't have kube-prometheus v0.19.0")
}
