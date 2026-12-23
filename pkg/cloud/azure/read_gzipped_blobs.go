// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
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

// GzippedBlob is a blob's content, gunzipped and held in memory.
type GzippedBlob struct {
	Name    string
	Content []byte
}

// maxGzippedBlobSize caps how much of one blob, once gunzipped, is read into memory. A key
// backup is a few kilobytes per key; anything near this size isn't one.
const maxGzippedBlobSize = 16 << 20

// ReadTopLevelGzippedBlobs reads every *.gz blob at the top level of the container into memory,
// gunzipped, sorted by name. Blobs inside folders are left alone. Nothing is written to disk.
func ReadTopLevelGzippedBlobs(ctx context.Context, blobClient *azblob.Client, containerName string) ([]GzippedBlob, error) {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("blob-container-name", containerName),
	})

	names, err := listBlobNamesFn(ctx, blobClient, containerName)
	if err != nil {
		return nil, fmt.Errorf("listing blobs: %w", err)
	}

	return readGzippedBlobs(ctx, blobClient, containerName, names)
}

func readGzippedBlobs(ctx context.Context, downloader blobDownloader, containerName string, names []string) ([]GzippedBlob, error) {
	topLevel := []string{}
	for _, name := range names {
		if strings.Contains(name, "/") || !strings.HasSuffix(name, constants.GzippedFilenameSuffix) {
			continue
		}
		topLevel = append(topLevel, name)
	}
	sort.Strings(topLevel)

	blobs := make([]GzippedBlob, 0, len(topLevel))
	for _, name := range topLevel {
		content, err := readGzippedBlob(ctx, downloader, containerName, name)
		if err != nil {
			return nil, fmt.Errorf("reading blob %s: %w", name, err)
		}
		blobs = append(blobs, GzippedBlob{Name: name, Content: content})
	}

	slog.InfoContext(ctx, "Read gzipped blobs from container", slog.Int("blobs", len(blobs)))
	return blobs, nil
}

func readGzippedBlob(ctx context.Context, downloader blobDownloader, containerName, name string) ([]byte, error) {
	response, err := downloader.DownloadStream(ctx, containerName, name, nil)
	if err != nil {
		return nil, fmt.Errorf("downloading blob content: %w", err)
	}
	defer response.Body.Close()

	gzipReader, err := gzip.NewReader(response.Body)
	if err != nil {
		return nil, fmt.Errorf("creating gzip reader: %w", err)
	}
	defer gzipReader.Close()

	content, err := io.ReadAll(io.LimitReader(gzipReader, maxGzippedBlobSize+1))
	if err != nil {
		return nil, fmt.Errorf("gunzipping: %w", err)
	}
	if len(content) > maxGzippedBlobSize {
		return nil, fmt.Errorf("larger than %d bytes once gunzipped", maxGzippedBlobSize)
	}
	return content, nil
}
