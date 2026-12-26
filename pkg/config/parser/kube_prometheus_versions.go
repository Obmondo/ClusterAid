// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"fmt"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
)

// Swapped in tests.
var compatibilityFn = compatibility.Load

// kubePrometheusVersionsFor returns the kube-prometheus releases KubeAid vendors that support the
// Kubernetes minor version k8sMinor ("v1.37"), oldest first. It fails when there are none.
func kubePrometheusVersionsFor(k8sMinor string) ([]string, error) {
	file, err := compatibilityFn()
	if err != nil {
		return nil, err
	}
	releases := file.KubePrometheusFor(k8sMinor)
	if len(releases) == 0 {
		return nil, fmt.Errorf("unsupported Kubernetes version %s for KubePrometheus compatibility matrix", k8sMinor)
	}
	return releases, nil
}
