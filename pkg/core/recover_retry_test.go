// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchV1 "k8s.io/api/batch/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// answer gives these choices in turn. Each fix runs before its choice, as the operator's repair.
func (w *inPlaceWorld) answer(t *testing.T, fix func(), choices ...failedRestoreChoice) {
	t.Helper()
	askAfterFailedRestore = func(restore databaseRestore, _, _ bool) (failedRestoreChoice, error) {
		require.NotEmpty(t, choices, "asked once too often")
		choice := choices[0]
		choices = choices[1:]
		w.record("ask %s", restore.Instance)
		if fix != nil {
			fix()
		}
		return choice, nil
	}
}

func brokenKeycloak(t *testing.T) *inPlaceWorld {
	t.Helper()
	w := setUpInPlaceTest(t)
	w.pick(t, constants.PostgresInstanceKeycloak, constants.PostgresInstanceNetBird)
	w.brokenRestore = constants.PostgresInstanceKeycloak
	return w
}

func TestFailedRestoreTriedAgain(t *testing.T) {
	t.Run("the failed copy wrote nothing", func(t *testing.T) {
		w := brokenKeycloak(t)
		w.answer(t, func() { w.brokenRestore = "" }, tryAgain)

		assert.Empty(t, w.run(t, RecoverClusterArgs{}))

		assert.NotContains(t, w.events, "commit: recovery settings of keycloak", "the same settings do")
		assert.Equal(t, 3, w.committed.Databases[0].NewRevision)
		assert.Equal(t, newUID(testNetBird), w.uidOf(t, testNetBird), "the other database is restored too")
		assert.Contains(t, w.events, "commit: back to normal after the recovery")
	})

	t.Run("the failed copy wrote to the new backup folder", func(t *testing.T) {
		w := brokenKeycloak(t)
		w.answer(t, func() { w.brokenRestore = ""; w.usedFolders["keycloak-3"] = true }, tryAgain)

		assert.Empty(t, w.run(t, RecoverClusterArgs{}))

		assert.Contains(t, w.events, "commit: recovery settings of keycloak")
		restore := w.committed.Databases[0]
		assert.Equal(t, []int{2, 2, 4}, []int{restore.OldRevision, restore.FromRevision, restore.NewRevision})
		cluster, err := getDatabaseCluster(context.Background(), w.client, testKeycloak)
		require.NoError(t, err)
		require.NoError(t, checkRestoreSettings(cluster, restore))
	})

	t.Run("it came back meanwhile", func(t *testing.T) {
		w := brokenKeycloak(t)
		w.answer(t, func() {
			cluster, err := getDatabaseCluster(context.Background(), w.client, testKeycloak)
			require.NoError(t, err)
			cluster.Object["status"] = databaseCluster(testKeycloak, "", 3, 2, "").Object["status"]
			require.NoError(t, w.client.Update(context.Background(), cluster))
			w.events = nil
		}, tryAgain)

		assert.Empty(t, w.run(t, RecoverClusterArgs{}))
		assert.NotContains(t, w.events, "delete Cluster keycloakx/keycloak-pgsql", "a restored database isn't deleted")
	})
}

func TestFailedRestoreToAnotherPoint(t *testing.T) {
	point := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	for name, test := range map[string]struct {
		choice failedRestoreChoice
		check  func(t *testing.T, restore databaseRestore)
	}{
		"another point": {anotherPoint, func(t *testing.T, restore databaseRestore) {
			t.Helper()
			assert.Equal(t, 2, restore.FromRevision, "the backups are still in the old folder")
			assert.Equal(t, point, *restore.TargetTime)
		}},
		"empty": {startEmpty, func(t *testing.T, restore databaseRestore) {
			t.Helper()
			assert.Equal(t, restoreEmpty, restore.Restore)
			assert.Zero(t, restore.FromRevision)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := brokenKeycloak(t)
			w.answer(t, func() { w.brokenRestore = "" }, test.choice)
			askAnotherPoint = func(inventory databaseInventory) (databaseRestore, error) {
				assert.Equal(t, 2, inventory.Revision)
				restore := newDatabaseRestore(inventory, restoreLatest)
				restore.Restore, restore.TargetTime = restoreAtTime, &point
				return restore, nil
			}

			assert.Empty(t, w.run(t, RecoverClusterArgs{}))

			restore := w.committed.Databases[0]
			assert.Equal(t, []int{2, 4}, []int{restore.OldRevision, restore.NewRevision})
			test.check(t, restore)
			assert.Equal(t, newUID(testNetBird), w.uidOf(t, testNetBird))
		})
	}
}

func TestFailedRestoreLeft(t *testing.T) {
	for _, yes := range []bool{false, true} {
		t.Run(map[bool]string{false: "chosen", true: "with --yes"}[yes], func(t *testing.T) {
			w := setUpInPlaceTest(t)
			plan := unfinishedKeycloak()
			plan.Databases = append(plan.Databases, databaseRestore{
				Instance: constants.PostgresInstanceNetBird, Restore: restoreLatest, OldRevision: 2, FromRevision: 2, NewRevision: 3,
				ClusterUID: oldUID(testNetBird), database: testNetBird,
			})
			w.unfinished, w.brokenRestore = plan, constants.PostgresInstanceKeycloak
			askChooseAgain = func() (bool, error) { return false, nil }
			if !yes {
				w.answer(t, nil, leaveForNow)
			}

			assert.Contains(t, w.run(t, RecoverClusterArgs{Yes: yes}), "Not every database is back: keycloak.")

			report := savedReport(t)
			t.Log("\n" + report)
			assert.Contains(t, report, "✗ Not every database is back")
			assert.Contains(t, report, "✗ not restored: ")
			assert.Contains(t, report, "--kind restore-in-place")
			assert.Equal(t, newUID(testNetBird), w.uidOf(t, testNetBird), "the other database carries on")
			assert.NotContains(t, w.events, "base backup keycloak")
			assert.Contains(t, w.events, "base backup netbird")
			assert.Contains(t, w.events, "commit: back to normal after the recovery")
		})
	}
}

// Leaving a database has to work when the bucket is out of reach: that may be why it failed.
func TestFailedRestoreLeftWithoutTheBucket(t *testing.T) {
	w := brokenKeycloak(t)
	w.answer(t, func() {
		readDatabaseInventoryFn = func(context.Context, backedUpDatabase, int) (databaseInventory, error) {
			return databaseInventory{}, errors.New("access denied")
		}
		backupFolderEmptyFn = func(context.Context, backedUpDatabase, int) (bool, error) { return false, errors.New("access denied") }
	}, tryAgain, anotherPoint, leaveForNow)

	assert.Contains(t, w.run(t, RecoverClusterArgs{}), "Not every database is back")
	assert.Equal(t, newUID(testNetBird), w.uidOf(t, testNetBird))
}

func TestFailedRestoreWaitsForAutomaticSyncToBeOff(t *testing.T) {
	w := brokenKeycloak(t)
	w.answer(t, func() { w.automatic[constants.ArgoCDAppKeycloakx] = true }, tryAgain, stopHere)

	report := w.run(t, RecoverClusterArgs{})

	assert.Contains(t, report, "Turn off the app's automatic sync in ArgoCD first")
	assert.Equal(t, newUID(testKeycloak), w.uidOf(t, testKeycloak), "nothing was deleted")
}

// The last commit keeps a left database's settings and plan, which a later run carries on with.
func TestFinishKeepsWhatWasLeft(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	savedEmpty := backupFolderEmptyFn
	t.Cleanup(func() { backupFolderEmptyFn = savedEmpty })
	backupFolderEmptyFn = func(context.Context, backedUpDatabase, int) (bool, error) { return true, nil }
	_, clusterDir, workTree := initClusterFolder(t)

	plan := *unfinishedKeycloak()
	plan.Kind = string(recoverKindDisasterRecovery)
	plan.Databases[0].ClusterUID = ""
	plan.Databases = append(plan.Databases, databaseRestore{
		Instance: constants.PostgresInstanceNetBird, Restore: restoreLatest, OldRevision: 2, FromRevision: 2, NewRevision: 3, database: testNetBird,
	})
	require.NoError(t, recoverySettings(plan)(context.Background(), clusterDir, "k8s/demo-cluster", workTree))

	run := &databaseRestores{plan: plan}
	run.leave(context.Background(), 0, newUID(testKeycloak), errors.New("access denied"))
	require.NoError(t, run.finish()(context.Background(), clusterDir, "k8s/demo-cluster", workTree))

	postgresql := func(app string) map[string]any {
		return subMap(t, subMap(t, readYAML(t, filepath.Join(clusterDir, "argocd-apps", app)), "global"), "postgresql")
	}
	assert.Contains(t, postgresql("values-keycloakx.yaml"), "recover")
	assert.NotContains(t, postgresql("values-netbird.yaml"), "recover")

	left := readYAML(t, filepath.Join(clusterDir, recoveryPlanFile))
	assert.Equal(t, string(recoverKindRestoreInPlace), left["kind"])
	databases, ok := left["databases"].([]any)
	require.True(t, ok)
	require.Len(t, databases, 1)
	keycloak, ok := databases[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 4, keycloak["newRevision"])
	assert.Equal(t, string(newUID(testKeycloak)), keycloak["clusterUID"], "the failed copy is what gets replaced")
}

// A rebuild waits for each database, and goes on without the one that was left.
func TestRebuildWaitsForItsDatabases(t *testing.T) {
	rebuilt := func(t *testing.T) (*inPlaceWorld, *databaseRestores) {
		t.Helper()
		w := setUpInPlaceTest(t)
		plan := *unfinishedKeycloak()
		plan.Databases[0].ClusterUID = ""
		w.committed = &plan
		old, err := getDatabaseCluster(context.Background(), w.client, testKeycloak)
		require.NoError(t, err)
		require.NoError(t, w.client.Delete(context.Background(), old))
		return w, &databaseRestores{plan: plan}
	}
	hookRuns := func(t *testing.T, w *inPlaceWorld, run *databaseRestores) (ran bool, waits *databaseWaits) {
		t.Helper()
		waits = &databaseWaits{wait: run.afterAppSync}
		require.NoError(t, syncArgoCDAppFn(context.Background(), constants.ArgoCDAppKeycloakx, nil))
		hook := waits.before(func(context.Context) error { ran = true; return nil }, w.client, constants.PostgresInstanceKeycloak)
		require.NoError(t, hook(context.Background()))
		return ran, waits
	}

	t.Run("restored", func(t *testing.T) {
		w, run := rebuilt(t)
		ran, waits := hookRuns(t, w, run)
		assert.True(t, ran)
		assert.Empty(t, waits.missing)
	})

	t.Run("tried again", func(t *testing.T) {
		w, run := rebuilt(t)
		w.brokenRestore = constants.PostgresInstanceKeycloak
		w.answer(t, func() { w.brokenRestore = "" }, tryAgain)
		w.events = nil

		ran, waits := hookRuns(t, w, run)

		assert.True(t, ran)
		assert.Empty(t, waits.missing)
		assert.Contains(t, w.events, "delete Pod keycloakx/app-0", "the app reads the new login")
	})

	t.Run("left with --yes", func(t *testing.T) {
		w, run := rebuilt(t)
		w.brokenRestore, run.yes = constants.PostgresInstanceKeycloak, true

		ran, waits := hookRuns(t, w, run)

		assert.False(t, ran, "nothing waits for an app without its database")
		assert.Equal(t, []string{constants.PostgresInstanceKeycloak}, waits.missing)
	})

	t.Run("a bootstrap waits for nothing", func(t *testing.T) {
		ran := false
		hook := (&databaseWaits{}).before(func(context.Context) error { ran = true; return nil }, nil, constants.PostgresInstanceKeycloak)
		require.NoError(t, hook(context.Background()))
		assert.True(t, ran)
	})
}

func TestRestoreGaveUp(t *testing.T) {
	saved := lastLoggedErrorFn
	t.Cleanup(func() { lastLoggedErrorFn = saved })
	lastLoggedErrorFn = func(context.Context, string, string) (string, error) { return "403 Forbidden", nil }

	job := func(owner types.UID, condition batchV1.JobConditionType) client.Client {
		return fake.NewClientBuilder().WithObjects(&batchV1.Job{
			ObjectMeta: metaV1.ObjectMeta{
				Namespace: testKeycloak.namespace, Name: "keycloak-pgsql-1-full-recovery",
				Labels:          map[string]string{cnpgClusterLabel: testKeycloak.clusterName()},
				OwnerReferences: []metaV1.OwnerReference{{UID: owner, Kind: "Cluster", Name: testKeycloak.clusterName(), APIVersion: "postgresql.cnpg.io/v1"}},
			},
			Status: batchV1.JobStatus{Conditions: []batchV1.JobCondition{{Type: condition, Status: "True"}}},
		}).Build()
	}
	gaveUp := func(clusterClient client.Client) error {
		return restoreGaveUp(context.Background(), clusterClient, testKeycloak, "this-one")
	}

	err := gaveUp(job("this-one", batchV1.JobFailed))
	require.ErrorIs(t, err, errRestoreGaveUp)
	assert.Contains(t, err.Error(), "403 Forbidden")
	require.NoError(t, gaveUp(job("this-one", batchV1.JobComplete)))
	require.NoError(t, gaveUp(job("an-older-one", batchV1.JobFailed)), "the job of a database that's gone")
}

func TestFailedRestoreQuestion(t *testing.T) {
	restore := unfinishedKeycloak().Databases[0]
	for name, test := range map[string]struct {
		mayBeSlow bool
		first     string
	}{
		"failed":   {false, "> Try again "},
		"too slow": {true, "> Keep waiting "},
	} {
		t.Run(name, func(t *testing.T) {
			var choice failedRestoreChoice
			got := focusedView(failedRestoreQuestion(restore, test.mayBeSlow, false, &choice))
			t.Log("\n" + got)
			assertFitsScreen(t, got)
			assert.Contains(t, got, "What now for keycloak?")
			assert.Contains(t, got, test.first)
			for _, option := range []string{"Try again", "Pick another point…", "Start empty", "Leave it for now", "Stop here"} {
				assert.Contains(t, got, option)
			}
		})
	}
}

// CNPG 1.31 restores in the instance pod, with no Job to fail. When it gives up, its phase says so,
// and Postgres's own FATAL line says why.
func TestUnrecoverableRestoreIsNoticed(t *testing.T) {
	saved, savedTimeout := lastLoggedErrorFn, databaseRestoreTimeout
	t.Cleanup(func() { lastLoggedErrorFn, databaseRestoreTimeout = saved, savedTimeout })
	lastLoggedErrorFn = func(context.Context, string, string) (string, error) {
		return "Postgres: " + pastBackupsEnd, nil
	}
	databaseRestoreTimeout = time.Hour

	cluster := databaseCluster(testCRM, "new", 4, 3, "")
	require.NoError(t, unstructured.SetNestedMap(cluster.Object, map[string]any{
		"phase": cnpgPhaseUnrecoverable, "phaseReason": "Instance bootstrap failed for the following Pods: crm-pgsql-1.",
	}, "status"))
	clusterClient := fake.NewClientBuilder().WithObjects(cluster).Build()

	started := time.Now()
	err := waitForRestoredDatabase(context.Background(), clusterClient, crmRestore())
	require.ErrorIs(t, err, errRestoreGaveUp)
	assert.Less(t, time.Since(started), time.Minute, "it doesn't wait for the timeout")
	assert.Contains(t, err.Error(), "Postgres: recovery ended before configured recovery target was reached")
	assert.Contains(t, err.Error(), "Latest restores everything they hold")
	assert.NotContains(t, err.Error(), "logs say why", "the reason came from the logs")

	require.NoError(t, unrecoverable(context.Background(), testCRM, "Setting up primary"))

	// Without a reason in the logs, the report says where to look.
	lastLoggedErrorFn = func(context.Context, string, string) (string, error) { return "", nil }
	err = waitForRestoredDatabase(context.Background(), clusterClient, crmRestore())
	require.ErrorIs(t, err, errRestoreGaveUp)
	assert.Contains(t, err.Error(), `CNPG says "`+cnpgPhaseUnrecoverable)
	assert.Contains(t, err.Error(), "Its pods' logs say why: kubectl logs -n")
}
