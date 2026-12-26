// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

type blobDownloader interface {
	DownloadStream(ctx context.Context, containerName string, blobName string, o *azblob.DownloadStreamOptions) (azblob.DownloadStreamResponse, error)
}

var listBlobNamesFn = func(ctx context.Context, blobClient *azblob.Client, containerName string) ([]string, error) {
	pager := blobClient.NewListBlobsFlatPager(containerName, &container.ListBlobsFlatOptions{})

	var names []string
	for pager.More() {
		response, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, blob := range response.Segment.BlobItems {
			names = append(names, *blob.Name)
		}
	}
	return names, nil
}

// ReadTopLevelGzippedBlobs reads every *.gz blob at the top level of the container into memory,
// gunzipped, sorted by name. Blobs inside folders are left alone. Nothing is written to disk.
func ReadTopLevelGzippedBlobs(ctx context.Context, blobClient *azblob.Client, containerName string) ([]objectstore.GzippedObject, error) {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("blob-container-name", containerName),
	})

	names, err := listBlobNamesFn(ctx, blobClient, containerName)
	if err != nil {
		return nil, fmt.Errorf("listing blobs: %w", err)
	}

	return readGzippedBlobs(ctx, blobClient, containerName, names)
}

func readGzippedBlobs(ctx context.Context, downloader blobDownloader, containerName string, names []string) ([]objectstore.GzippedObject, error) {
	topLevel := objectstore.TopLevelGzipped(names)

	blobs := make([]objectstore.GzippedObject, 0, len(topLevel))
	for _, name := range topLevel {
		blob, err := readGzippedBlob(ctx, downloader, containerName, name)
		if err != nil {
			return nil, fmt.Errorf("reading blob %s: %w", name, err)
		}
		blobs = append(blobs, blob)
	}

	slog.InfoContext(ctx, "Read gzipped blobs from container", slog.Int("blobs", len(blobs)))
	return blobs, nil
}

func readGzippedBlob(ctx context.Context, downloader blobDownloader, containerName, name string) (objectstore.GzippedObject, error) {
	response, err := downloader.DownloadStream(ctx, containerName, name, nil)
	if err != nil {
		return objectstore.GzippedObject{}, fmt.Errorf("downloading blob content: %w", err)
	}
	defer response.Body.Close()

	content, err := objectstore.Gunzip(response.Body)
	if err != nil {
		return objectstore.GzippedObject{}, err
	}
	object := objectstore.GzippedObject{Name: name, Content: content}
	if response.LastModified != nil {
		object.Modified = *response.LastModified
	}
	return object, nil
}
