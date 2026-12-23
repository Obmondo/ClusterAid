// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// Bootstrap calls this whenever general.yaml has disasterRecovery, so it must not fail on Hetzner.
func TestSetupDisasterRecovery(t *testing.T) {
	t.Parallel()

	require.NoError(t, (&Hetzner{}).SetupDisasterRecovery(context.Background()))
}
