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
	"slices"
	"sync"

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
}

// KubeAid is the KubeAid release clusteraid is built against.
type KubeAid struct {
	// Release is its version, e.g. "42.0.0".
	Release string `json:"release"`
	// ClusterAPI is the Cluster API version it pins, e.g. "v1.13.8".
	ClusterAPI string `json:"clusterAPI"`
	BYOH       BYOH   `json:"byoh"`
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
	for _, row := range file.ClusterAPI {
		if _, err := version.ParseSemantic(row.From); err != nil {
			return File{}, fmt.Errorf("the clusterAPI row from %q: %w", row.From, err)
		}
		if _, err := version.ParseGeneric(row.Kubernetes); err != nil {
			return File{}, fmt.Errorf("the clusterAPI row from %q: Kubernetes %q: %w", row.From, row.Kubernetes, err)
		}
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

// MaxK8sForClusterAPI returns the newest Kubernetes minor version ("v1.37") the Cluster API
// release clusterAPI ("v1.13.8") supports, and false when the file has no row for its minor version.
func (f File) MaxK8sForClusterAPI(clusterAPI string) (string, bool) {
	pinned, err := version.ParseSemantic(clusterAPI)
	if err != nil {
		return "", false
	}
	var newest *version.Version
	for _, row := range f.ClusterAPI {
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
