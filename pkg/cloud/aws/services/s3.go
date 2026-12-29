// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/sagikazarmark/slog-shim"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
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
	if config.ParsedGeneralConfig.Cloud.AWS.Region != constants.DefaultS3Region {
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

// ReadTopLevelGzippedObjects reads every *.gz object at the top level of the bucket into memory,
// gunzipped, sorted by key. Objects inside folders are left alone. Nothing is written to disk.
//
// bucketName may end in a folder, as in "keys/sealed-secret": KubeAid's backup job uploads to
// s3://<s3Bucket>/<date>.gz, and many clusters set s3Bucket that way. The objects directly in that
// folder are read then, and named without it.
func ReadTopLevelGzippedObjects(ctx context.Context, s3Client S3API, bucketName string) ([]objectstore.GzippedObject, error) {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("s3-bucket", bucketName),
	})
	bucket, folder := splitBucketFolder(bucketName)

	keys, _, err := listTopLevel(ctx, s3Client, bucket, folder)
	if err != nil {
		return nil, err
	}

	objects := make([]objectstore.GzippedObject, 0, len(keys))
	for _, key := range objectstore.TopLevelGzipped(keys) {
		object, err := readGzippedObject(ctx, s3Client, bucket, folder+key)
		if err != nil {
			return nil, fmt.Errorf("reading S3 object %s: %w", folder+key, err)
		}
		object.Name = key
		objects = append(objects, object)
	}

	slog.InfoContext(ctx, "Read gzipped objects from S3 bucket", slog.Int("objects", len(objects)))
	return objects, nil
}

// TopLevelFolders lists the folders at the top of bucketName (which may itself end in a folder),
// each with a trailing "/".
func TopLevelFolders(ctx context.Context, s3Client S3API, bucketName string) ([]string, error) {
	bucket, folder := splitBucketFolder(bucketName)
	_, folders, err := listTopLevel(ctx, s3Client, bucket, folder)
	return folders, err
}

// splitBucketFolder splits "bucket/some/folder" into the bucket and "some/folder/".
func splitBucketFolder(bucketName string) (bucket, folder string) {
	bucket, folder, _ = strings.Cut(bucketName, "/")
	if folder = strings.Trim(folder, "/"); folder != "" {
		folder += "/"
	}
	return bucket, folder
}

// listTopLevel lists the objects and folders directly in folder, named without it.
func listTopLevel(ctx context.Context, s3Client S3API, bucket, folder string) (keys, folders []string, err error) {
	input := s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		// With a delimiter, objects inside folders come back as common prefixes, not as contents.
		Delimiter: aws.String("/"),
	}
	if folder != "" {
		input.Prefix = aws.String(folder)
	}

	for {
		output, err := s3Client.ListObjectsV2(ctx, &input)
		if err != nil {
			return nil, nil, fmt.Errorf("listing objects in S3 bucket %s: %w", bucket, err)
		}

		for _, object := range output.Contents {
			keys = append(keys, strings.TrimPrefix(aws.ToString(object.Key), folder))
		}
		for _, prefix := range output.CommonPrefixes {
			folders = append(folders, strings.TrimPrefix(aws.ToString(prefix.Prefix), folder))
		}

		if !aws.ToBool(output.IsTruncated) {
			break
		}
		input.ContinuationToken = output.NextContinuationToken
	}
	return keys, folders, nil
}

func readGzippedObject(ctx context.Context, s3Client S3API, bucketName, key string) (objectstore.GzippedObject, error) {
	output, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(key),
	})
	if err != nil {
		return objectstore.GzippedObject{}, fmt.Errorf("getting S3 object: %w", err)
	}
	defer output.Body.Close()

	content, err := objectstore.ReadBackup(key, output.Body)
	if err != nil {
		return objectstore.GzippedObject{}, err
	}
	return objectstore.GzippedObject{Name: key, Content: content, Modified: aws.ToTime(output.LastModified)}, nil
}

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
		region = constants.DefaultS3Region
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
