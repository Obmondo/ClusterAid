// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

// fakeBlobDownloader implements blobDownloader for unit tests.
type fakeBlobDownloader struct {
	// blobs maps blobName to content bytes to serve.
	blobs map[string][]byte
	// err is returned from DownloadStream when non-nil.
	err error
}

func (f *fakeBlobDownloader) DownloadStream(
	_ context.Context,
	_ string,
	blobName string,
	_ *azblob.DownloadStreamOptions,
) (azblob.DownloadStreamResponse, error) {
	if f.err != nil {
		return azblob.DownloadStreamResponse{}, f.err
	}
	data, ok := f.blobs[blobName]
	if !ok {
		return azblob.DownloadStreamResponse{}, fmt.Errorf("blob %q not found in fake", blobName)
	}
	return azblob.DownloadStreamResponse{
		DownloadResponse: blob.DownloadResponse{
			Body: io.NopCloser(bytes.NewReader(data)),
		},
	}, nil
}

func gzipBytes(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestReadGzippedBlobs(t *testing.T) {
	t.Parallel()

	t.Run("reads top-level .gz blobs only, sorted by name", func(t *testing.T) {
		t.Parallel()
		downloader := &fakeBlobDownloader{blobs: map[string][]byte{
			"20261201.gz": gzipBytes(t, "first"),
			"20261202.gz": gzipBytes(t, "second"),
		}}

		blobs, err := readGzippedBlobs(context.Background(), downloader, "keys",
			[]string{"20261202.gz", "notes.txt", "old/20251201.gz", "20261201.gz"})
		require.NoError(t, err)
		assert.Equal(t, []objectstore.GzippedObject{
			{Name: "20261201.gz", Content: []byte("first")},
			{Name: "20261202.gz", Content: []byte("second")},
		}, blobs)
	})

	t.Run("a blob that isn't gzipped fails, naming it", func(t *testing.T) {
		t.Parallel()
		downloader := &fakeBlobDownloader{blobs: map[string][]byte{"20261201.gz": []byte("plain")}}

		_, err := readGzippedBlobs(context.Background(), downloader, "keys", []string{"20261201.gz"})
		require.ErrorContains(t, err, "20261201.gz")
	})

	t.Run("a download error is returned", func(t *testing.T) {
		t.Parallel()
		downloader := &fakeBlobDownloader{err: fmt.Errorf("storage unavailable")}

		_, err := readGzippedBlobs(context.Background(), downloader, "keys", []string{"20261201.gz"})
		require.ErrorContains(t, err, "storage unavailable")
	})
}

// Mutates listBlobNamesFn — sequential only.
func TestReadTopLevelGzippedBlobs_ListError(t *testing.T) {
	savedListFn := listBlobNamesFn
	t.Cleanup(func() { listBlobNamesFn = savedListFn })
	listBlobNamesFn = func(context.Context, *azblob.Client, string) ([]string, error) {
		return nil, fmt.Errorf("storage unavailable")
	}

	_, err := ReadTopLevelGzippedBlobs(context.Background(), nil, "keys")
	require.ErrorContains(t, err, "listing blobs")
}
