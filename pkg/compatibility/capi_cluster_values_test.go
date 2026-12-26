// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package compatibility

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// KubeAid 42.0.0's capi-cluster values.yaml, trimmed : global holds a bool, a list and nested maps
// next to the pins.
const kubeAid42Values = `global:
  kubernetes:
    version: v1.37.4
  clusterAPI:
    version: v1.13.8
  enableClusterAutoscaler: false
  capa:
    version: v2.13.1
  caph:
    version: v1.1.14
    deployment:
      affinity:
        nodeAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
            - weight: 100
  byoh:
    version: v2026.12.0-55-g70b60ec5
  capz:
    version: v1.26.2
  additionalUsers: []
`

func TestParseCAPIClusterValues(t *testing.T) {
	got, err := ParseCAPIClusterValues([]byte(kubeAid42Values))
	require.NoError(t, err)
	assert.Equal(t, CAPIClusterPins{
		ClusterAPI: "v1.13.8", BYOH: "v2026.12.0-55-g70b60ec5",
		Providers: map[string]string{ProviderCAPA: "v2.13.1", ProviderCAPH: "v1.1.14", ProviderCAPZ: "v1.26.2"},
	}, got)

	got, err = ParseCAPIClusterValues([]byte("global:\n  clusterAPI:\n    version: v1.11.11\n"))
	require.NoError(t, err)
	assert.Empty(t, got.Providers, "an older chart that pins no provider")
}
