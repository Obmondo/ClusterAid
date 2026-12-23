// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// describeClusterVersionsAnswer is the shape AWS's user guide shows for DescribeClusterVersions :
// both status fields upper case, dates as epoch seconds.
const describeClusterVersionsAnswer = `{"clusterVersions": [
  {"clusterVersion": "1.37", "clusterType": "eks", "status": "STANDARD_SUPPORT",
   "versionStatus": "STANDARD_SUPPORT", "endOfStandardSupportDate": 1827878400},
  {"clusterVersion": "1.36", "clusterType": "eks", "status": "STANDARD_SUPPORT",
   "versionStatus": "STANDARD_SUPPORT", "endOfStandardSupportDate": 1816992000},
  {"clusterVersion": "1.33", "clusterType": "eks", "status": "EXTENDED_SUPPORT",
   "versionStatus": "EXTENDED_SUPPORT"}
]}`

func eksAgainst(t *testing.T, answer string) aws.Config {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/cluster-versions", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	return aws.Config{
		Region:       "eu-west-1",
		BaseEndpoint: aws.String(server.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
	}
}

// Through the real SDK client, so the wire's status values are what's compared.
func TestEKSKubernetesVersionsOnTheWire(t *testing.T) {
	got, err := EKSKubernetesVersions(context.Background(), eksAgainst(t, describeClusterVersionsAnswer))
	require.NoError(t, err)
	assert.Equal(t, []EKSVersion{
		{Minor: "1.37", EndOfStandardSupport: "2027-12-04"},
		{Minor: "1.36", EndOfStandardSupport: "2027-07-31"},
	}, got)

	_, err = EKSKubernetesVersions(context.Background(), eksAgainst(t, `{"clusterVersions": []}`))
	require.EqualError(t, err, "AWS listed no Kubernetes versions on standard support in eu-west-1",
		"nothing listed is couldn't check, not EKS has nothing")
}
