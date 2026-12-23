// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

//go:build e2e_local

package local

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
)

// TestLocalS3Store checks the RustFS from e2e/compose works the way recovery uses it : CloudNativePG
// (barman) writes with server-side encryption, and restores list a bucket one level at a time.
func TestLocalS3Store(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := newS3Client(s3Endpoint())

	endpoints := []string{s3Endpoint()}
	// Where it runs next to clusters, the address their pods use must reach it too.
	if os.Getenv("E2E_GIT_HOST") != "" {
		endpoints = append(endpoints, s3EndpointForClusters(t))
	}
	for _, endpoint := range endpoints {
		for _, bucket := range []string{s3BackupsBucket, s3SealedSecretBucket} {
			_, err := newS3Client(endpoint).HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
			require.NoError(t, err, "bucket %s at %s: is e2e/compose up?", bucket, endpoint)
		}
	}

	prefix := "s3-store-test-" + time.Now().UTC().Format("20060102T150405.000000000")
	keys := []string{prefix + "/top.txt", prefix + "/nested/deeper.txt"}
	t.Cleanup(func() {
		for _, key := range keys {
			_, _ = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
				Bucket: aws.String(s3BackupsBucket), Key: aws.String(key),
			})
		}
	})

	for _, key := range keys {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:               aws.String(s3BackupsBucket),
			Key:                  aws.String(key),
			Body:                 strings.NewReader("content of " + key),
			ServerSideEncryption: s3Types.ServerSideEncryptionAes256,
		})
		require.NoError(t, err, "put %s with server-side encryption: is RUSTFS_SSE_S3_MASTER_KEY set?", key)
	}

	object, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s3BackupsBucket), Key: aws.String(keys[0]),
	})
	require.NoError(t, err)
	defer func() { _ = object.Body.Close() }()
	content, err := io.ReadAll(object.Body)
	require.NoError(t, err)
	require.Equal(t, "content of "+keys[0], string(content))
	require.Equal(t, s3Types.ServerSideEncryptionAes256, object.ServerSideEncryption)

	listed, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:    aws.String(s3BackupsBucket),
		Prefix:    aws.String(prefix + "/"),
		Delimiter: aws.String("/"),
	})
	require.NoError(t, err)
	objects := make([]string, 0, len(listed.Contents))
	for _, item := range listed.Contents {
		objects = append(objects, aws.ToString(item.Key))
	}
	prefixes := make([]string, 0, len(listed.CommonPrefixes))
	for _, item := range listed.CommonPrefixes {
		prefixes = append(prefixes, aws.ToString(item.Prefix))
	}
	require.Equal(t, []string{keys[0]}, objects, "objects at the top level only")
	require.Equal(t, []string{prefix + "/nested/"}, prefixes)
}
