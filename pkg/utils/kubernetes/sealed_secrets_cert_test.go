// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bitnami-labs/sealed-secrets/pkg/kubeseal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

// Every test in this package that fails to read the certificate would otherwise wait the full
// two minutes.
func init() {
	sealingCertWait = 200 * time.Millisecond
	sealingCertPollInterval = 5 * time.Millisecond
}

// ctxBoundReader fails like an HTTP response body once the context of the request that opened it
// has ended.
type ctxBoundReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxBoundReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (ctxBoundReader) Close() error { return nil }

// Mutates newKubesealClientConfigFn and openCertFn: sequential only.
func TestReadSealingCert(t *testing.T) {
	origNewKC := newKubesealClientConfigFn
	origOC := openCertFn
	t.Cleanup(func() {
		newKubesealClientConfigFn = origNewKC
		openCertFn = origOC
	})
	newKubesealClientConfigFn = func() clientcmd.ClientConfig { return nil }

	noAgent := errors.New("cannot fetch certificate: error trying to reach service: No agent available")

	t.Run("waits while the proxy can't reach the controller", func(t *testing.T) {
		calls := 0
		openCertFn = func(ctx context.Context, _ kubeseal.ClientConfig, _, _, _ string) (io.ReadCloser, error) {
			calls++
			if calls < 3 {
				return nil, noAgent
			}
			return ctxBoundReader{ctx: ctx, r: strings.NewReader("cert")}, nil
		}

		got, err := readSealingCert(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "cert", string(got))
		assert.Equal(t, 3, calls)
	})

	t.Run("reads the certificate while its request is still open", func(t *testing.T) {
		openCertFn = func(ctx context.Context, _ kubeseal.ClientConfig, _, _, _ string) (io.ReadCloser, error) {
			return ctxBoundReader{ctx: ctx, r: strings.NewReader("cert")}, nil
		}

		got, err := readSealingCert(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "cert", string(got))
	})

	t.Run("gives up with the last error", func(t *testing.T) {
		openCertFn = func(context.Context, kubeseal.ClientConfig, string, string, string) (io.ReadCloser, error) {
			return nil, noAgent
		}

		_, err := readSealingCert(context.Background())
		require.ErrorIs(t, err, noAgent)
	})

	t.Run("stops when the context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		openCertFn = func(context.Context, kubeseal.ClientConfig, string, string, string) (io.ReadCloser, error) {
			calls++
			return nil, noAgent
		}

		_, err := readSealingCert(ctx)
		require.Error(t, err)
		assert.LessOrEqual(t, calls, 1)
	})
}
