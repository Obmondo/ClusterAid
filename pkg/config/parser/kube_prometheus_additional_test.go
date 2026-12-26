// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
)

func TestValidateKubePrometheusVersion_Errors(t *testing.T) {
	stubKubePrometheus(t)

	ctx := context.Background()
	tests := []struct {
		name       string
		kpVersion  string
		k8sVersion string
		wantErrSub string
	}{
		{
			name:       "incompatible KubePrometheus version",
			kpVersion:  "v0.16.0",
			k8sVersion: "v1.35.2",
			wantErrSub: "aren't officially compatible",
		},
		{
			name:       "v1.37 needs KubePrometheus v0.19",
			kpVersion:  "v0.18.0",
			k8sVersion: "v1.37.0",
			wantErrSub: "aren't officially compatible",
		},
		{
			name:       "missing v prefix",
			kpVersion:  "0.16.0",
			k8sVersion: "v1.34.0",
			wantErrSub: "KubePrometheus version must start with 'v'",
		},
		{
			name:       "malformed semver",
			kpVersion:  "vinvalid",
			k8sVersion: "v1.34.0",
			wantErrSub: "failed parsing KubePrometheus semantic version",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateKubePrometheusVersion(ctx, tc.kpVersion, tc.k8sVersion)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErrSub)
		})
	}
}

// Hydration leaves the version unset instead of failing : validation runs after it, and says
// what's wrong with the provider's reason first.
func TestHydrateKubePrometheusVersion_LeavesItUnset(t *testing.T) {
	stubKubePrometheus(t)

	ctx := context.Background()
	for _, k8sVersion := range []string{"v1.38.0", "not-a-version"} {
		t.Run(k8sVersion, func(t *testing.T) {
			origGeneral := config.ParsedGeneralConfig
			t.Cleanup(func() { config.ParsedGeneralConfig = origGeneral })

			config.ParsedGeneralConfig = &config.GeneralConfig{
				Cluster:        config.ClusterConfig{K8sVersion: k8sVersion},
				KubePrometheus: &config.KubePrometheusConfig{},
			}

			hydrateKubePrometheusVersion(ctx)
			assert.Empty(t, config.ParsedGeneralConfig.KubePrometheus.Version)
		})
	}
}

func TestValidateKubePrometheusVersion_ReturnsCanceledWhenContextDone(t *testing.T) {
	stubKubePrometheus(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := validateKubePrometheusVersion(ctx, "v0.16.0", "v1.34.0")
	require.ErrorIs(t, err, context.Canceled)
}
