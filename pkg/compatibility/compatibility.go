// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package compatibility is what clusteraid knows about the versions its dependencies support :
// the KubeAid release it's built against and what that pins, the Kubernetes versions each Cluster
// API release supports, and the ones each kube-prometheus release KubeAid vendors supports.
//
// It comes from k8s-compatibility.yaml, built into the binary. `make fetch-k8s-eol` regenerates
// it, and the daily refresh workflow opens a pull request when it changes, so support for a new
// Kubernetes version reaches users with a clusteraid release.
package compatibility

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"sync"

	releaseversion "github.com/Masterminds/semver/v3"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/yaml"
)

//go:embed k8s-compatibility.yaml
var data []byte

// File is k8s-compatibility.yaml.
type File struct {
	KubeAid KubeAid `json:"kubeaid"`
	// ClusterAPI has the newest Kubernetes minor version each Cluster API release supports.
	ClusterAPI []ClusterAPIRow `json:"clusterAPI"`
	// KubePrometheus has the Kubernetes minor versions ("v1.37") each kube-prometheus release
	// KubeAid vendors supports, keyed by release ("v0.19.0").
	KubePrometheus map[string][]string `json:"kubePrometheus"`
	// Providers has the newest Kubernetes minor version each Cluster API infrastructure provider
	// release supports, keyed by provider ("caph"), when it limits Kubernetes below Cluster API's
	// own. A provider without rows, like CAPA and CAPZ, supports whatever its Cluster API does.
	Providers map[string][]ClusterAPIRow `json:"providers,omitempty"`
}

// The infrastructure providers KubeAid's capi-cluster chart pins, as KubeAid.Providers keys them.
const (
	ProviderCAPA = "capa"
	ProviderCAPH = "caph"
	ProviderCAPZ = "capz"
)

// KubeAid is the KubeAid release clusteraid is built against.
type KubeAid struct {
	// Release is its version, e.g. "42.0.0".
	Release string `json:"release"`
	// ClusterAPI is the Cluster API version it pins, e.g. "v1.13.8".
	ClusterAPI string `json:"clusterAPI"`
	// Providers are the infrastructure provider versions it pins, like caph : "v1.1.14".
	Providers map[string]string `json:"providers,omitempty"`
	BYOH      BYOH              `json:"byoh"`
}

// BYOH is the BYOH controller KubeAid's capi-cluster chart vendors, and the agent installed on
// the hosts.
type BYOH struct {
	// Version is Platform9's `git describe` tag, e.g. "v2026.12.0-55-g70b60ec5".
	Version string `json:"version"`
	// AgentBundleDigest pins Version's agent bundle : it's installed as root, and tags can be moved.
	AgentBundleDigest string `json:"agentBundleDigest"`
}

// ClusterAPIRow says Cluster API releases of From's minor version, from From on, support
// Kubernetes up to Kubernetes.
type ClusterAPIRow struct {
	From       string `json:"from"`
	Kubernetes string `json:"kubernetes"`
}

var (
	loadOnce sync.Once
	loaded   File
	loadErr  error
)

// Load returns the built-in file. It's checked by the tests, so it only fails on a broken build.
func Load() (File, error) {
	loadOnce.Do(func() { loaded, loadErr = Parse(data) })
	return loaded, loadErr
}

// MustLoad is Load for the values every build has, like the BYOH pins.
func MustLoad() File {
	file, err := Load()
	if err != nil {
		panic(err)
	}
	return file
}

// Parse parses and checks a k8s-compatibility.yaml.
func Parse(content []byte) (File, error) {
	var file File
	if err := yaml.UnmarshalStrict(content, &file); err != nil {
		return File{}, fmt.Errorf("parsing the built-in K8s compatibility data: %w", err)
	}
	if err := checkRows("clusterAPI", file.ClusterAPI); err != nil {
		return File{}, err
	}
	for provider, rows := range file.Providers {
		if err := checkRows(provider, rows); err != nil {
			return File{}, err
		}
	}
	// A release that isn't strict semver, like "v43.0.0", couldn't be compared with the config's.
	if _, err := releaseversion.StrictNewVersion(file.KubeAid.Release); err != nil {
		return File{}, fmt.Errorf("KubeAid's release %q isn't a version like 42.0.0: %w", file.KubeAid.Release, err)
	}
	for release, minors := range file.KubePrometheus {
		if _, err := version.ParseSemantic(release); err != nil {
			return File{}, fmt.Errorf("kube-prometheus %q: %w", release, err)
		}
		for _, minor := range minors {
			if _, err := version.ParseGeneric(minor); err != nil {
				return File{}, fmt.Errorf("kube-prometheus %s: Kubernetes %q: %w", release, minor, err)
			}
		}
	}
	if _, err := version.ParseSemantic(file.KubeAid.ClusterAPI); err != nil {
		return File{}, fmt.Errorf("KubeAid's Cluster API %q: %w", file.KubeAid.ClusterAPI, err)
	}
	return file, nil
}

func checkRows(name string, rows []ClusterAPIRow) error {
	for _, row := range rows {
		if _, err := version.ParseSemantic(row.From); err != nil {
			return fmt.Errorf("the %s row from %q: %w", name, row.From, err)
		}
		if _, err := version.ParseGeneric(row.Kubernetes); err != nil {
			return fmt.Errorf("the %s row from %q: Kubernetes %q: %w", name, row.From, row.Kubernetes, err)
		}
	}
	return nil
}

// MaxK8sForClusterAPI returns the newest Kubernetes minor version ("v1.37") the Cluster API
// release clusterAPI ("v1.13.8") supports, and false when the file has no row for its minor version.
func (f File) MaxK8sForClusterAPI(clusterAPI string) (string, bool) {
	return maxK8sFor(f.ClusterAPI, clusterAPI)
}

// MaxK8sForProvider returns the newest Kubernetes minor version the infrastructure provider
// release ("caph", "v1.1.14") supports. follows is set when the provider has no rows : it supports
// whatever its Cluster API does. ok is false when it has rows, but none for that release's minor.
func (f File) MaxK8sForProvider(provider, release string) (maxK8s string, follows, ok bool) {
	rows, has := f.Providers[provider]
	if !has {
		return "", true, true
	}
	maxK8s, ok = maxK8sFor(rows, release)
	return maxK8s, false, ok
}

// maxK8sFor is the newest Kubernetes minor version a release gets from rows : the newest row of
// its own minor version (release line) it's at least the "from" of.
func maxK8sFor(rows []ClusterAPIRow, release string) (string, bool) {
	pinned, err := version.ParseSemantic(release)
	if err != nil {
		return "", false
	}
	var newest *version.Version
	for _, row := range rows {
		from := version.MustParseSemantic(row.From)
		if from.Major() != pinned.Major() || from.Minor() != pinned.Minor() || pinned.LessThan(from) {
			continue
		}
		if k8s := version.MustParseGeneric(row.Kubernetes); newest == nil || k8s.GreaterThan(newest) {
			newest = k8s
		}
	}
	if newest == nil {
		return "", false
	}
	return fmt.Sprintf("v%d.%d", newest.Major(), newest.Minor()), true
}

// MaxK8s is the newest Kubernetes minor version the Cluster API of the KubeAid release clusteraid
// is built against supports.
func (f File) MaxK8s() (string, bool) {
	return f.MaxK8sForClusterAPI(f.KubeAid.ClusterAPI)
}

// CheckPins fails when a version KubeAid pins has no row : the Cluster API's, or an infrastructure
// provider's that has rows, like CAPH's. Without one, the version table would drop that cap
// without a word, and the KubeAid clone check would refuse every cluster on it. The generator and
// the tests run it ; at runtime the caps say what's missing instead.
func (f File) CheckPins() error {
	if _, ok := f.MaxK8s(); !ok {
		return fmt.Errorf("KubeAid %s pins Cluster API %s, which has no row in Cluster API's versions page yet",
			f.KubeAid.Release, f.KubeAid.ClusterAPI)
	}
	for _, name := range slices.Sorted(maps.Keys(f.Providers)) {
		pinned := f.KubeAid.Providers[name]
		if pinned == "" {
			return fmt.Errorf("KubeAid %s pins no %s version, though %s has rows", f.KubeAid.Release, name, name)
		}
		if _, _, ok := f.MaxK8sForProvider(name, pinned); !ok {
			return fmt.Errorf("KubeAid %s pins %s %s, which has no row in %s's compatibility table yet",
				f.KubeAid.Release, name, pinned, name)
		}
	}
	return nil
}

// KubePrometheusFor returns the kube-prometheus releases that support the Kubernetes minor version
// k8sMinor ("v1.37"), oldest first.
func (f File) KubePrometheusFor(k8sMinor string) []string {
	var releases []string
	for release, minors := range f.KubePrometheus {
		if slices.Contains(minors, k8sMinor) {
			releases = append(releases, release)
		}
	}
	slices.SortFunc(releases, func(a, b string) int {
		switch va, vb := version.MustParseSemantic(a), version.MustParseSemantic(b); {
		case va.LessThan(vb):
			return -1
		case vb.LessThan(va):
			return 1
		}
		return 0
	})
	return releases
}

// BYOHVersion is the BYOH controller and agent version : the capi-cluster chart's
// global.byoh.version, which KubeAid vendors under argocd-helm-charts/capi-cluster/files/byoh/.
func BYOHVersion() string {
	return MustLoad().KubeAid.BYOH.Version
}

// BYOHAgentBundleDigest pins BYOHVersion's agent bundle.
func BYOHAgentBundleDigest() string {
	return MustLoad().KubeAid.BYOH.AgentBundleDigest
}
