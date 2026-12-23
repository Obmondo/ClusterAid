// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// kubeAidCheck is what checkKubeAidCanRun checks the KubeAid checkout against.
type kubeAidCheck struct {
	// Dir is the KubeAid checkout, and Version its forks.kubeaid.version.
	Dir, Version string
	Provider     string
	K8sVersion   string
	// KubePrometheus is the kube-prometheus version the cluster gets, picked or pinned.
	KubePrometheus string
}

// checkKubeAidCanRun fails when the user's own KubeAid can't run what the config asks for : the
// built-in compatibility data is for the KubeAid release clusteraid is built against, and
// forks.kubeaid.version can be another one, or a fork.
//   - kube-prometheus : KubeAid builds it from build/kube-prometheus/libraries/<version>.
//   - Cluster API providers : the Cluster API version its capi-cluster chart pins must support
//     the Kubernetes version. When clusteraid doesn't know that Cluster API version, it warns.
func checkKubeAidCanRun(ctx context.Context, check kubeAidCheck) error {
	if err := checkKubeAidHasKubePrometheus(check); err != nil {
		return err
	}
	if !slices.Contains(clusterAPIProviders, check.Provider) {
		return nil
	}

	clusterAPI, err := kubeAidClusterAPIVersion(check.Dir)
	if err != nil {
		slog.WarnContext(ctx, "Couldn't read which Cluster API version KubeAid pins, so can't check it supports the K8s version",
			slog.String("kubeaid", check.Version), slog.Any("error", err))
		return nil
	}
	file, err := compatibility.Load()
	if err != nil {
		return err
	}
	maxK8s, ok := file.MaxK8sForClusterAPI(clusterAPI)
	if !ok {
		return fmt.Errorf("KubeAid %s pins Cluster API %s, and this clusteraid doesn't know which Kubernetes "+
			"versions it supports, so it can't check the cluster can run %s : use a newer clusteraid, or set "+
			"forks.kubeaid.version to a KubeAid release on a Cluster API it knows, like %s (Cluster API %s)",
			check.Version, clusterAPI, check.K8sVersion, file.KubeAid.Release, file.KubeAid.ClusterAPI)
	}

	requested, err := version.ParseGeneric(check.K8sVersion)
	if err != nil {
		return err
	}
	newest := version.MustParseGeneric(maxK8s)
	if requested.Major() > newest.Major() ||
		(requested.Major() == newest.Major() && requested.Minor() > newest.Minor()) {
		return fmt.Errorf("KubeAid %s pins Cluster API %s, which supports Kubernetes up to %s : "+
			"set cluster.k8sVersion to %s or older, or forks.kubeaid.version to a KubeAid with a newer Cluster API",
			check.Version, clusterAPI, maxK8s, maxK8s)
	}
	return nil
}

// clusterAPIProviders run Cluster API, at the version KubeAid's capi-cluster chart pins.
var clusterAPIProviders = []string{
	constants.CloudProviderAWS, constants.CloudProviderAzure, constants.CloudProviderHetzner,
	constants.CloudProviderBYOH,
}

// kubeAidKubePrometheusDir is where KubeAid vendors a kube-prometheus release.
func kubeAidKubePrometheusDir(kubeAidDir, kubePrometheus string) string {
	return filepath.Join(kubeAidDir, "build", "kube-prometheus", "libraries", kubePrometheus)
}

func checkKubeAidHasKubePrometheus(check kubeAidCheck) error {
	if check.KubePrometheus == "" {
		return nil
	}
	dir := kubeAidKubePrometheusDir(check.Dir, check.KubePrometheus)
	info, err := os.Stat(dir)
	switch {
	case err == nil && info.IsDir():
		return nil
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("checking %s: %w", dir, err)
	}

	msg := fmt.Sprintf("KubeAid %s doesn't have kube-prometheus %s (build/kube-prometheus/libraries/%s)",
		check.Version, check.KubePrometheus, check.KubePrometheus)
	if vendored := kubeAidKubePrometheusReleases(check.Dir); len(vendored) > 0 {
		msg += " : set kubePrometheus.version to one it has, " + strings.Join(vendored, ", ")
	}
	return errors.New(msg)
}

// kubeAidKubePrometheusReleases lists the kube-prometheus releases the KubeAid checkout vendors.
func kubeAidKubePrometheusReleases(kubeAidDir string) []string {
	entries, err := os.ReadDir(filepath.Dir(kubeAidKubePrometheusDir(kubeAidDir, "x")))
	if err != nil {
		return nil
	}
	var releases []string
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "v") {
			releases = append(releases, entry.Name())
		}
	}
	return releases
}

// kubeAidClusterAPIVersion reads global.clusterAPI.version from the KubeAid checkout's
// capi-cluster chart.
func kubeAidClusterAPIVersion(kubeAidDir string) (string, error) {
	path := filepath.Join(kubeAidDir, "argocd-helm-charts", "capi-cluster", "values.yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var values struct {
		Global struct {
			ClusterAPI struct {
				Version string `json:"version"`
			} `json:"clusterAPI"`
		} `json:"global"`
	}
	if err := yaml.Unmarshal(content, &values); err != nil {
		return "", fmt.Errorf("parsing %s: %w", path, err)
	}
	if values.Global.ClusterAPI.Version == "" {
		return "", fmt.Errorf("%s has no global.clusterAPI.version", path)
	}
	return values.Global.ClusterAPI.Version, nil
}
