// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package services

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/cloud/aws/services/fake"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

// Mutates config.ParsedGeneralConfig — sequential only.
func TestCreateS3Bucket(t *testing.T) {
	tests := []struct {
		name    string
		region  string
		client  *fake.S3API
		wantErr bool
		errMsg  string
	}{
		{
			name:   "bucket created successfully in us-east-1",
			region: "us-east-1",
			client: &fake.S3API{
				CreateBucketOutput: &s3.CreateBucketOutput{},
				HeadBucketOutput:   &s3.HeadBucketOutput{},
			},
		},
		{
			name:   "bucket created successfully in non-us-east-1 region",
			region: "eu-west-1",
			client: &fake.S3API{
				CreateBucketOutput: &s3.CreateBucketOutput{},
				HeadBucketOutput:   &s3.HeadBucketOutput{},
			},
		},
		{
			name:   "bucket already owned by you returns nil",
			region: "us-east-1",
			client: &fake.S3API{
				CreateBucketErr: &s3Types.BucketAlreadyOwnedByYou{},
			},
		},
		{
			name:   "CreateBucket returns other error",
			region: "us-east-1",
			client: &fake.S3API{
				CreateBucketErr: fmt.Errorf("access denied"),
			},
			wantErr: true,
			errMsg:  "creating S3 bucket",
		},
		{
			name:   "waiter fails after bucket creation",
			region: "us-east-1",
			client: &fake.S3API{
				CreateBucketOutput: &s3.CreateBucketOutput{},
				HeadBucketErr:      fmt.Errorf("not found"),
			},
			wantErr: true,
			errMsg:  "waiting for S3 bucket",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			savedCfg := config.ParsedGeneralConfig
			t.Cleanup(func() { config.ParsedGeneralConfig = savedCfg })

			config.ParsedGeneralConfig = &config.GeneralConfig{
				Cloud: config.CloudConfig{
					AWS: &config.AWSConfig{Region: tc.region},
				},
			}

			err := CreateS3Bucket(context.Background(), tc.client, "test-bucket")
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errMsg)
				return
			}
			require.NoError(t, err)
		})
	}
}

func gzipped(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	_, err := writer.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return buf.Bytes()
}

func body(content []byte) io.ReadCloser {
	return io.NopCloser(bytes.NewReader(content))
}

func TestReadTopLevelGzippedObjects(t *testing.T) {
	t.Parallel()

	t.Run("reads top-level .gz objects only, sorted, across pages", func(t *testing.T) {
		t.Parallel()
		client := &fake.S3API{
			ListObjectsOutputs: []*s3.ListObjectsV2Output{
				{
					Contents: []s3Types.Object{
						{Key: aws.String("20261202.gz")},
						{Key: aws.String("notes.txt")},
					},
					IsTruncated:           aws.Bool(true),
					NextContinuationToken: aws.String("page-2"),
				},
				{
					Contents: []s3Types.Object{
						{Key: aws.String("20261201.gz")},
						{Key: aws.String("old/20251201.gz")},
					},
					IsTruncated: aws.Bool(false),
				},
			},
			GetObjectOutputs: map[string]*s3.GetObjectOutput{
				"20261201.gz": {Body: body(gzipped(t, "first"))},
				"20261202.gz": {Body: body(gzipped(t, "second"))},
			},
		}

		objects, err := ReadTopLevelGzippedObjects(context.Background(), client, "keys")
		require.NoError(t, err)
		assert.Equal(t, []objectstore.GzippedObject{
			{Name: "20261201.gz", Content: []byte("first")},
			{Name: "20261202.gz", Content: []byte("second")},
		}, objects)
	})

	t.Run("an empty bucket reads as no objects", func(t *testing.T) {
		t.Parallel()
		client := &fake.S3API{
			ListObjectsOutputs: []*s3.ListObjectsV2Output{{IsTruncated: aws.Bool(false)}},
		}

		objects, err := ReadTopLevelGzippedObjects(context.Background(), client, "keys")
		require.NoError(t, err)
		assert.Empty(t, objects)
	})

	t.Run("an object that isn't gzipped fails, naming it", func(t *testing.T) {
		t.Parallel()
		client := &fake.S3API{
			ListObjectsOutputs: []*s3.ListObjectsV2Output{{
				Contents:    []s3Types.Object{{Key: aws.String("20261201.gz")}},
				IsTruncated: aws.Bool(false),
			}},
			GetObjectOutputs: map[string]*s3.GetObjectOutput{
				"20261201.gz": {Body: body([]byte("plain text"))},
			},
		}

		_, err := ReadTopLevelGzippedObjects(context.Background(), client, "keys")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "20261201.gz")
	})

	t.Run("a listing error is returned", func(t *testing.T) {
		t.Parallel()
		client := &fake.S3API{ListObjectsErr: fmt.Errorf("access denied")}

		_, err := ReadTopLevelGzippedObjects(context.Background(), client, "keys")
		require.ErrorContains(t, err, "access denied")
	})
}

// TestNewS3Client_CustomEndpoint checks a store other than AWS is reached at its endpoint, with
// the bucket in the path and the given keys.
func TestNewS3Client_CustomEndpoint(t *testing.T) {
	t.Parallel()

	var paths []string
	var authorizations []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		if r.URL.Query().Get("list-type") == "2" {
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult><Name>keys</Name><IsTruncated>false</IsTruncated>
<Contents><Key>20261201.gz</Key></Contents></ListBucketResult>`)
			return
		}
		_, _ = w.Write(gzipped(t, "key backup"))
	}))
	t.Cleanup(server.Close)

	client := NewS3Client(S3Location{
		Endpoint:        server.URL,
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
	})

	objects, err := ReadTopLevelGzippedObjects(context.Background(), client, "keys")
	require.NoError(t, err)
	assert.Equal(t, []objectstore.GzippedObject{{Name: "20261201.gz", Content: []byte("key backup")}}, objects)
	assert.Equal(t, []string{"/keys", "/keys/20261201.gz"}, paths, "path-style addressing")
	for _, authorization := range authorizations {
		assert.Contains(t, authorization, "Credential=test-access-key/")
	}
}

// KubeAid's backup job uploads to s3://<s3Bucket>/<date>.gz, and many clusters set s3Bucket to a
// folder in the bucket.
func TestReadTopLevelGzippedObjectsInAFolder(t *testing.T) {
	t.Parallel()
	client := &fake.S3API{
		ListObjectsOutputs: []*s3.ListObjectsV2Output{{
			Contents:       []s3Types.Object{{Key: aws.String("sealed-secret/20261229.gz")}},
			CommonPrefixes: []s3Types.CommonPrefix{{Prefix: aws.String("sealed-secret/old/")}},
			IsTruncated:    aws.Bool(false),
		}},
		GetObjectOutputs: map[string]*s3.GetObjectOutput{
			"sealed-secret/20261229.gz": {Body: body(gzipped(t, "key"))},
		},
	}

	objects, err := ReadTopLevelGzippedObjects(context.Background(), client, "keys/sealed-secret/")
	require.NoError(t, err)
	assert.Equal(t, []objectstore.GzippedObject{{Name: "20261229.gz", Content: []byte("key")}}, objects)
	require.Len(t, client.ListObjectsInputs, 1)
	assert.Equal(t, "keys", aws.ToString(client.ListObjectsInputs[0].Bucket))
	assert.Equal(t, "sealed-secret/", aws.ToString(client.ListObjectsInputs[0].Prefix))

	folders := &fake.S3API{ListObjectsOutputs: []*s3.ListObjectsV2Output{{
		CommonPrefixes: []s3Types.CommonPrefix{{Prefix: aws.String("sealed-secret/")}, {Prefix: aws.String("velero/")}},
		IsTruncated:    aws.Bool(false),
	}}}
	got, err := TopLevelFolders(context.Background(), folders, "keys")
	require.NoError(t, err)
	assert.Equal(t, []string{"sealed-secret/", "velero/"}, got)
	assert.Nil(t, folders.ListObjectsInputs[0].Prefix)
}
