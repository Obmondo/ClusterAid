// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsSDKGoV2Config "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"k8s.io/apimachinery/pkg/util/version"
)

// EKSVersion is a Kubernetes minor version EKS offers, and when EKS's standard support for it
// ends.
type EKSVersion struct {
	// Minor is like "1.37".
	Minor string
	// EndOfStandardSupport is like "2027-12-01", "" when EKS doesn't say.
	EndOfStandardSupport string
}

// Credentials are the AWS credentials to list EKS's versions with : a ~/.aws profile, or keys, which
// win as at bootstrap. Both empty is the SDK's own default resolution.
type Credentials struct {
	Profile, AccessKeyID, SecretAccessKey, SessionToken string
}

// SDKConfigFor builds an AWS SDK config from credentials, in region : the prompt and config check
// run before bootstrap puts the keys in the environment.
func SDKConfigFor(ctx context.Context, creds Credentials, region string) (aws.Config, error) {
	options := []func(*awsSDKGoV2Config.LoadOptions) error{awsSDKGoV2Config.WithRegion(region)}
	switch {
	case creds.AccessKeyID != "":
		options = append(options, awsSDKGoV2Config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)))
	case creds.Profile != "":
		options = append(options, awsSDKGoV2Config.WithSharedConfigProfile(creds.Profile))
	}
	return awsSDKGoV2Config.LoadDefaultConfig(ctx, options...)
}

// eksVersionsAPI is the part of the EKS client EKSKubernetesVersions uses. Tests replace it.
type eksVersionsAPI interface {
	DescribeClusterVersions(ctx context.Context, params *eks.DescribeClusterVersionsInput,
		optFns ...func(*eks.Options)) (*eks.DescribeClusterVersionsOutput, error)
}

// newEKSVersionsAPI is replaced in tests.
var newEKSVersionsAPI = func(cfg aws.Config) eksVersionsAPI { return eks.NewFromConfig(cfg) }

// EKSKubernetesVersions lists the Kubernetes minor versions EKS offers in cfg's region on standard
// support, newest first : EKS adds a minor version weeks after upstream, runs its own patch of it,
// and charges extra for extended support.
func EKSKubernetesVersions(ctx context.Context, cfg aws.Config) ([]EKSVersion, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	client := newEKSVersionsAPI(cfg)
	var versions []EKSVersion
	var next *string
	for range 10 {
		answer, err := client.DescribeClusterVersions(ctx, &eks.DescribeClusterVersionsInput{NextToken: next})
		if err != nil {
			return nil, fmt.Errorf("listing EKS's Kubernetes versions in %s: %w", cfg.Region, err)
		}
		for _, v := range answer.ClusterVersions {
			if v.ClusterVersion == nil || !onStandardSupport(v) {
				continue
			}
			if _, err := version.ParseGeneric(*v.ClusterVersion); err != nil {
				continue
			}
			end := ""
			if v.EndOfStandardSupportDate != nil {
				end = v.EndOfStandardSupportDate.UTC().Format(time.DateOnly)
			}
			versions = append(versions, EKSVersion{Minor: *v.ClusterVersion, EndOfStandardSupport: end})
		}
		if next = answer.NextToken; next == nil {
			break
		}
	}
	if len(versions) == 0 {
		// Read as "couldn't check", not as "EKS has nothing" : the caller retries or warns.
		return nil, fmt.Errorf("AWS listed no Kubernetes versions on standard support in %s", cfg.Region)
	}
	slices.SortFunc(versions, func(a, b EKSVersion) int {
		switch va, vb := version.MustParseGeneric(a.Minor), version.MustParseGeneric(b.Minor); {
		case va.LessThan(vb):
			return 1
		case vb.LessThan(va):
			return -1
		}
		return 0
	})
	return versions, nil
}

// onStandardSupport reads versionStatus, like "STANDARD_SUPPORT". The older status field is
// deprecated : the SDK's constants for it ("standard-support") don't match what AWS answers.
func onStandardSupport(v ekstypes.ClusterVersionInformation) bool {
	if v.VersionStatus != "" {
		return v.VersionStatus == ekstypes.VersionStatusStandardSupport
	}
	return strings.EqualFold(strings.ReplaceAll(string(v.Status), "_", "-"),
		string(ekstypes.ClusterVersionStatusStandardSupport))
}
