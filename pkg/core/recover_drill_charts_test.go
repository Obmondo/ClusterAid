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
)

// With the drill's values the real chart must restore each database from the drill's ObjectStore, and
// render nothing that writes a backup.
func TestKubeAidDrillDatabases(t *testing.T) {
	kubeAidDir := os.Getenv(envKubeAidDir)
	if kubeAidDir == "" {
		t.Skip(envKubeAidDir + " isn't set : run make check-kubeaid-charts")
	}
	live := useDrillConfig(t)
	plan := testDrillPlan(t, live)

	liveDir := t.TempDir()
	values := chartTestValues(t)
	for _, name := range []string{"argocd-apps/values-keycloakx.yaml", "argocd-apps/values-netbird.yaml"} {
		createFileFromTemplate(t.Context(), filepath.Join(liveDir, name), name+".tmpl", values)
	}
	databases, err := drillDatabases(plan, live, kubeAidDir, liveDir)
	require.NoError(t, err)
	require.Len(t, databases, 2)

	for _, database := range databases {
		instance := database.restore.Instance
		t.Run(instance, func(t *testing.T) {
			objects := renderKubeAidChart(t, "kubeaid-addons", database.values)
			for name, object := range objects {
				kind, _, _ := strings.Cut(name, "/")
				assert.NotContains(t, []string{"ScheduledBackup", "Backup", "ObjectStore", "CronJob", "Job", "PodMonitor", "Ingress"}, kind, name)
				assert.NotContains(t, asText(t, object), "example.com", name)
				assert.NotContains(t, asText(t, object), testBackupsBucket, name)
			}

			cluster := objects["Cluster/"+instance+"-pgsql"]
			require.NotNil(t, cluster, "the wait looks for this name")
			spec := subMap(t, cluster, "spec")
			assert.NotContains(t, spec, "plugins", "the plugin archives the WAL when it's listed here")
			assert.NotContains(t, spec, "backup")
			assert.EqualValues(t, 1, spec["instances"])
			assert.Contains(t, subMap(t, spec, "bootstrap"), "recovery")

			external, _ := spec["externalClusters"].([]any)
			require.Len(t, external, 1)
			source, _ := external[0].(map[string]any)
			parameters := subMap(t, subMap(t, source, "plugin"), "parameters")
			assert.Equal(t, instance+"-pgsql-backups", parameters["barmanObjectName"])
			assert.Contains(t, parameters["serverName"], "revision-")
		})
	}
}
