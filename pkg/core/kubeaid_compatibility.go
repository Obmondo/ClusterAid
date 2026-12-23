// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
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
//   - Cluster API providers : the Cluster API version its capi-cluster chart pins, and the
//     infrastructure provider's, must support the Kubernetes version. A release line clusteraid
//     doesn't know is refused. Only when parser.CheckProviderK8sVersion is set.
func checkKubeAidCanRun(ctx context.Context, check kubeAidCheck) error {
	if err := checkKubeAidHasKubePrometheus(check); err != nil {
		return err
	}
	// Only where the provider's versions are checked (bootstrap, upgrade, config check) : recover and
	// devenv create act on a cluster that already runs, which a Cluster API line this clusteraid
	// doesn't know mustn't lock out. The checks above stay on : without them KubeAid can't run it.
	if !slices.Contains(clusterAPIProviders, check.Provider) || !parser.CheckProviderK8sVersion {
		return nil
	}

	pins, err := kubeAidPins(check.Dir)
	if err == nil && pins.ClusterAPI == "" {
		err = errors.New("its capi-cluster chart has no global.clusterAPI.version")
	}
	if err != nil {
		printWarning(ctx, "Couldn't read which Cluster API version KubeAid "+check.Version+
			" pins : the K8s version wasn't checked against it", err.Error())
		return nil
	}
	clusterAPI := pins.ClusterAPI
	file, err := compatibility.Load()
	if err != nil {
		return err
	}
	maxK8s, ok := file.MaxK8sForClusterAPI(clusterAPI)
	// A Cluster API line that stops below the oldest Kubernetes version clusteraid runs, like KubeAid
	// 39.0.0's v1.11 : no cluster.k8sVersion helps, and a newer clusteraid doesn't add older lines.
	if (!ok && olderThanEveryRow(clusterAPI, file.ClusterAPI)) ||
		(ok && newerMinor(version.MustParseGeneric(constants.MinSupportedK8sVersion), maxK8s)) {
		return fmt.Errorf("KubeAid %s pins Cluster API %s, which stops below Kubernetes %s, the oldest this clusteraid "+
			"runs : set forks.kubeaid.version to a newer KubeAid release, like %s (Cluster API %s)",
			check.Version, clusterAPI, constants.MinSupportedK8sVersion, file.KubeAid.Release, file.KubeAid.ClusterAPI)
	}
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
	if newerMinor(requested, maxK8s) {
		return fmt.Errorf("KubeAid %s pins Cluster API %s, which supports Kubernetes up to %s : "+
			"set cluster.k8sVersion to %s or older, or forks.kubeaid.version to a KubeAid with a newer Cluster API",
			check.Version, clusterAPI, maxK8s, maxK8s)
	}
	return checkKubeAidInfrastructureProvider(check, file, pins, requested)
}

// checkKubeAidInfrastructureProvider fails when the infrastructure provider the KubeAid checkout
// pins, like CAPH, can't run the version, or isn't one clusteraid knows. CAPA and CAPZ support
// whatever their Cluster API does.
func checkKubeAidInfrastructureProvider(check kubeAidCheck, file compatibility.File, pins compatibility.CAPIClusterPins,
	requested *version.Version,
) error {
	name := parser.InfrastructureProvider(check.Provider)
	pinned := pins.Providers[name]
	if name == "" || pinned == "" {
		return nil // An older KubeAid's chart may not pin it : Cluster API's check stands.
	}
	maxK8s, follows, ok := file.MaxK8sForProvider(name, pinned)
	switch {
	case follows:
		return nil
	case !ok:
		return fmt.Errorf("KubeAid %s pins %s %s, and this clusteraid doesn't know which Kubernetes versions it "+
			"supports, so it can't check the cluster can run %s : use a newer clusteraid, or set "+
			"forks.kubeaid.version to a KubeAid release on a %s it knows, like %s (%s %s)", check.Version,
			strings.ToUpper(name), pinned, check.K8sVersion, strings.ToUpper(name), file.KubeAid.Release,
			strings.ToUpper(name), file.KubeAid.Providers[name])
	case newerMinor(requested, maxK8s):
		return fmt.Errorf("KubeAid %s pins %s %s, which supports Kubernetes up to %s : set cluster.k8sVersion to "+
			"%s or older, or forks.kubeaid.version to a KubeAid with a newer %s", check.Version,
			strings.ToUpper(name), pinned, maxK8s, maxK8s, strings.ToUpper(name))
	}
	return nil
}

// olderThanEveryRow reports whether pinned is older than the first release of every row.
func olderThanEveryRow(pinned string, rows []compatibility.ClusterAPIRow) bool {
	parsed, err := version.ParseSemantic(pinned)
	if err != nil || len(rows) == 0 {
		return false
	}
	for _, row := range rows {
		from, err := version.ParseSemantic(row.From)
		if err != nil || !parsed.LessThan(from) {
			return false
		}
	}
	return true
}

// newerMinor reports whether requested's minor version is newer than maxK8s, like v1.37.
func newerMinor(requested *version.Version, maxK8s string) bool {
	newest := version.MustParseGeneric(maxK8s)
	return requested.Major() > newest.Major() ||
		(requested.Major() == newest.Major() && requested.Minor() > newest.Minor())
}

// kubeAidPins reads the versions the KubeAid checkout's capi-cluster chart pins.
func kubeAidPins(kubeAidDir string) (compatibility.CAPIClusterPins, error) {
	path := filepath.Join(kubeAidDir, compatibility.CAPIClusterValuesPath)
	content, err := os.ReadFile(path)
	if err != nil {
		return compatibility.CAPIClusterPins{}, err
	}
	pins, err := compatibility.ParseCAPIClusterValues(content)
	if err != nil {
		return compatibility.CAPIClusterPins{}, fmt.Errorf("%s: %w", path, err)
	}
	return pins, nil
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
