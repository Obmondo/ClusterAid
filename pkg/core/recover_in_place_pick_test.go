// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// addCRM runs an app's own Postgres in the cluster too, which writes to revision 2.
func (w *inPlaceWorld) addCRM(t *testing.T) {
	t.Helper()
	for _, object := range databaseObjects(testCRM) {
		require.NoError(t, w.client.Create(context.Background(), object))
	}
	readAppDataFn = func(context.Context) (foundData, error) {
		return foundData{databases: []foundDatabase{{testCRM, 2}}}, nil
	}
}

func TestRestoreInPlaceOfAnAppDatabase(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.addCRM(t)
	w.pick(t, "crm")

	assert.Empty(t, w.run(t, RecoverClusterArgs{}))

	assert.Equal(t, []string{
		"confirm", "commit: recovery settings",
		"delete Cluster crm/crm-pgsql", "delete PersistentVolumeClaim crm/crm-pgsql-1",
		"sync crm", "delete Pod crm/app-0", "healthy crm",
		"base backup crm", "commit: back to normal after the recovery",
	}, w.events, "nothing else is touched")
	assert.Equal(t, newUID(testCRM), w.uidOf(t, testCRM))
	assert.Equal(t, oldUID(testKeycloak), w.uidOf(t, testKeycloak))

	restore := w.committed.Databases[0]
	assert.Equal(t, []int{2, 2, 3}, []int{restore.OldRevision, restore.FromRevision, restore.NewRevision})
	assert.Equal(t, testCRM.ValuesFile, restore.App.ValuesFile)
	revisions := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions
	assert.NotContains(t, revisions, "crm", "general.yaml holds only ClusterAid's own")
	assert.Contains(t, savedReport(t), "Open crm and check that its data is there")
}

func TestRestoreInPlaceWithoutClusterAidsDatabases(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.addCRM(t)
	w.pick(t, "crm")
	config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups = nil

	assert.Empty(t, w.run(t, RecoverClusterArgs{}))
	assert.Equal(t, newUID(testCRM), w.uidOf(t, testCRM))
}

func TestRestoreInPlaceOfAnAppOnAnotherRevision(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.addCRM(t)
	w.pick(t, "crm")
	readAppDataFn = func(context.Context) (foundData, error) {
		return foundData{databases: []foundDatabase{{testCRM, 1}}}, nil
	}

	got := w.run(t, RecoverClusterArgs{})
	assert.Contains(t, got, "values-crm.yaml says revision-1. Set global.postgresql.revision to 2 there")
	assertNothingDeleted(t, w)
}

func TestInPlaceChoices(t *testing.T) {
	names := func(choices []inPlaceChoice) []string {
		var names []string
		for _, choice := range choices {
			names = append(names, choice.inventory.instance)
		}
		return names
	}

	t.Run("only what can be restored", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		w.addCRM(t)
		readable := readDatabaseInventoryFn
		readDatabaseInventoryFn = func(ctx context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
			if database.instance == constants.PostgresInstanceNetBird {
				return databaseInventory{backedUpDatabase: database, Revision: revision}, nil
			}
			return readable(ctx, database, revision)
		}
		choices, notListed, err := inPlaceChoices(context.Background(), w.client, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"keycloak", "crm"}, names(choices))
		assert.Equal(t, "netbird (Postgres: no backup)", notListedNames(notListed))
	})

	t.Run("a bucket without keys", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		w.addCRM(t)
		savedAsk := askBucketKeys
		t.Cleanup(func() { askBucketKeys, skippedBuckets = savedAsk, map[backupsBucket]bool{} })
		askBucketKeys = func(string, string) (*config.S3Credentials, error) { return nil, nil }
		readable := readDatabaseInventoryFn
		readDatabaseInventoryFn = func(ctx context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
			if database.App != "" {
				return databaseInventory{}, errors.New("access denied")
			}
			return readable(ctx, database, revision)
		}
		choices, notListed, err := inPlaceChoices(context.Background(), w.client, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"keycloak", "netbird"}, names(choices))
		assert.Equal(t, "crm (Postgres: its backups can't be read)", notListedNames(notListed))
	})

	t.Run("the apps can't be read", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		readAppDataFn = func(context.Context) (foundData, error) { return foundData{}, errors.New("no chart") }
		choices, _, err := inPlaceChoices(context.Background(), w.client, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"keycloak", "netbird"}, names(choices))
	})

	t.Run("an unfinished restore reads the old folder", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		w.addCRM(t)
		readAppDataFn = func(context.Context) (foundData, error) {
			return foundData{databases: []foundDatabase{{testCRM, 4}}}, nil
		}
		choices, _, err := inPlaceChoices(context.Background(), w.client, &recoveryPlan{Databases: []databaseRestore{crmRestore()}})
		require.NoError(t, err)
		require.Equal(t, []string{"keycloak", "netbird", "crm"}, names(choices))
		assert.Equal(t, 3, choices[2].inventory.Revision)
		assert.NotNil(t, choices[2].earlier)

		askWhichDatabases = func(offered []inPlaceChoice, _ []unrestoredDatabase) ([]string, error) {
			assert.Equal(t, []string{"keycloak", "netbird"}, names(offered), "it may be deleted already, so it stays in")
			return nil, nil
		}
		picked, err := pickDatabases(choices, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"crm"}, names(picked))
	})

	t.Run("nothing to restore", func(t *testing.T) {
		_, err := pickDatabases(nil, []unrestoredDatabase{{name: "orders", engine: engineMariaDB, backedUp: true}})
		assert.ErrorContains(t, err, "It found orders (MariaDB: planned)")
		_, err = pickDatabases(nil, nil)
		assert.ErrorContains(t, err, "found no Postgres with backups")
	})
}

func TestWhichDatabasesScreen(t *testing.T) {
	inventory := restorableInventory(t)
	offered := []inPlaceChoice{{inventory: inventory, running: true}}
	inventory.backedUpDatabase = testCRM
	offered = append(offered, inPlaceChoice{inventory: inventory})
	notListed := []unrestoredDatabase{
		{name: "shop-orders", engine: engineMariaDB, backedUp: true}, {name: "chat", engine: engineMongoDB},
	}

	picked := []string{"keycloak"}
	view := func(offered []inPlaceChoice) string {
		form := ui.NewForm(whichDatabasesGroup(offered, notListed, &picked))
		form.Init()
		lines := strings.Split(strings.ReplaceAll(form.View(), "\x1b[0m", ""), "\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " ")
		}
		got := strings.Join(lines, "\n")
		t.Log("\n" + got)
		assertFitsScreen(t, got)
		return got
	}

	got := view(offered)
	assert.Contains(t, got, "Which databases do you want to restore?")
	assert.Contains(t, got, "> [x] keycloak  backups up to 23 Dec 10:41 UTC")
	assert.Contains(t, got, "  [ ] crm       backups up to 23 Dec 10:41 UTC, isn't running")
	assert.Contains(t, got, "Not in this list: shop-orders (MariaDB: planned), chat")

	for i := range 20 {
		inventory.instance = fmt.Sprintf("app-%d", i)
		offered = append(offered, inPlaceChoice{inventory: inventory, running: true})
	}
	assert.NotContains(t, view(offered), "app-19", "a long list scrolls")
}

func TestJoinNames(t *testing.T) {
	assert.Equal(t, "a", joinNames([]string{"a"}))
	assert.Equal(t, "a and b", joinNames([]string{"a", "b"}))
	assert.Equal(t, "a, b and c", joinNames([]string{"a", "b", "c"}))
}

// The keys of an app's bucket aren't saved, so a run that carries on asks for them again.
func TestCarryingOnInPlaceAsksForTheBucketKeyAgain(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.addCRM(t)
	restore := crmRestore()
	restore.ClusterUID = oldUID(testCRM)
	w.unfinished = &recoveryPlan{Cluster: "demo-cluster", Kind: string(recoverKindRestoreInPlace), Databases: []databaseRestore{restore}}
	askChooseAgain = func() (bool, error) { return false, nil }
	savedAsk := askBucketKeys
	t.Cleanup(func() { askBucketKeys, skippedBuckets = savedAsk, map[backupsBucket]bool{} })
	asked := 0
	askBucketKeys = func(string, string) (*config.S3Credentials, error) { asked++; return nil, nil }
	readDatabaseInventoryFn = func(context.Context, backedUpDatabase, int) (databaseInventory, error) {
		return databaseInventory{}, errors.New("access denied")
	}

	assert.Empty(t, w.run(t, RecoverClusterArgs{}))
	assert.Equal(t, 1, asked)
	assert.Equal(t, newUID(testCRM), w.uidOf(t, testCRM), "it goes on without them")
}

// A store that doesn't answer stops the run: other keys can't help, and starting the database empty
// would lose it.
func TestUnreachableBucketStopsTheRun(t *testing.T) {
	savedAsk := askBucketKeys
	t.Cleanup(func() { askBucketKeys, skippedBuckets = savedAsk, map[backupsBucket]bool{} })
	asked := 0
	askBucketKeys = func(string, string) (*config.S3Credentials, error) { asked++; return nil, nil }
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}

	err := readBucketAsking(context.Background(), backupsBucket{name: "acme-backups"}, "crm", true, func() error {
		return fmt.Errorf("listing objects: %w", refused)
	})
	require.ErrorIs(t, err, errBucketUnreachable)
	assert.Contains(t, err.Error(), "can't reach the bucket acme-backups")
	assert.Contains(t, err.Error(), "connection refused")
	assert.Zero(t, asked, "no keys are asked for")
	assert.Contains(t, unreachableNextStep(err), "Check that the S3 store is up")

	err = readBucketAsking(context.Background(), backupsBucket{name: "acme-backups"}, "crm", true, func() error {
		return errors.New("access denied")
	})
	require.Error(t, err)
	assert.NotErrorIs(t, err, errBucketUnreachable)
	assert.Equal(t, 1, asked, "a refusal still asks for keys")
	assert.Empty(t, unreachableNextStep(err))
}

// A rebuild leaves a database without looking at its app's automatic sync.
func TestTurnOffAutomaticSyncNotesItInThePlan(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.turnedOff["crm"] = true
	plan := recoveryPlan{Databases: []databaseRestore{crmRestore()}}
	require.NoError(t, turnOffAutomaticSync(context.Background(), w.client, true, plan))
	assert.Equal(t, []string{"crm"}, automaticSyncApps(plan))
}
