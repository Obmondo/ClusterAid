// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// reportedRun is a rebuild that restored both databases, on a VPN cluster with its own Keycloak.
func reportedRun(t *testing.T) (recoveryScope, *databaseRestores) {
	t.Helper()
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	cluster := &config.ParsedGeneralConfig.Cluster
	cluster.Keycloak.DNS, cluster.Keycloak.Realm = "keycloak.acme.com", "demo"
	cluster.NetBird = &config.NetBirdConfig{DNS: "netbird.acme.com"}

	latest := time.Date(2026, 12, 26, 11, 46, 0, 0, time.UTC)
	restore := func(database backedUpDatabase) databaseRestore {
		return databaseRestore{Instance: database.instance, Restore: restoreLatest, database: database, latest: latest}
	}
	return recoveryScope{
		secrets: secretsCheck{total: 4},
		unrestored: []unrestoredDatabase{
			{name: "shop-orders", engine: "MariaDB", backedUp: true}, {name: "logs", engine: "MongoDB"},
		},
	}, &databaseRestores{plan: recoveryPlan{Databases: []databaseRestore{restore(testKeycloak), restore(testNetBird)}}}
}

func leaveKeycloak(run *databaseRestores) {
	run.left = []databaseRestore{run.plan.Databases[0]}
	run.leftWhy = []string{shortWhy(restoreProblem{testKeycloak, errors.New("after 12m 4s, its restore failed: 403 Forbidden")})}
}

// rendered is the report as the narrowest terminal shows its box.
func rendered(t *testing.T, report recoveryReport) string {
	t.Helper()
	got := report.render(64)
	t.Log("\n" + got)
	return got
}

func TestRebuildReport(t *testing.T) {
	t.Run("everything is back", func(t *testing.T) {
		scope, run := reportedRun(t)
		got := rendered(t, rebuildReport(scope, run, 72*time.Minute+5*time.Second, "s3cret"))
		for _, want := range []string{
			"✓ demo-cluster is back, in 1h 12m ", "✓ 4 of 4 open", "keycloak     ✓ back to 26 Dec 11:46 UTC",
			"Not restored", "MariaDB: recover can't restore it yet", "MongoDB: it has no backup of its own",
			"no backup, so they started empty", "Sign in to https://netbird.acme.com/ with your usual user.",
			"netbird up --management-url https://netbird.acme.com", "backup status",
		} {
			assert.Contains(t, got, want)
		}
		assert.NotContains(t, got, "Create a user", "the users came back")
		assert.NotContains(t, got, "s3cret")
	})

	t.Run("something is missing", func(t *testing.T) {
		scope, run := reportedRun(t)
		leaveKeycloak(run)
		scope.secrets.closed = []string{"harbor/harbor-core"}
		got := rendered(t, rebuildReport(scope, run, time.Hour, ""))
		for _, want := range []string{
			"✗ demo-cluster is rebuilt, but not everything is back", "✗ 3 of 4 open, not harbor/harbor-core",
			"✗ not restored: after 12m 4s", "netbird      ✓ back to", "cluster recover --kind restore-in-place", "cluster bootstrap",
			"Seal harbor/harbor-core again",
		} {
			assert.Contains(t, got, want)
		}
		assert.NotContains(t, got, "Sign in to")
	})

	t.Run("Keycloak started empty", func(t *testing.T) {
		scope, run := reportedRun(t)
		run.plan.Databases[0].Restore = restoreEmpty
		got := rendered(t, rebuildReport(scope, run, time.Hour, "s3cret"))
		assert.Contains(t, got, "keycloak     started empty: its data is lost")
		assert.Contains(t, got, "Create a user")
		assert.Contains(t, got, "s3cret")
	})

	t.Run("an empty start that failed", func(t *testing.T) {
		scope, run := reportedRun(t)
		run.plan.Databases[0].Restore = restoreEmpty
		leaveKeycloak(run)
		got := rendered(t, rebuildReport(scope, run, time.Hour, ""))
		assert.Contains(t, got, "keycloak     ✗ not restored")
		assert.NotContains(t, got, "started empty: its data is lost")
	})

	t.Run("a cluster without NetBird", func(t *testing.T) {
		scope, _ := reportedRun(t)
		config.ParsedGeneralConfig.Cluster.Type = constants.ClusterTypeWorkload
		scope.volumes = true
		got := rendered(t, rebuildReport(scope, &databaseRestores{}, time.Hour, ""))
		assert.Contains(t, got, "Other disks  ✓ from the newest Velero backup")
		assert.Contains(t, got, "MariaDB: only what the Velero backup holds")
		assert.Contains(t, got, "export KUBECONFIG=")
	})
}

func TestInPlaceReport(t *testing.T) {
	t.Run("one database", func(t *testing.T) {
		_, run := reportedRun(t)
		run.plan.Databases = run.plan.Databases[:1]
		got := rendered(t, inPlaceReport(run, nil, 14*time.Minute))
		for _, want := range []string{
			"✓ Restored in 14m ", "keycloak  ✓ back to 26 Dec 11:46 UTC or later", "netbird   left as it was",
			"check that your users are there", "keycloakx as OutOfSync", "backup status",
		} {
			assert.Contains(t, got, want)
		}
	})

	t.Run("a database that was left, and a backup that didn't start", func(t *testing.T) {
		_, run := reportedRun(t)
		leaveKeycloak(run)
		got := rendered(t, inPlaceReport(run, map[string]error{"netbird": errors.New("no Backup kind")}, time.Minute))
		assert.Contains(t, got, "✗ Not every database is back")
		assert.Contains(t, got, "Take a new backup of netbird yourself")
		assert.NotContains(t, got, "check that your users are there")
	})

	t.Run("a point in time", func(t *testing.T) {
		_, run := reportedRun(t)
		point := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
		run.plan.Databases[0].Restore, run.plan.Databases[0].TargetTime = restoreAtTime, &point
		run.plan.Databases[1].beforeGap = true
		got := rendered(t, inPlaceReport(run, nil, time.Minute))
		assert.Contains(t, got, "✓ back to 23 Dec 09:00 UTC ")
		assert.Contains(t, got, "11:46 UTC, where the gap starts")
	})
}

// The saved copy may be shared, so the password stays on screen.
func TestSavedReportHasNoPassword(t *testing.T) {
	scope, run := reportedRun(t)
	run.plan.Databases[0].Restore = restoreEmpty
	saved := globals.LogFilePath
	t.Cleanup(func() { globals.LogFilePath = saved })
	globals.LogFilePath = t.TempDir() + "/run.log"

	showReport(context.Background(), "s3cret", func(password string) recoveryReport {
		return rebuildReport(scope, run, time.Hour, password)
	})

	got := savedReport(t)
	assert.Contains(t, got, "demo-cluster is back")
	assert.Contains(t, got, "Read the password with:")
	assert.NotContains(t, got, "s3cret")
	assert.NotContains(t, got, "\x1b", "no colour codes")
}
