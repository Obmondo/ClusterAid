// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	argoCDV1Aplha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/charmbracelet/huh"
	goGit "github.com/go-git/go-git/v5"
	gitObject "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

var (
	testKeycloak = backedUpDatabase{instance: constants.PostgresInstanceKeycloak, namespace: constants.NamespaceKeycloak}
	testNetBird  = backedUpDatabase{instance: constants.PostgresInstanceNetBird, namespace: constants.NamespaceNetBird}
)

func oldUID(database backedUpDatabase) types.UID { return types.UID("old-" + database.instance) }
func newUID(database backedUpDatabase) types.UID { return types.UID("new-" + database.instance) }

// databaseCluster is a healthy CNPG Cluster as the chart renders it. fromRevision 0 starts it empty.
func databaseCluster(database backedUpDatabase, uid types.UID, revision, fromRevision int, targetTime string) *unstructured.Unstructured {
	bootstrap := map[string]any{"initdb": map[string]any{"database": database.instance}}
	spec := map[string]any{
		"instances": int64(1),
		"plugins": []any{map[string]any{
			"name":       barmanCloudPlugin,
			"parameters": map[string]any{"serverName": fmt.Sprintf("revision-%d", revision)},
		}},
	}
	if fromRevision > 0 {
		recovery := map[string]any{"source": database.clusterName()}
		if targetTime != "" {
			recovery["recoveryTarget"] = map[string]any{"targetTime": targetTime}
		}
		bootstrap = map[string]any{"recovery": recovery}
		spec["externalClusters"] = []any{map[string]any{
			"name":   database.clusterName(),
			"plugin": map[string]any{"parameters": map[string]any{"serverName": fmt.Sprintf("revision-%d", fromRevision)}},
		}}
	}
	spec["bootstrap"] = bootstrap

	cluster := &unstructured.Unstructured{Object: map[string]any{
		"spec": spec,
		"status": map[string]any{
			"phase": "Cluster in healthy state", "readyInstances": int64(1),
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}}
	cluster.SetGroupVersionKind(cnpgClusterGVK)
	cluster.SetNamespace(database.namespace)
	cluster.SetName(database.clusterName())
	cluster.SetUID(uid)
	return cluster
}

func clusterFor(restore databaseRestore, uid types.UID) *unstructured.Unstructured {
	target := ""
	if restore.TargetTime != nil {
		target = restore.TargetTime.UTC().Format(time.RFC3339)
	}
	return databaseCluster(restore.database, uid, restore.NewRevision, restore.FromRevision, target)
}

// inPlaceWorld is a running cluster with both databases, their volumes and the Apps' pods, and a
// kubeaid-config whose commits it records with everything else that happens, in order.
type inPlaceWorld struct {
	client   client.Client
	messages *[]string
	events   []string

	// committed is the plan in kubeaid-config, which ArgoCD renders the databases from.
	committed *recoveryPlan
	// automatic holds the Apps ArgoCD syncs on its own.
	automatic map[string]bool
	// turnedOff holds the Apps marked as having had their automatic sync turned off by recover.
	turnedOff map[string]bool
	// brokenRestore is a database whose recovery never finishes.
	brokenRestore string
	unfinished    *recoveryPlan
	usedFolders   map[string]bool
}

func (w *inPlaceWorld) record(format string, args ...any) {
	w.events = append(w.events, fmt.Sprintf(format, args...))
}

func (w *inPlaceWorld) restoreOf(app string) *databaseRestore {
	if w.committed == nil {
		return nil
	}
	for i := range w.committed.Databases {
		if databaseApp(w.committed.Databases[i].database) == app {
			return &w.committed.Databases[i]
		}
	}
	return nil
}

func databaseObjects(database backedUpDatabase) []client.Object {
	inCluster := map[string]string{cnpgClusterLabel: database.clusterName()}
	return []client.Object{
		databaseCluster(database, oldUID(database), 2, 0, ""),
		&coreV1.PersistentVolumeClaim{ObjectMeta: metaV1.ObjectMeta{
			Namespace: database.namespace, Name: database.clusterName() + "-1", Labels: inCluster,
		}},
		&coreV1.Secret{ObjectMeta: metaV1.ObjectMeta{
			Namespace: database.namespace, Name: database.clusterName() + "-app",
			OwnerReferences: []metaV1.OwnerReference{{UID: oldUID(database), Kind: "Cluster", Name: database.clusterName(), APIVersion: "postgresql.cnpg.io/v1"}},
		}},
		appPod(database, "app-0", database.credentialsSecret()),
		appPod(database, "other-0", "something-else"),
	}
}

func appPod(database backedUpDatabase, name, secret string) *coreV1.Pod {
	return &coreV1.Pod{
		ObjectMeta: metaV1.ObjectMeta{Namespace: database.namespace, Name: name, UID: types.UID(database.instance + name)},
		Spec: coreV1.PodSpec{Containers: []coreV1.Container{{Env: []coreV1.EnvVar{{
			ValueFrom: &coreV1.EnvVarSource{SecretKeyRef: &coreV1.SecretKeySelector{
				LocalObjectReference: coreV1.LocalObjectReference{Name: secret},
			}},
		}}}}},
	}
}

// setUpInPlaceTest stubs everything a restore in place reaches. The operator restores Keycloak to
// its latest point, leaves NetBird, and confirms. Mutates package state — sequential only.
func setUpInPlaceTest(t *testing.T) *inPlaceWorld {
	t.Helper()
	t.Setenv("SSH_AUTH_SOCK", "")
	messages, _, _ := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions = map[string]int{"keycloak": 2, "netbird": 2}
	w := &inPlaceWorld{messages: messages, automatic: map[string]bool{}, turnedOff: map[string]bool{}, usedFolders: map[string]bool{}}

	savedConnect, savedUnfinished, savedInventory := connectToRunningClusterFn, readUnfinishedPlanFn, readDatabaseInventoryFn
	savedEmpty, savedBackup, savedTarget := backupFolderEmptyFn, createBaseBackupFn, argoCDAppTargetFn
	savedSync, savedHealthy, savedDSN := syncArgoCDAppFn, waitForAppHealthyFn, patchNetBirdDSNFn
	savedReconcile, savedAutomatic, savedAnnotation := reconcileKeycloakFn, appSyncsAutomaticallyFn, appHasAnnotationFn
	savedPick, savedAgain, savedConfirm := askInPlaceRestore, askChooseAgain, askInPlaceConfirm
	savedPoll, savedSeen, savedDelete := restorePollInterval, gitChangeSeenTimeout, databaseDeleteTimeout
	savedRestore, savedRestart := databaseRestoreTimeout, appRestartTimeout
	savedWhich, savedData := askWhichDatabases, readAppDataFn
	savedFailed, savedPoint, savedLogs := askAfterFailedRestore, askAnotherPoint, lastLoggedErrorFn
	t.Cleanup(func() {
		connectToRunningClusterFn, readUnfinishedPlanFn, readDatabaseInventoryFn = savedConnect, savedUnfinished, savedInventory
		backupFolderEmptyFn, createBaseBackupFn, argoCDAppTargetFn = savedEmpty, savedBackup, savedTarget
		syncArgoCDAppFn, waitForAppHealthyFn, patchNetBirdDSNFn = savedSync, savedHealthy, savedDSN
		reconcileKeycloakFn, appSyncsAutomaticallyFn, appHasAnnotationFn = savedReconcile, savedAutomatic, savedAnnotation
		askInPlaceRestore, askChooseAgain, askInPlaceConfirm = savedPick, savedAgain, savedConfirm
		restorePollInterval, gitChangeSeenTimeout, databaseDeleteTimeout = savedPoll, savedSeen, savedDelete
		databaseRestoreTimeout, appRestartTimeout = savedRestore, savedRestart
		askAfterFailedRestore, askAnotherPoint, lastLoggedErrorFn = savedFailed, savedPoint, savedLogs
		askWhichDatabases, readAppDataFn = savedWhich, savedData
	})
	askAfterFailedRestore = func(databaseRestore, bool, bool) (failedRestoreChoice, error) {
		t.Fatal("asked about a failed restore")
		return "", nil
	}
	readAppDataFn = func(context.Context) (foundData, error) { return foundData{}, nil }
	lastLoggedErrorFn = func(context.Context, string, string) (string, error) { return "", nil }
	globals.LogFilePath = filepath.Join(t.TempDir(), "run.log")
	t.Cleanup(func() { globals.LogFilePath = "" })
	restorePollInterval = time.Millisecond
	gitChangeSeenTimeout, databaseDeleteTimeout = 100*time.Millisecond, 500*time.Millisecond
	databaseRestoreTimeout, appRestartTimeout = 100*time.Millisecond, 500*time.Millisecond

	objects := append(databaseObjects(testKeycloak), databaseObjects(testNetBird)...)
	w.client = fake.NewClientBuilder().WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			kind := strings.TrimPrefix(fmt.Sprintf("%T", obj), "*v1.")
			if cluster, ok := obj.(*unstructured.Unstructured); ok {
				kind = cluster.GetKind()
				// Kubernetes cleans up what the Cluster owns; its volumes are left to the CLI here.
				secret := &coreV1.Secret{ObjectMeta: metaV1.ObjectMeta{Namespace: obj.GetNamespace(), Name: obj.GetName() + "-app"}}
				if err := c.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
					return err
				}
			}
			w.record("delete %s %s/%s", kind, obj.GetNamespace(), obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()

	connectToRunningClusterFn = func(context.Context) (client.Client, func(), error) { return w.client, func() {}, nil }
	haveValuesFiles(t)
	readUnfinishedPlanFn = func(context.Context, recoverKind) (*recoveryPlan, error) {
		w.committed = w.unfinished
		return w.unfinished, nil
	}
	readDatabaseInventoryFn = func(_ context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
		inventory := restorableInventory(t)
		inventory.backedUpDatabase, inventory.Revision = database, revision
		return inventory, nil
	}
	backupFolderEmptyFn = func(_ context.Context, database backedUpDatabase, revision int) (bool, error) {
		return !w.usedFolders[fmt.Sprintf("%s-%d", database.instance, revision)], nil
	}
	createBaseBackupFn = func(_ context.Context, _ client.Client, _, instance string) error {
		w.record("base backup %s", instance)
		return nil
	}

	argoCDAppTargetFn = func(_ context.Context, app, _, _, _ string) (*unstructured.Unstructured, error) {
		if restore := w.restoreOf(app); restore != nil {
			return clusterFor(*restore, ""), nil
		}
		return databaseCluster(testKeycloak, "", 2, 0, ""), nil
	}
	syncArgoCDAppFn = func(ctx context.Context, app string, _ []*argoCDV1Aplha1.SyncOperationResource) error {
		w.record("sync %s", app)
		restore := w.restoreOf(app)
		if restore == nil {
			return nil
		}
		cluster := clusterFor(*restore, newUID(restore.database))
		if restore.Instance == w.brokenRestore {
			cluster.Object["status"] = map[string]any{"phase": "Setting up primary"}
		}
		return client.IgnoreAlreadyExists(w.client.Create(ctx, cluster))
	}
	waitForAppHealthyFn = func(_ context.Context, app string) error { w.record("healthy %s", app); return nil }
	patchNetBirdDSNFn = func(context.Context, client.Client) error { w.record("netbird DSN"); return nil }
	reconcileKeycloakFn = func(context.Context, client.Client) error { w.record("keycloak realm"); return nil }
	appSyncsAutomaticallyFn = func(_ context.Context, _ client.Client, app string) (bool, error) { return w.automatic[app], nil }
	appHasAnnotationFn = func(_ context.Context, _ client.Client, app, annotation string) (bool, error) {
		assert.Equal(t, automaticSyncOffAnnotation, annotation)
		return w.turnedOff[app], nil
	}

	commitToKubeAidConfigFn = func(_ context.Context, _ bool, message string, _ clusterFolderChange) error {
		w.record("commit: %s", message)
		return nil
	}
	w.pick(t, constants.PostgresInstanceKeycloak)
	askChooseAgain = func() (bool, error) { t.Fatal("asked about an unfinished restore"); return false, nil }
	askInPlaceConfirm = func(plan recoveryPlan) error {
		w.record("confirm")
		w.committed = &plan // Merged with commit 1, the next step.
		return nil
	}
	return w
}

// savedReport is the report the run saved.
func savedReport(t *testing.T) string {
	t.Helper()
	contents, err := os.ReadFile(strings.TrimSuffix(globals.LogFilePath, ".log") + "-recovery-report.txt")
	require.NoError(t, err)
	return string(contents)
}

// pick has the operator restore these databases to their latest point, and leave the others.
func (w *inPlaceWorld) pick(t *testing.T, instances ...string) {
	t.Helper()
	askWhichDatabases = func([]inPlaceChoice, []unrestoredDatabase) ([]string, error) { return instances, nil }
	askInPlaceRestore = func(inventory databaseInventory, _ huh.Option[restorePoint], _ string) (databaseRestore, bool, error) {
		for _, instance := range instances {
			if inventory.instance == instance {
				return newDatabaseRestore(inventory, restoreLatest), true, nil
			}
		}
		return databaseRestore{}, false, nil
	}
}

func (w *inPlaceWorld) run(t *testing.T, args RecoverClusterArgs) string {
	t.Helper()
	args.Kind = string(recoverKindRestoreInPlace)
	return runStopping(t, w.messages, func() { RecoverCluster(context.Background(), args) })
}

func (w *inPlaceWorld) uidOf(t *testing.T, database backedUpDatabase) types.UID {
	t.Helper()
	cluster, err := getDatabaseCluster(context.Background(), w.client, database)
	require.NoError(t, err)
	if cluster == nil {
		return ""
	}
	return cluster.GetUID()
}

func assertNothingDeleted(t *testing.T, w *inPlaceWorld) {
	t.Helper()
	for _, event := range w.events {
		assert.NotContains(t, event, "delete ")
	}
	assert.Equal(t, oldUID(testKeycloak), w.uidOf(t, testKeycloak))
	assert.Equal(t, oldUID(testNetBird), w.uidOf(t, testNetBird))
}

// keycloakRestored is what happens to Keycloak's database once commit 1 is merged.
var keycloakRestored = []string{
	"delete Cluster keycloakx/keycloak-pgsql",
	"delete PersistentVolumeClaim keycloakx/keycloak-pgsql-1",
	"sync keycloakx",
	"delete Pod keycloakx/app-0",
	"healthy keycloakx",
	"keycloak realm",
}

func TestRestoreInPlaceOrder(t *testing.T) {
	w := setUpInPlaceTest(t)

	assert.Empty(t, w.run(t, RecoverClusterArgs{}))

	want := append([]string{"confirm", "commit: recovery settings"}, keycloakRestored...)
	want = append(want, "base backup keycloak", "commit: back to normal after the recovery")
	assert.Equal(t, want, w.events, "nothing in NetBird's namespace is touched")

	assert.Equal(t, newUID(testKeycloak), w.uidOf(t, testKeycloak))
	assert.Equal(t, oldUID(testNetBird), w.uidOf(t, testNetBird))
	revisions := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions
	assert.Equal(t, map[string]int{"keycloak": 3, "netbird": 2}, revisions)

	require.Len(t, w.committed.Databases, 1)
	restore := w.committed.Databases[0]
	assert.Equal(t, oldUID(testKeycloak), restore.ClusterUID)
	assert.Equal(t, []int{2, 2, 3}, []int{restore.OldRevision, restore.FromRevision, restore.NewRevision})
}

func TestRestoreInPlaceNetBird(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.pick(t, constants.PostgresInstanceNetBird)

	assert.Empty(t, w.run(t, RecoverClusterArgs{}))

	assert.Equal(t, []string{
		"confirm", "commit: recovery settings",
		"delete Cluster netbird/netbird-pgsql", "delete PersistentVolumeClaim netbird/netbird-pgsql-1",
		"sync netbird", "netbird DSN", "delete Pod netbird/app-0", "healthy netbird",
		"base backup netbird", "commit: back to normal after the recovery",
	}, w.events, "NetBird's pods restart after their Secret has the new login")
	assert.Equal(t, oldUID(testKeycloak), w.uidOf(t, testKeycloak))
}

func TestClusterNotReachedReport(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)

	missing := clusterNotReachedReport(kubernetes.CheckClusterReachable(context.Background(), filepath.Join(t.TempDir(), "main.yaml"), time.Second))
	t.Log("\n" + missing)
	assert.Contains(t, missing, "This machine has no kubeconfig for it")
	assert.NotContains(t, missing, "stat ")
	assert.NotContains(t, missing, "NetBird")

	silent := clusterNotReachedReport(errors.New("timed out"))
	assert.Contains(t, silent, "connect to NetBird first")
	assert.Contains(t, silent, "pick \"The whole cluster\"")
}

func TestRestoreInPlaceChangesNothingBeforeCommit1(t *testing.T) {
	for name, test := range map[string]struct {
		arrange    func(t *testing.T, w *inPlaceWorld)
		args       RecoverClusterArgs
		wantReport string
		wantEvents []string
	}{
		"the cluster doesn't answer": {
			arrange: func(*testing.T, *inPlaceWorld) {
				connectToRunningClusterFn = func(context.Context) (client.Client, func(), error) { return nil, nil, errors.New("timed out") }
			},
			wantReport: "can't be reached. Nothing was changed.\n  timed out.",
		},
		"no terminal": {
			arrange:    func(*testing.T, *inPlaceWorld) { stdinIsTerminal = func() bool { return false } },
			wantReport: "Nothing was changed",
		},
		"no terminal, with --yes": {
			arrange: func(*testing.T, *inPlaceWorld) { stdinIsTerminal = func() bool { return false } },
			args:    RecoverClusterArgs{Yes: true}, wantReport: "Nothing was changed",
		},
		"--yes doesn't confirm it": {
			arrange: func(t *testing.T, w *inPlaceWorld) {
				w.pick(t, constants.PostgresInstanceKeycloak)
				askInPlaceConfirm = func(recoveryPlan) error { return errors.New("asked") }
			},
			args: RecoverClusterArgs{Yes: true}, wantReport: "Couldn't ask to confirm the restore: asked. This run changed nothing.",
		},
		"every database is left as it is": {
			arrange: func(t *testing.T, w *inPlaceWorld) { w.pick(t) }, wantReport: "No database was picked. Nothing was changed.",
		},
		"KubeAid can't restore a database": {
			arrange:    func(*testing.T, *inPlaceWorld) { config.ParsedGeneralConfig.Forks.KubeaidFork.Version = "42.0.0" },
			wantReport: "Nothing was changed",
		},
		"general.yaml has another revision than the running database": {
			arrange: func(*testing.T, *inPlaceWorld) {
				config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions["keycloak"] = 1
			},
			wantReport: "revisions.keycloak to 2",
		},
		"cancelled at a database": {
			arrange: func(t *testing.T, _ *inPlaceWorld) {
				stubCancel(t)
				askInPlaceRestore = func(databaseInventory, huh.Option[restorePoint], string) (databaseRestore, bool, error) {
					return databaseRestore{}, false, huh.ErrUserAborted
				}
			},
			wantReport: "This run changed nothing",
		},
		"cancelled at the confirm": {
			arrange: func(t *testing.T, _ *inPlaceWorld) {
				stubCancel(t)
				askInPlaceConfirm = func(recoveryPlan) error { return huh.ErrUserAborted }
			},
			wantReport: "This run changed nothing",
		},
		"commit 1 fails": {
			arrange: func(_ *testing.T, w *inPlaceWorld) {
				commitToKubeAidConfigFn = func(context.Context, bool, string, clusterFolderChange) error { return errors.New("no access") }
			},
			wantReport: "This run changed no database", wantEvents: []string{"confirm"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := setUpInPlaceTest(t)
			test.arrange(t, w)

			assert.Contains(t, w.run(t, test.args), test.wantReport)
			assert.Equal(t, test.wantEvents, w.events)
			assertNothingDeleted(t, w)
		})
	}
}

// Syncing an older commit than commit 1 would make an empty database.
func TestRestoreInPlaceWaitsForArgoCDToSeeCommit1(t *testing.T) {
	w := setUpInPlaceTest(t)
	argoCDAppTargetFn = func(context.Context, string, string, string, string) (*unstructured.Unstructured, error) {
		return databaseCluster(testKeycloak, "", 2, 0, ""), nil
	}

	report := w.run(t, RecoverClusterArgs{})

	assert.Contains(t, report, "it backs up to revision-2, not revision-3")
	assert.Contains(t, report, "It wasn't deleted, and still runs")
	assert.Contains(t, report, "don't sync keycloakx in ArgoCD")
	assertNothingDeleted(t, w)
}

func TestRestoreInPlaceStopsWhenTheRunningDatabaseTookTheNewFolder(t *testing.T) {
	w := setUpInPlaceTest(t)
	confirm := askInPlaceConfirm
	askInPlaceConfirm = func(plan recoveryPlan) error {
		cluster, err := getDatabaseCluster(context.Background(), w.client, testKeycloak)
		require.NoError(t, err)
		cluster.Object["spec"] = databaseCluster(testKeycloak, "", 3, 2, "").Object["spec"]
		require.NoError(t, w.client.Update(context.Background(), cluster))
		return confirm(plan)
	}

	report := w.run(t, RecoverClusterArgs{})

	assert.Contains(t, report, "already writes to its new backup folder, revision-3")
	assert.Contains(t, report, "Choose the restore point again")
	assertNothingDeleted(t, w)
}

func TestRestoreInPlaceStopsAtTheFirstFailure(t *testing.T) {
	w := setUpInPlaceTest(t)
	askAfterFailedRestore = func(databaseRestore, bool, bool) (failedRestoreChoice, error) { return stopHere, nil }
	w.pick(t, constants.PostgresInstanceKeycloak, constants.PostgresInstanceNetBird)
	w.brokenRestore = constants.PostgresInstanceKeycloak

	report := w.run(t, RecoverClusterArgs{})
	t.Log("\n" + report)

	assert.Contains(t, report, `CNPG says "Setting up primary"`)
	assert.Contains(t, report, "keycloakx is down")
	assert.Contains(t, report, "Its backups are untouched, in cnpg/keycloakx/keycloak/revision-2/")
	assert.Contains(t, report, "don't sync netbird in ArgoCD")
	assert.Equal(t, oldUID(testNetBird), w.uidOf(t, testNetBird), "a working database isn't deleted after a failure")
	assert.NotContains(t, w.events, "commit: back to normal after the recovery")
}

// A database ArgoCD made from something else than commit 1 isn't reported as restored.
func TestRestoreInPlaceChecksWhatCameBack(t *testing.T) {
	w := setUpInPlaceTest(t)
	askAfterFailedRestore = func(databaseRestore, bool, bool) (failedRestoreChoice, error) { return stopHere, nil }
	syncArgoCDAppFn = func(ctx context.Context, _ string, _ []*argoCDV1Aplha1.SyncOperationResource) error {
		return w.client.Create(ctx, databaseCluster(testKeycloak, newUID(testKeycloak), 3, 0, ""))
	}

	assert.Contains(t, w.run(t, RecoverClusterArgs{}), "it starts empty instead of restoring a backup")
}

// unfinishedKeycloak is the plan a stopped run left in kubeaid-config.
func unfinishedKeycloak() *recoveryPlan {
	return &recoveryPlan{Cluster: "demo-cluster", Kind: string(recoverKindRestoreInPlace), Databases: []databaseRestore{{
		Instance: constants.PostgresInstanceKeycloak, Restore: restoreLatest, OldRevision: 2, FromRevision: 2, NewRevision: 3,
		ClusterUID: oldUID(testKeycloak), database: testKeycloak,
	}}}
}

// A rerun carries on from wherever the last run stopped, and never deletes the restored database.
func TestRestoreInPlaceCarriesOn(t *testing.T) {
	deleteCluster := func(t *testing.T, w *inPlaceWorld) {
		t.Helper()
		cluster, err := getDatabaseCluster(context.Background(), w.client, testKeycloak)
		require.NoError(t, err)
		require.NoError(t, w.client.Delete(context.Background(), cluster))
		w.events = nil
	}

	for name, test := range map[string]struct {
		arrange func(t *testing.T, w *inPlaceWorld)
		want    []string
	}{
		"stopped before the delete": {arrange: func(*testing.T, *inPlaceWorld) {}, want: keycloakRestored},
		"stopped before the volumes were deleted": {
			arrange: deleteCluster, want: keycloakRestored[1:],
		},
		"stopped once the database was made again": {
			arrange: func(t *testing.T, w *inPlaceWorld) {
				deleteCluster(t, w)
				require.NoError(t, w.client.Create(context.Background(),
					clusterFor(unfinishedKeycloak().Databases[0], newUID(testKeycloak))))
			},
			want: keycloakRestored[2:],
		},
	} {
		for _, yes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, yes=%t", name, yes), func(t *testing.T) {
				w := setUpInPlaceTest(t)
				w.unfinished = unfinishedKeycloak()
				askChooseAgain = func() (bool, error) { return false, nil }
				test.arrange(t, w)

				assert.Empty(t, w.run(t, RecoverClusterArgs{Yes: yes}))

				want := append(append([]string{"confirm", "commit: recovery settings"}, test.want...),
					"base backup keycloak", "commit: back to normal after the recovery")
				assert.Equal(t, want, w.events)
				assert.Equal(t, newUID(testKeycloak), w.uidOf(t, testKeycloak))
				assert.Equal(t, oldUID(testNetBird), w.uidOf(t, testNetBird))
			})
		}
	}
}

// Choosing again reads the old folder, and skips the one the failed restore was given.
func TestRestoreInPlaceChoosesAgain(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.unfinished = unfinishedKeycloak()
	config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions["keycloak"] = 3
	askChooseAgain = func() (bool, error) { return true, nil }

	cluster, err := getDatabaseCluster(context.Background(), w.client, testKeycloak)
	require.NoError(t, err)
	cluster.Object["spec"] = databaseCluster(testKeycloak, "", 3, 2, "").Object["spec"]
	require.NoError(t, w.client.Update(context.Background(), cluster))
	w.usedFolders["keycloak-4"] = true

	assert.Empty(t, w.run(t, RecoverClusterArgs{}))

	restore := w.committed.Databases[0]
	assert.Equal(t, []int{2, 2, 5}, []int{restore.OldRevision, restore.FromRevision, restore.NewRevision})
	assert.Equal(t, newUID(testKeycloak), w.uidOf(t, testKeycloak))
}

func TestRestoreInPlaceKeepsTheEarlierChoice(t *testing.T) {
	w := setUpInPlaceTest(t)
	w.unfinished = unfinishedKeycloak()
	askChooseAgain = func() (bool, error) { return true, nil }
	w.pick(t, constants.PostgresInstanceNetBird)

	assert.Empty(t, w.run(t, RecoverClusterArgs{}))

	require.Len(t, w.committed.Databases, 2)
	assert.Equal(t, unfinishedKeycloak().Databases[0], w.committed.Databases[0])
	assert.Equal(t, constants.PostgresInstanceNetBird, w.committed.Databases[1].Instance)
}

// Automatic sync goes off, and ArgoCD has seen that, before commit 1 is pushed.
func TestRestoreInPlaceTurnsAutomaticSyncOffFirst(t *testing.T) {
	setUp := func(t *testing.T) *inPlaceWorld {
		w := setUpInPlaceTest(t)
		w.automatic[constants.ArgoCDAppKeycloakx] = true
		w.automatic[constants.ArgoCDAppNetbird] = true
		return w
	}

	t.Run("in a commit of its own", func(t *testing.T) {
		w := setUp(t)
		sync := syncArgoCDAppFn
		syncArgoCDAppFn = func(ctx context.Context, app string, resources []*argoCDV1Aplha1.SyncOperationResource) error {
			if app == constants.ArgoCDAppRoot {
				require.Len(t, resources, 1)
				assert.Equal(t, "Application", resources[0].Kind)
				w.automatic[resources[0].Name] = false
			}
			return sync(ctx, app, resources)
		}

		assert.Empty(t, w.run(t, RecoverClusterArgs{}))

		assert.Equal(t, []string{
			"confirm", "commit: automatic sync off during the recovery", "sync root", "commit: recovery settings",
		}, w.events[:4])
		assert.Equal(t, []string{"commit: back to normal after the recovery", "sync root"}, w.events[len(w.events)-2:])
		assert.True(t, w.automatic[constants.ArgoCDAppNetbird], "only the picked database's app")
	})

	t.Run("and back on after a run that stopped before commit 1", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		w.turnedOff[constants.ArgoCDAppKeycloakx] = true

		assert.Empty(t, w.run(t, RecoverClusterArgs{}))

		assert.True(t, w.committed.Databases[0].AutomaticSync)
		assert.Equal(t, []string{"confirm", "commit: recovery settings"}, w.events[:2], "it's off already")
		assert.Equal(t, []string{"commit: back to normal after the recovery", "sync root"}, w.events[len(w.events)-2:])
	})

	t.Run("and stops when ArgoCD keeps syncing it", func(t *testing.T) {
		w := setUp(t)
		report := w.run(t, RecoverClusterArgs{})
		assert.Contains(t, report, "still syncs the keycloakx app automatically")
		assert.NotContains(t, w.events, "commit: recovery settings")
		assertNothingDeleted(t, w)
	})
}

// k3d may still manage a running cluster, so a restore in place never offers to delete it.
func TestRestoreInPlaceLeavesK3dAlone(t *testing.T) {
	w := setUpInPlaceTest(t)
	k3dClusterExistsFn = func(context.Context, string) (bool, error) { return true, nil }
	deleted := false
	deleteK3DClusterFn = func(context.Context, string) error { deleted = true; return nil }
	w.pick(t)

	assert.Contains(t, w.run(t, RecoverClusterArgs{Yes: true}), "Nothing was changed")
	assert.False(t, deleted)
}

func TestAutomaticSyncCommits(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	_, clusterDir, workTree := initClusterFolder(t)
	file := filepath.Join(clusterDir, "argocd-apps", "templates", "single-sign-on.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
	original := "kind: Application\nmetadata:\n  name: keycloakx\nspec:\n  syncPolicy:\n    automated:\n      prune: true\n    syncOptions:\n      - CreateNamespace=true\n"
	require.NoError(t, os.WriteFile(file, []byte(original), 0o600))
	automated := func() any {
		return subMap(t, subMap(t, readYAML(t, file), "spec"), "syncPolicy")["automated"]
	}

	savedCommit, savedSync, savedAutomatic, savedPoll := commitToKubeAidConfigFn, syncArgoCDAppFn, appSyncsAutomaticallyFn, restorePollInterval
	savedAnnotation := appHasAnnotationFn
	appHasAnnotationFn = func(context.Context, client.Client, string, string) (bool, error) { return false, nil }
	t.Cleanup(func() {
		commitToKubeAidConfigFn, syncArgoCDAppFn, appSyncsAutomaticallyFn, restorePollInterval = savedCommit, savedSync, savedAutomatic, savedPoll
		appHasAnnotationFn = savedAnnotation
	})
	on := true
	appSyncsAutomaticallyFn = func(context.Context, client.Client, string) (bool, error) { return on, nil }
	syncArgoCDAppFn = func(context.Context, string, []*argoCDV1Aplha1.SyncOperationResource) error { on = false; return nil }
	commitToKubeAidConfigFn = func(ctx context.Context, _ bool, _ string, change clusterFolderChange) error {
		return change(ctx, clusterDir, "k8s/demo-cluster", workTree)
	}

	plan := *unfinishedKeycloak()
	require.NoError(t, turnOffAutomaticSync(context.Background(), nil, true, plan))
	assert.Equal(t, map[string]any{"prune": true, "enabled": false}, automated())
	assert.Equal(t, map[string]any{automaticSyncOffAnnotation: "true"}, subMap(t, readYAML(t, file), "metadata")["annotations"])

	require.NoError(t, (&databaseRestores{plan: plan}).finishInPlace()(context.Background(), clusterDir, "k8s/demo-cluster", workTree))
	assert.Equal(t, map[string]any{"prune": true}, automated())
	assert.Equal(t, map[string]any{"name": "keycloakx"}, readYAML(t, file)["metadata"], "nothing of the marker is left")
}

// Choosing "Start empty" after a failed point-in-time restore must not leave its settings behind.
func TestRecoverySettingsReplaceAnEarlierRestore(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	_, clusterDir, workTree := initClusterFolder(t)
	plan := *unfinishedKeycloak()
	require.NoError(t, recoverySettings(plan)(context.Background(), clusterDir, "k8s/demo-cluster", workTree))
	plan.Databases[0].Restore, plan.Databases[0].FromRevision, plan.Databases[0].NewRevision = restoreEmpty, 0, 4
	require.NoError(t, recoverySettings(plan)(context.Background(), clusterDir, "k8s/demo-cluster", workTree))

	values := readYAML(t, filepath.Join(clusterDir, "argocd-apps/values-keycloakx.yaml"))
	assert.Equal(t, map[string]any{"revision": 4}, subMap(t, subMap(t, values, "global"), "postgresql"))
}

func TestUnfinishedPlanIn(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	file := "k8s/demo-cluster/" + recoveryPlanFile

	commitPlan := func(t *testing.T, plan *recoveryPlan) *goGit.Repository {
		t.Helper()
		repoDir, clusterDir, workTree := initClusterFolder(t)
		if plan != nil {
			require.NoError(t, recoverySettings(*plan)(context.Background(), clusterDir, "k8s/demo-cluster", workTree))
		}
		_, err := workTree.Add(".")
		require.NoError(t, err)
		_, err = workTree.Commit("test", &goGit.CommitOptions{
			Author: &gitObject.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
		})
		require.NoError(t, err)
		repo, err := goGit.PlainOpen(repoDir)
		require.NoError(t, err)
		return repo
	}

	t.Run("none", func(t *testing.T) {
		plan, err := unfinishedPlanIn(commitPlan(t, nil), file, recoverKindRestoreInPlace)
		require.NoError(t, err)
		assert.Nil(t, plan)
	})

	t.Run("reads back what commit 1 wrote", func(t *testing.T) {
		want := unfinishedKeycloak()
		target := mustUTC(t, "2026-12-23T09:00:00Z")
		want.Databases[0].Restore, want.Databases[0].TargetTime = restoreAtTime, &target
		want.Databases[0].AutomaticSync = true

		got, err := unfinishedPlanIn(commitPlan(t, want), file, recoverKindRestoreInPlace)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("refuses a disaster recovery's", func(t *testing.T) {
		plan := unfinishedKeycloak()
		plan.Kind = string(recoverKindDisasterRecovery)
		_, err := unfinishedPlanIn(commitPlan(t, plan), file, recoverKindRestoreInPlace)
		require.ErrorContains(t, err, "from a disaster-recovery that didn't get back to normal")
	})
}

func TestInPlaceScreens(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	now := mustUTC(t, "2026-12-23T10:43:00Z")
	target := mustUTC(t, "2026-12-23T09:00:00Z")
	keycloak := newDatabaseRestore(restorableInventory(t), restoreAtTime)
	keycloak.TargetTime = &target
	netbirdInventory := restorableInventory(t)
	netbirdInventory.backedUpDatabase = testNetBird
	netbird := newDatabaseRestore(netbirdInventory, restoreLatest)

	question := func(t *testing.T, inventory databaseInventory, leave huh.Option[restorePoint]) string {
		t.Helper()
		var picked restorePoint
		list := inPlaceQuestion(inventory, leave, now, &picked)
		got := focusedView(list)
		t.Log("\n" + got)
		assertFitsScreen(t, got)
		return got
	}
	box := func(t *testing.T, title string, lines []string) string {
		t.Helper()
		got := ui.RenderBox(title, ui.Accent, lines...)
		t.Log("\n" + got)
		assertFitsScreen(t, got)
		return got
	}

	t.Run("the latest point is the default", func(t *testing.T) {
		inventory := netbirdInventory
		inventory.BaseBackups = nil
		for day := range 30 {
			inventory.BaseBackups = append(inventory.BaseBackups, now.AddDate(0, 0, -day))
		}
		heading := databaseHeading(testNetBird, 2, 2)
		t.Log("\n" + heading)
		assertFitsScreen(t, heading)
		got := question(t, inventory, huh.Option[restorePoint]{})
		assert.Contains(t, got, "Restore it to which point?   (times in UTC)")
		assert.Contains(t, got, "> Latest")
		for _, option := range restorePointOptions(inventory, now) {
			assert.Contains(t, got, option.Key)
			assert.NotEqual(t, restorePoint{}, option.Value, "only the first option may be the list's zero value")
		}
	})

	t.Run("a database without a backup", func(t *testing.T) {
		got := question(t, databaseWithoutBackup(), restorePointOption("Earlier choice", "", "started empty", restorePoint{}))
		assert.Contains(t, got, "> Earlier choice")
		assert.Contains(t, got, "  Start empty")
	})

	t.Run("keeping the earlier choice", func(t *testing.T) {
		got := question(t, restorableInventory(t), restorePointOption("Earlier choice", "", keycloak.describe(), restorePoint{}))
		assert.Contains(t, got, "> Earlier choice  back to 23 Dec 09:00 UTC")
	})

	t.Run("an unfinished restore", func(t *testing.T) {
		readBack := netbird
		readBack.latest = time.Time{}
		got := box(t, "Unfinished restore", unfinishedBoxLines(recoveryPlan{Databases: []databaseRestore{keycloak, readBack}}, false))
		assert.Contains(t, got, "NETBIRD    its latest point")
		assert.Contains(t, got, "what the earlier run didn't, never a backup")
		assert.Contains(t, got, "1 pull request ")

		again := false
		view := focusedView(chooseAgainQuestion(&again))
		t.Log("\n" + view)
		assert.Contains(t, view, "> Carry on with it")
		assert.Contains(t, view, "  Choose the restore points again")
		assertFitsScreen(t, view)
	})

	t.Run("the plan, for one database", func(t *testing.T) {
		got := box(t, "Restore plan", inPlaceBoxLines(recoveryPlan{Databases: []databaseRestore{keycloak}}, false))
		for _, want := range []string{
			"KEYCLOAK   back to 23 Dec 09:00 UTC",
			"           loses everything after that",
			"Others     left as they are",
			"Down       Keycloak, until the restore is done",
			"Access     NetBird may not connect devices",
			"Deletes    Keycloak's database and disks, never a backup",
			"Merges     2 pull requests",
		} {
			assert.Contains(t, got, want)
		}
	})

	t.Run("the plan, for both", func(t *testing.T) {
		got := box(t, "Restore plan", inPlaceBoxLines(recoveryPlan{Databases: []databaseRestore{keycloak, netbird}}, false))
		for _, want := range []string{
			"NETBIRD    latest, 23 Dec 10:41 UTC",
			"           loses what isn't in the backups yet",
			"Down       Keycloak and NetBird, until",
			"Deletes    both databases and their disks",
		} {
			assert.Contains(t, got, want)
		}
	})

	t.Run("no NetBird, no access warning", func(t *testing.T) {
		saved := config.ParsedGeneralConfig.Cluster
		t.Cleanup(func() { config.ParsedGeneralConfig.Cluster = saved })
		config.ParsedGeneralConfig.Cluster.Type = constants.ClusterTypeWorkload
		assert.NotContains(t, strings.Join(inPlaceBoxLines(recoveryPlan{Databases: []databaseRestore{keycloak}}, false), "\n"), "Access")
	})

	t.Run("merges", func(t *testing.T) {
		automatic := keycloak
		automatic.AutomaticSync = true
		for _, test := range []struct {
			restore databaseRestore
			skipPR  bool
			want    string
		}{
			{keycloak, false, "2 pull requests"},
			{automatic, false, "3 pull requests"},
			{keycloak, true, "none: 2 commits pushed to the default branch"},
			{automatic, true, "none: 3 commits pushed to the default branch"},
		} {
			got := box(t, "Restore plan", inPlaceBoxLines(recoveryPlan{Databases: []databaseRestore{test.restore}}, test.skipPR))
			assert.Contains(t, got, "Merges     "+test.want)
		}
	})

	t.Run("the confirm", func(t *testing.T) {
		input := inPlaceConfirmInput("demo-cluster")
		input.Focus()
		got := input.View()
		t.Log("\n" + got)
		assert.Contains(t, got, "Type demo-cluster to start")
		assertFitsScreen(t, got)
	})

	t.Run("the pull request note", func(t *testing.T) {
		both := recoveryPlan{Databases: []databaseRestore{keycloak, netbird}}
		both.Databases[0].AutomaticSync, both.Databases[1].AutomaticSync = true, true
		got := stopBeforeMergeNote(both)
		t.Log("\n" + got)
		assert.Contains(t, got, "Automatic sync of keycloakx and netbird stays off")
		assertFitsScreen(t, got)
	})
}

func TestDatabaseReady(t *testing.T) {
	cluster := databaseCluster(testKeycloak, "", 3, 2, "")
	ready, _ := databaseReady(cluster)
	assert.True(t, ready)

	require.NoError(t, unstructured.SetNestedField(cluster.Object, int64(2), "spec", "instances"))
	ready, _ = databaseReady(cluster)
	assert.False(t, ready, "a standby is still missing")

	cluster.Object["status"] = map[string]any{"phase": "Setting up primary", "phaseReason": "Creating primary instance"}
	ready, phase := databaseReady(cluster)
	assert.False(t, ready)
	assert.Equal(t, "Setting up primary (Creating primary instance)", phase)
}

func TestBackupFolderEmpty(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	bucket := &fakeBucket{objects: map[string]fakeObject{"cnpg/keycloakx/keycloak/revision-10/wals/01.gz": {}}}

	for revision, want := range map[int]bool{1: true, 10: false} {
		empty, err := backupFolderEmpty(context.Background(), bucket, testKeycloak, revision)
		require.NoError(t, err)
		assert.Equal(t, want, empty, revision)
	}
}

// The databases are restored when the last commit fails: the report says so, and how to finish.
func TestRestoreInPlaceLastCommitFails(t *testing.T) {
	w := setUpInPlaceTest(t)
	commit := commitToKubeAidConfigFn
	commitToKubeAidConfigFn = func(ctx context.Context, skip bool, message string, change clusterFolderChange) error {
		if message == "back to normal after the recovery" {
			return errors.New("invalid pkt-len found")
		}
		return commit(ctx, skip, message, change)
	}

	report := w.run(t, RecoverClusterArgs{})
	assert.Contains(t, report, "The databases are restored and their apps are Healthy")
	assert.Contains(t, report, "the last commit failed: invalid pkt-len found")
	assert.Contains(t, report, "it carries on from here and makes that commit")
	assert.Contains(t, report, "--kind restore-in-place")
}

// The rerun command already picks restore in place, so the report doesn't ask for it again.
func TestRestoreStoppedReportGivesTheCommand(t *testing.T) {
	saved := globals.CommandPath
	t.Cleanup(func() { globals.CommandPath = saved })
	globals.CommandPath = "clusteraid cluster recover --kind restore-in-place"

	report := restoreStoppedReport(crmRestore(), databaseUntouched, errors.New("its backups can't be read"), nil)

	assert.Contains(t, report, "run `clusteraid cluster recover --kind restore-in-place` again: it carries on from here")
	assert.NotContains(t, report, "Databases only")
}

// Ctrl+C between the first commit and the deletes says not to sync the apps still waiting.
func TestInterruptNoteWhileRestoring(t *testing.T) {
	t.Cleanup(func() { setInterruptNote("") })
	assert.Empty(t, interruptNote(), "nothing to say before the restore")

	setInterruptNote(dontSyncNote([]databaseRestore{crmRestore()}))
	assert.Contains(t, interruptNote(), " Until then, don't sync ")
	assert.Contains(t, interruptNote(), "in ArgoCD")

	setInterruptNote("")
	assert.Empty(t, interruptNote())
}
