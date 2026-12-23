// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// checkKubeAidVersion stops recover, before it changes anything, on a cluster pinned to a KubeAid
// release older than the oldest one ClusterAid works with: its velero chart wouldn't load the
// Velero plugins, and the restore couldn't read any backup. Moving to a newer release is a normal
// reviewed PR, best made long before a disaster.
//
// A branch, or a tag that isn't a release number, can't be compared: it's let through with a
// warning in the log. An empty version is ClusterAid's own default, which is new enough.
func checkKubeAidVersion(ctx context.Context, kubeAidVersion string) error {
	if kubeAidVersion == "" {
		return nil
	}

	tooOld, known := kubeAidVersionTooOld(kubeAidVersion)
	if !known {
		slog.WarnContext(ctx, "forkURLs.kubeaid.version isn't a KubeAid release number, so recover can't check it is new enough",
			slog.String("version", kubeAidVersion),
			slog.String("oldest-supported", constants.OldestSupportedKubeAidVersion))
		return nil
	}
	if !tooOld {
		return nil
	}

	return fmt.Errorf("this cluster runs KubeAid %s (forkURLs.kubeaid.version), older than %s, the oldest "+
		"release ClusterAid works with: its velero chart doesn't load the Velero plugins, so the restore "+
		"couldn't read any backup. Nothing was changed. Move the cluster to KubeAid %s or newer in a "+
		"reviewed pull request to kubeaid-config, then run recover again",
		kubeAidVersion, constants.OldestSupportedKubeAidVersion, constants.OldestSupportedKubeAidVersion)
}

// kubeAidVersionTooOld reports whether kubeAidVersion is older than the oldest supported release.
// known is false when it isn't a release number.
func kubeAidVersionTooOld(kubeAidVersion string) (tooOld, known bool) {
	return kubeAidVersionOlderThan(kubeAidVersion, constants.OldestSupportedKubeAidVersion)
}

// kubeAidVersionOlderThan reports whether kubeAidVersion is older than release. known is false
// when it isn't a release number.
func kubeAidVersionOlderThan(kubeAidVersion, release string) (older, known bool) {
	parsed, err := version.ParseSemantic(strings.TrimPrefix(kubeAidVersion, "v"))
	if err != nil {
		return false, false
	}
	return parsed.LessThan(version.MustParseSemantic(release)), true
}
