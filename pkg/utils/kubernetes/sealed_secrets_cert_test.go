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

// Mutates newKubesealClientConfigFn and openCertFn: sequential only.
func TestOpenSealingCert(t *testing.T) {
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
		openCertFn = func(context.Context, kubeseal.ClientConfig, string, string, string) (io.ReadCloser, error) {
			calls++
			if calls < 3 {
				return nil, noAgent
			}
			return io.NopCloser(strings.NewReader("cert")), nil
		}

		reader, err := openSealingCert(context.Background())
		require.NoError(t, err)
		defer reader.Close()
		got, err := io.ReadAll(reader)
		require.NoError(t, err)
		assert.Equal(t, "cert", string(got))
		assert.Equal(t, 3, calls)
	})

	t.Run("gives up with the last error", func(t *testing.T) {
		openCertFn = func(context.Context, kubeseal.ClientConfig, string, string, string) (io.ReadCloser, error) {
			return nil, noAgent
		}

		_, err := openSealingCert(context.Background())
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

		_, err := openSealingCert(ctx)
		require.Error(t, err)
		assert.LessOrEqual(t, calls, 1)
	})
}
