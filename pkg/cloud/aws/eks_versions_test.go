// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEKS struct {
	pages []*eks.DescribeClusterVersionsOutput
	err   error
	calls int
}

func (f *fakeEKS) DescribeClusterVersions(context.Context, *eks.DescribeClusterVersionsInput,
	...func(*eks.Options),
) (*eks.DescribeClusterVersionsOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	page := f.pages[f.calls]
	f.calls++
	return page, nil
}

func eksVersion(minor string, status ekstypes.VersionStatus, end string) ekstypes.ClusterVersionInformation {
	info := ekstypes.ClusterVersionInformation{ClusterVersion: aws.String(minor), VersionStatus: status}
	if end != "" {
		date, _ := time.Parse(time.DateOnly, end)
		info.EndOfStandardSupportDate = &date
	}
	return info
}

func TestEKSKubernetesVersions(t *testing.T) {
	fake := &fakeEKS{pages: []*eks.DescribeClusterVersionsOutput{
		{
			ClusterVersions: []ekstypes.ClusterVersionInformation{
				eksVersion("1.36", ekstypes.VersionStatusStandardSupport, "2027-08-02"),
				eksVersion("1.32", ekstypes.VersionStatusExtendedSupport, ""),
			},
			NextToken: aws.String("next"),
		},
		{ClusterVersions: []ekstypes.ClusterVersionInformation{
			eksVersion("1.37", ekstypes.VersionStatusStandardSupport, "2027-12-01"),
		}},
	}}
	prev := newEKSVersionsAPI
	t.Cleanup(func() { newEKSVersionsAPI = prev })
	newEKSVersionsAPI = func(aws.Config) eksVersionsAPI { return fake }

	got, err := EKSKubernetesVersions(context.Background(), aws.Config{Region: "eu-west-1"})
	require.NoError(t, err)
	assert.Equal(t, []EKSVersion{
		{Minor: "1.37", EndOfStandardSupport: "2027-12-01"},
		{Minor: "1.36", EndOfStandardSupport: "2027-08-02"},
	}, got, "every page, newest first, standard support only")

	fake.err = errors.New("AccessDenied")
	_, err = EKSKubernetesVersions(context.Background(), aws.Config{Region: "eu-west-1"})
	require.ErrorContains(t, err, "listing EKS's Kubernetes versions in eu-west-1: AccessDenied")
}
