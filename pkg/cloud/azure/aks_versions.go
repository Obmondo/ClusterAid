// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"k8s.io/apimachinery/pkg/util/version"
)

// aksVersionsURL lists the Kubernetes versions AKS offers in a region. Tests replace it.
var aksVersionsURL = "https://management.azure.com/subscriptions/%s/providers/Microsoft.ContainerService/" +
	"locations/%s/kubernetesVersions?api-version=2024-10-01"

// AKSKubernetesVersions lists the Kubernetes patch versions AKS offers in location, newest first,
// without previews or minor versions only on AKS's long-term support plan : AKS rolls each patch
// out region by region, and has its own versions, not upstream's.
func AKSKubernetesVersions(ctx context.Context, credential azcore.TokenCredential,
	subscriptionID, location string,
) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	token, err := credential.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: []string{"https://management.azure.com/.default"},
	})
	if err != nil {
		return nil, fmt.Errorf("getting an Azure Resource Manager token: %w", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf(aksVersionsURL, url.PathEscape(subscriptionID), url.PathEscape(location)), http.NoBody)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token.Token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		// Azure says why, like a subscription the credentials can't read, in the answer's body.
		var answer struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &answer) == nil && answer.Error.Message != "" {
			return nil, fmt.Errorf("listing AKS's Kubernetes versions in %s: Azure answered %s: %s: %s", location,
				response.Status, answer.Error.Code, answer.Error.Message)
		}
		return nil, fmt.Errorf("listing AKS's Kubernetes versions in %s: Azure answered %s", location, response.Status)
	}
	versions, err := parseAKSKubernetesVersions(body)
	if err == nil && len(versions) == 0 {
		// Counts as couldn't check, like EKS : the caller warns, or offers to retry.
		return nil, fmt.Errorf("Azure listed no generally available AKS Kubernetes versions in %s", location)
	}
	return versions, err
}

// parseAKSKubernetesVersions reads a Microsoft.ContainerService kubernetesVersions answer.
func parseAKSKubernetesVersions(body []byte) ([]string, error) {
	var answer struct {
		Values []struct {
			IsPreview    bool `json:"isPreview"`
			Capabilities struct {
				SupportPlan []string `json:"supportPlan"`
			} `json:"capabilities"`
			PatchVersions map[string]json.RawMessage `json:"patchVersions"`
		} `json:"values"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("decoding AKS's Kubernetes versions: %w", err)
	}
	var versions []string
	for _, minor := range answer.Values {
		// A minor version only on the long-term support plan needs an AKS Premium cluster. An
		// answer without capabilities is an older API's, where every minor version is standard.
		if minor.IsPreview || (len(minor.Capabilities.SupportPlan) > 0 &&
			!slices.Contains(minor.Capabilities.SupportPlan, "KubernetesOfficial")) {
			continue
		}
		for patch := range minor.PatchVersions {
			if _, err := version.ParseSemantic(patch); err == nil {
				versions = append(versions, "v"+strings.TrimPrefix(patch, "v"))
			}
		}
	}
	slices.SortFunc(versions, func(a, b string) int {
		switch va, vb := version.MustParseSemantic(a), version.MustParseSemantic(b); {
		case va.LessThan(vb):
			return 1
		case vb.LessThan(va):
			return -1
		}
		return 0
	})
	return versions, nil
}
