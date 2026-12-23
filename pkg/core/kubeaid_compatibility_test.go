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

func TestCheckKubeAidCanRun(t *testing.T) {
	ctx := context.Background()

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
		require.EqualError(t, err, "KubeAid 39.0.0 pins Cluster API v1.11.11, which supports Kubernetes up to v1.34 : "+
			"set cluster.k8sVersion to v1.34 or older, or forks.kubeaid.version to a KubeAid with a newer Cluster API")
	})

	t.Run("a Cluster API this clusteraid doesn't know is refused, with what to do", func(t *testing.T) {
		err := checkKubeAidCanRun(ctx, kubeAidCheck{
			Dir: fakeKubeAid(t, "v1.99.0"), Version: "99.0.0",
			Provider: constants.CloudProviderAzure, K8sVersion: "v1.37.4",
		})
		require.ErrorContains(t, err, "KubeAid 99.0.0 pins Cluster API v1.99.0, and this clusteraid doesn't know")
		require.ErrorContains(t, err, "use a newer clusteraid")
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

func TestKubeAidClusterAPIVersion(t *testing.T) {
	got, err := kubeAidClusterAPIVersion(fakeKubeAid(t, "v1.13.8"))
	require.NoError(t, err)
	assert.Equal(t, "v1.13.8", got)

	_, err = kubeAidClusterAPIVersion(t.TempDir())
	require.Error(t, err)
}
