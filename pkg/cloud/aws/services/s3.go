// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package services

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/sagikazarmark/slog-shim"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

type S3API interface {
	CreateBucket(ctx context.Context, params *s3.CreateBucketInput, optFns ...func(*s3.Options)) (*s3.CreateBucketOutput, error)
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// Creates S3 Bucket.
func CreateS3Bucket(ctx context.Context, s3Client S3API, name string) error {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("s3Bucket", name),
	})

	createBucketInput := &s3.CreateBucketInput{
		Bucket: aws.String(name),
	}
	if config.ParsedGeneralConfig.Cloud.AWS.Region != defaultS3Region {
		createBucketInput.CreateBucketConfiguration = &s3Types.CreateBucketConfiguration{
			LocationConstraint: s3Types.BucketLocationConstraint(
				config.ParsedGeneralConfig.Cloud.AWS.Region,
			),
		}
	}
	_, err := s3Client.CreateBucket(ctx, createBucketInput)

	var alreadyOwned *s3Types.BucketAlreadyOwnedByYou
	switch {
	case err == nil:
		if err := s3.NewBucketExistsWaiter(s3Client).
			Wait(ctx, &s3.HeadBucketInput{Bucket: aws.String(name)}, time.Minute); err != nil {
			return fmt.Errorf("waiting for S3 bucket %s to be created: %w", name, err)
		}
		slog.InfoContext(ctx, "Created S3 bucket")

	case errors.As(err, &alreadyOwned):
		slog.WarnContext(ctx, "S3 bucket already exists and is owned by you")

	default:
		return fmt.Errorf("creating S3 bucket %s: %w", name, err)
	}

	return nil
}

// GzippedObject is an S3 object's content, gunzipped and held in memory.
type GzippedObject struct {
	Key     string
	Content []byte
}

// maxGzippedObjectSize caps how much of one object, once gunzipped, is read into memory. A key
// backup is a few kilobytes per key; anything near this size isn't one.
const maxGzippedObjectSize = 16 << 20

// ReadTopLevelGzippedObjects reads every *.gz object at the top level of the bucket into memory,
// gunzipped, sorted by key. Objects inside folders are left alone. Nothing is written to disk.
func ReadTopLevelGzippedObjects(ctx context.Context, s3Client S3API, bucketName string) ([]GzippedObject, error) {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("s3-bucket", bucketName),
	})

	keys, err := listTopLevelGzippedKeys(ctx, s3Client, bucketName)
	if err != nil {
		return nil, err
	}

	objects := make([]GzippedObject, 0, len(keys))
	for _, key := range keys {
		content, err := readGzippedObject(ctx, s3Client, bucketName, key)
		if err != nil {
			return nil, fmt.Errorf("reading S3 object %s: %w", key, err)
		}
		objects = append(objects, GzippedObject{Key: key, Content: content})
	}

	slog.InfoContext(ctx, "Read gzipped objects from S3 bucket", slog.Int("objects", len(objects)))
	return objects, nil
}

func listTopLevelGzippedKeys(ctx context.Context, s3Client S3API, bucketName string) ([]string, error) {
	input := s3.ListObjectsV2Input{
		Bucket: aws.String(bucketName),
		// With a delimiter, objects inside folders come back as common prefixes, not as contents.
		Delimiter: aws.String("/"),
	}

	keys := []string{}
	for {
		output, err := s3Client.ListObjectsV2(ctx, &input)
		if err != nil {
			return nil, fmt.Errorf("listing objects in S3 bucket %s: %w", bucketName, err)
		}

		for _, object := range output.Contents {
			key := aws.ToString(object.Key)
			if strings.Contains(key, "/") || !strings.HasSuffix(key, ".gz") {
				continue
			}
			keys = append(keys, key)
		}

		if !aws.ToBool(output.IsTruncated) {
			break
		}
		input.ContinuationToken = output.NextContinuationToken
	}

	sort.Strings(keys)
	return keys, nil
}

func readGzippedObject(ctx context.Context, s3Client S3API, bucketName, key string) ([]byte, error) {
	output, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("getting S3 object: %w", err)
	}
	defer output.Body.Close()

	gzipReader, err := gzip.NewReader(output.Body)
	if err != nil {
		return nil, fmt.Errorf("creating gzip reader: %w", err)
	}
	defer gzipReader.Close()

	content, err := io.ReadAll(io.LimitReader(gzipReader, maxGzippedObjectSize+1))
	if err != nil {
		return nil, fmt.Errorf("gunzipping: %w", err)
	}
	if len(content) > maxGzippedObjectSize {
		return nil, fmt.Errorf("larger than %d bytes once gunzipped", maxGzippedObjectSize)
	}
	return content, nil
}

// defaultS3Region is AWS's first region: a bucket there takes no location constraint, and most S3
// stores other than AWS accept it as their region.
const defaultS3Region = "us-east-1"

// S3Location is a bucket on any S3 store, with keys that read it.
type S3Location struct {
	// Endpoint is the store's URL, such as https://s3.example.com. Empty means AWS.
	Endpoint string

	// Region defaults to us-east-1, which most S3 stores other than AWS accept.
	Region string

	AccessKeyID     string
	SecretAccessKey string
}

// NewS3Client returns a client for the location's store. Stores other than AWS get path-style
// addressing, since most don't serve buckets as subdomains.
func NewS3Client(location S3Location) *s3.Client {
	region := location.Region
	if region == "" {
		region = defaultS3Region
	}

	options := s3.Options{
		Region: region,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{
				AccessKeyID:     location.AccessKeyID,
				SecretAccessKey: location.SecretAccessKey,
				Source:          "clusteraid",
			}, nil
		}),
	}
	if location.Endpoint != "" {
		options.BaseEndpoint = aws.String(location.Endpoint)
		options.UsePathStyle = true
	}
	return s3.New(options)
}
