// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

func TestMissingValuesFiles(t *testing.T) {
	clusterDir := t.TempDir()
	databases := []backedUpDatabase{testKeycloak, testNetBird}
	assert.Equal(t, databases, missingValuesFiles(clusterDir, databases))

	require.NoError(t, os.MkdirAll(filepath.Join(clusterDir, "argocd-apps"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(clusterDir, appValuesFile(testKeycloak)), nil, 0o600))
	assert.Equal(t, []backedUpDatabase{testNetBird}, missingValuesFiles(clusterDir, databases))
}

// The recovery settings go into the values files, so without one there's no point in asking anything.
func TestRecoverStopsWithoutValuesFiles(t *testing.T) {
	allMissing := func(databases []backedUpDatabase) []backedUpDatabase { return databases }

	t.Run("rebuild", func(t *testing.T) {
		messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		stdinIsTerminal = func() bool { return true }
		askDatabaseRestore = func(databaseInventory, int, int) (databaseRestore, error) {
			t.Error("asked about a database")
			return databaseRestore{}, nil
		}
		missingValuesFilesFn = allMissing

		report := runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
		})
		t.Log("\n" + report)
		assert.Contains(t, report, "kubeaid-config has no values files for keycloak and netbird, so recover can't restore them. Nothing was changed.")
		assert.Contains(t, report, "values-keycloakx.yaml")
		assert.Empty(t, *commits)
		assert.Empty(t, *bootstraps)
	})

	t.Run("databases only", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		w.pick(t, testKeycloak.instance)
		missingValuesFilesFn = allMissing
		report := w.run(t, RecoverClusterArgs{})
		assert.Contains(t, report, "no values file for keycloak, so")
		assert.Empty(t, w.events)
	})
}
