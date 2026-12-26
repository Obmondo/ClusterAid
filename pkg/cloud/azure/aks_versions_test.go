// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shape of Microsoft.ContainerService's kubernetesVersions answer, trimmed.
const aksVersionsAnswer = `{"values": [
  {"version": "1.38", "isPreview": true, "patchVersions": {"1.38.0": {"upgrades": []}}},
  {"version": "1.37", "patchVersions": {"1.37.1": {"upgrades": []}, "1.37.0": {"upgrades": ["1.37.1"]}}},
  {"version": "1.36", "capabilities": {"supportPlan": ["KubernetesOfficial", "AKSLongTermSupport"]},
   "patchVersions": {"1.36.5": {"upgrades": ["1.37.0", "1.37.1"]}}},
  {"version": "1.33", "capabilities": {"supportPlan": ["AKSLongTermSupport"]}, "patchVersions": {"1.33.9": {}}}
]}`

func TestParseAKSKubernetesVersions(t *testing.T) {
	got, err := parseAKSKubernetesVersions([]byte(aksVersionsAnswer))
	require.NoError(t, err)
	assert.Equal(t, []string{"v1.37.1", "v1.37.0", "v1.36.5"}, got, "newest first, without previews or LTS-only minors")

	_, err = parseAKSKubernetesVersions([]byte("nope"))
	require.Error(t, err)
}

type fakeCredential struct{}

func (fakeCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestAKSKubernetesVersions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		assert.Contains(t, r.URL.Path, "/subscriptions/sub/providers/Microsoft.ContainerService/locations/westeurope/")
		_, _ = w.Write([]byte(aksVersionsAnswer))
	}))
	t.Cleanup(server.Close)
	prev := aksVersionsURL
	t.Cleanup(func() { aksVersionsURL = prev })
	aksVersionsURL = server.URL + "/subscriptions/%s/providers/Microsoft.ContainerService/locations/%s/kubernetesVersions"

	got, err := AKSKubernetesVersions(context.Background(), fakeCredential{}, "sub", "westeurope")
	require.NoError(t, err)
	assert.Equal(t, "v1.37.1", got[0])
}

// A region listing only previews counts as couldn't check, as on EKS.
func TestAKSKubernetesVersionsListingNothing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"values":[{"version":"1.38","isPreview":true,"patchVersions":{"1.38.0":{}}}]}`))
	}))
	t.Cleanup(server.Close)
	prev := aksVersionsURL
	t.Cleanup(func() { aksVersionsURL = prev })
	aksVersionsURL = server.URL + "/subscriptions/%s/providers/Microsoft.ContainerService/locations/%s/kubernetesVersions"

	_, err := AKSKubernetesVersions(context.Background(), fakeCredential{}, "sub", "westeurope")
	require.EqualError(t, err, "Azure listed no generally available AKS Kubernetes versions in westeurope")
}
