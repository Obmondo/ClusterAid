// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package compatibility

import (
	"fmt"

	"sigs.k8s.io/yaml"
)

// CAPIClusterValuesPath is where a KubeAid checkout keeps the capi-cluster chart's values.
const CAPIClusterValuesPath = "argocd-helm-charts/capi-cluster/values.yaml"

// CAPIClusterPins are the versions KubeAid's capi-cluster chart pins, under global.
type CAPIClusterPins struct {
	ClusterAPI, BYOH string
	// Providers are the infrastructure providers', keyed like KubeAid.Providers. One the chart
	// doesn't pin is missing.
	Providers map[string]string
}

// ParseCAPIClusterValues reads the pins from the capi-cluster chart's values.yaml. It's the one
// reader of them, for the generator and the KubeAid clone check alike : global also holds values
// that aren't pins, like a bool and a list, so it's decoded into named fields only.
func ParseCAPIClusterValues(content []byte) (CAPIClusterPins, error) {
	type pin struct {
		Version string `json:"version"`
	}
	var values struct {
		Global struct {
			ClusterAPI pin `json:"clusterAPI"`
			BYOH       pin `json:"byoh"`
			CAPA       pin `json:"capa"`
			CAPH       pin `json:"caph"`
			CAPZ       pin `json:"capz"`
		} `json:"global"`
	}
	if err := yaml.Unmarshal(content, &values); err != nil {
		return CAPIClusterPins{}, fmt.Errorf("parsing KubeAid's capi-cluster values: %w", err)
	}
	pins := CAPIClusterPins{
		ClusterAPI: values.Global.ClusterAPI.Version, BYOH: values.Global.BYOH.Version,
		Providers: map[string]string{},
	}
	for name, p := range map[string]pin{
		ProviderCAPA: values.Global.CAPA, ProviderCAPH: values.Global.CAPH, ProviderCAPZ: values.Global.CAPZ,
	} {
		if p.Version != "" {
			pins.Providers[name] = p.Version
		}
	}
	return pins, nil
}
