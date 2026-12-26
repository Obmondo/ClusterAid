// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

func writeValuesFiles(t *testing.T, files map[string]string) (clusterDir string) {
	t.Helper()
	clusterDir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(clusterDir, "argocd-apps"), 0o750))
	for name, contents := range files {
		require.NoError(t, os.WriteFile(filepath.Join(clusterDir, "argocd-apps", name), []byte(contents), 0o600))
	}
	return clusterDir
}

func TestUnrestoredDatabasesIn(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)

	clusterDir := writeValuesFiles(t, map[string]string{
		"values-keycloakx.yaml": "global:\n  postgresql:\n    enabled: true\n    instanceName: keycloak\n    backups:\n      enabled: true\n",
		"values-crm.yaml":       "global:\n  postgresql:\n    enabled: true\n    instanceName: crm\n    backups:\n      enabled: true\n",
		"values-logs.yaml":      "global:\n  mongodb:\n    enabled: true\n    instanceName: logs\n",
		"values-shop.yaml": "global:\n  mariadb:\n    enabled: false\n    instances:\n" +
			"      - enabled: true\n        instanceName: orders\n        backup:\n          enabled: true\n" +
			"      - enabled: false\n        instanceName: unused\n",
		// Settings of other charts under the same names.
		"values-wiki.yaml":  "global:\n  postgresql:\n    auth:\n      username: wiki\n    instances: 3\n",
		"values-empty.yaml": "",
	})

	found, err := unrestoredDatabasesIn(clusterDir)
	require.NoError(t, err)
	assert.Equal(t, []unrestoredDatabase{
		{name: "crm", engine: "Postgres", backedUp: true},
		{name: "logs", engine: "MongoDB"},
		{name: "orders", engine: "MariaDB", backedUp: true},
	}, found)

	t.Run("Keycloak and NetBird without backups", func(t *testing.T) {
		config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups = nil
		found, err := unrestoredDatabasesIn(writeValuesFiles(t, nil))
		require.NoError(t, err)
		assert.Equal(t, []unrestoredDatabase{{name: "keycloak", engine: "Postgres"}, {name: "netbird", engine: "Postgres"}}, found)
	})

	t.Run("a broken values file is named", func(t *testing.T) {
		_, err := unrestoredDatabasesIn(writeValuesFiles(t, map[string]string{"values-crm.yaml": "global: [\n"}))
		assert.ErrorContains(t, err, "values-crm.yaml")
	})
}

func TestNewServers(t *testing.T) {
	saved := globals.CloudProviderName
	t.Cleanup(func() { globals.CloudProviderName = saved })

	const flat = "  controlPlane:\n    replicas: 3\n  nodeGroups:\n    - minSize: 1\n      maxSize: 1\n"
	const hcloud = "hetzner:\n  controlPlane:\n    hcloud:\n      replicas: 3\n  nodeGroups:\n    hcloud:"
	for _, test := range []struct{ provider, values, want string }{
		{constants.CloudProviderHetzner, hcloud + " []\n", "3 control plane"},
		{
			constants.CloudProviderHetzner, hcloud + "\n      - {minSize: 1, maxSize: 1}\n      - {minSize: 1, maxSize: 1}\n",
			"3 control plane, 2 workers",
		},
		{
			constants.CloudProviderHetzner, hcloud + "\n      - {minSize: 1, maxSize: 2}\n      - {minSize: 2, maxSize: 5}\n",
			"3 control plane, 3 to 7 workers",
		},
		{constants.CloudProviderAWS, "aws:\n" + flat, "3 control plane, 1 worker"},
		{constants.CloudProviderAzure, "azure:\n" + flat, "3 control plane, 1 worker"},
		{constants.CloudProviderHetzner, "hetzner: {}\n", ""},
	} {
		globals.CloudProviderName = test.provider
		assert.Equal(t, test.want, newServers(writeValuesFiles(t, map[string]string{"values-capi-cluster.yaml": test.values})))
	}
	assert.Empty(t, newServers(t.TempDir()), "no file")
}

func TestRecoveryScreens(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	now := mustUTC(t, "2026-12-23T20:41:07Z")
	keys := []kubernetes.SealedSecretsKeyBackup{
		{Name: "a.gz", Taken: mustUTC(t, "2026-12-23T04:05:00Z")},
		{Name: "b.gz", Taken: mustUTC(t, "2026-12-22T04:05:00Z")},
	}
	unrestored := []unrestoredDatabase{{name: "orders", engine: "MariaDB", backedUp: true}, {name: "logs", engine: "MongoDB"}}
	scope := newRecoveryScope(keys, []databaseInventory{restorableInventory(t), databaseWithoutBackup()},
		clusterFolder{servers: "3 control plane, 2 workers", unrestored: unrestored})
	plan := recoveryPlan{Databases: []databaseRestore{defaultRestore(restorableInventory(t)), defaultRestore(databaseWithoutBackup())}}

	overview := strings.Join(scope.overviewLines(0), "\n")
	t.Log("\n" + overview)
	assert.Contains(t, overview, "Old cluster  ✓ no servers running")
	assert.Contains(t, overview, "Servers      new: 3 control plane, 2 workers")
	assert.Contains(t, overview, "sealed-secrets key backup, 23 Dec 04:05 UTC", "the newest backup's date")
	assert.Contains(t, overview, "keycloak     from its backups, up to 23 Dec 10:41 UTC")
	assert.Contains(t, overview, "netbird      ✗ no backup to restore: it starts empty")
	assert.Contains(t, overview, "orders       ✗ MariaDB: recover can't restore it yet")
	assert.Contains(t, overview, "logs         ✗ MongoDB without a backup of its own")
	assert.Contains(t, overview, "Other disks  ✗ no backup: they start empty")

	box := strings.Join(scope.planLines(plan, false, now, 0), "\n")
	t.Log("\n" + box)
	assert.Contains(t, box, "keycloak     changes after 23 Dec 10:41:07 UTC (10 hours ago)")
	assert.Contains(t, box, "netbird      everything: it starts empty")
	assert.Contains(t, box, "orders       everything, until you restore its backup yourself")
	assert.Contains(t, box, "Other disks  everything")
	assert.Contains(t, box, "1. You merge a pull request with the recovery settings")
	assert.Contains(t, box, "6. You merge a pull request with the normal settings again")
	assert.NotContains(t, strings.Join(scope.planLines(plan, true, now, 0), "\n"), "You merge")

	t.Run("Velero, and no databases", func(t *testing.T) {
		scope := recoveryScope{volumes: true}
		box := strings.Join(scope.planLines(recoveryPlan{}, false, now, 0), "\n")
		assert.Contains(t, box, "Other disks  changes after the newest Velero backup")
		assert.Contains(t, box, "1. New servers are created")
		assert.NotContains(t, box, "databases")
		assert.Contains(t, strings.Join(scope.overviewLines(0), "\n"), "Other disks  from the newest Velero backup")
	})
}
