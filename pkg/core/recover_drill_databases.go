// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// drillDatabaseTimeout bounds the wait for the restores. A big database takes long to download.
const drillDatabaseTimeout = 2 * time.Hour

// cnpgHealthyPhase is the phase CloudNativePG gives a Cluster whose instances all run.
const cnpgHealthyPhase = "Cluster in healthy state"

// Tests replace these.
var (
	drillDatabasePollInterval = 10 * time.Second
	syncDrillAppFn            = func(ctx context.Context, name string) error { return kubernetes.SyncArgoCDApp(ctx, name, nil) }
	waitForDrillAppFn         = kubernetes.WaitForArgoCDAppHealthy
	drillClusterClientFn      = func(ctx context.Context) (client.Client, error) {
		return kubernetes.CreateKubernetesClient(ctx, constants.OutputPathMainClusterKubeconfig)
	}
)

// restoreDatabases syncs only what the databases need, then each database, and waits for them. One
// that doesn't come back doesn't stop the others.
func (r *drillRun) restoreDatabases(ctx context.Context) ([]drillResult, error) {
	bar := progress.FromCtx(ctx)
	for _, app := range []string{constants.ArgoCDAppHCloudCSIDriver, constants.ArgoCDAppCloudNativePG} {
		release := bar.InProgress("Starting " + app)
		err := syncDrillAppFn(ctx, app)
		if err == nil {
			err = waitForDrillAppFn(ctx, app)
		}
		release()
		if err != nil {
			return nil, fmt.Errorf("starting %s in the drill cluster: %w", app, err)
		}
		bar.Substep("Started " + app)
	}

	clusterClient, err := drillClusterClientFn(ctx)
	if err != nil {
		return nil, fmt.Errorf("reaching the drill cluster: %w", err)
	}

	results := make([]drillResult, len(r.databases))
	started := make([]time.Time, len(r.databases))
	for i, database := range r.databases {
		results[i].restore = database.restore
		started[i] = time.Now()
		if err := syncDrillAppFn(ctx, database.appName()); err != nil {
			results[i].problem = "Argo CD couldn't create it: " + err.Error()
		}
	}
	return results, waitForDrillDatabases(ctx, clusterClient, results, started, drillDatabaseTimeout)
}

// waitForDrillDatabases fills in each result, and returns an error only when the run was stopped.
func waitForDrillDatabases(
	ctx context.Context, clusterClient client.Client, results []drillResult, started []time.Time, timeout time.Duration,
) error {
	bar := progress.FromCtx(ctx)
	release := bar.InProgress("Waiting for the databases to restore")
	defer func() { release() }()

	deadline := time.Now().Add(timeout)
	states := make([]string, len(results))
	for {
		waiting := false
		for i := range results {
			result := &results[i]
			if result.took > 0 || result.problem != "" {
				continue
			}
			back, state := drillDatabaseState(ctx, clusterClient, result.restore)
			states[i] = state
			if back {
				result.took = max(time.Since(started[i]), time.Nanosecond)
				release()
				bar.Substep("Restored " + result.restore.Instance)
				release = bar.InProgress("Waiting for the databases to restore")
				continue
			}
			waiting = true
		}
		if !waiting {
			return nil
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(drillDatabasePollInterval):
		}
	}

	for i := range results {
		if results[i].took == 0 && results[i].problem == "" {
			results[i].problem = fmt.Sprintf("not ready after %s: %s", progress.FormatDuration(timeout), states[i])
		}
	}
	return nil
}

// drillDatabaseState reports whether the database runs from its backup, and what its Cluster says. One
// that started empty never counts as restored.
func drillDatabaseState(ctx context.Context, clusterClient client.Client, restore databaseRestore) (back bool, state string) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"})
	key := types.NamespacedName{Namespace: restore.database.namespace, Name: restore.Instance + "-pgsql"}
	if err := clusterClient.Get(ctx, key, cluster); err != nil {
		slog.WarnContext(ctx, "Couldn't read the restored database; trying again", slog.String("database", restore.Instance), logger.Error(err))
		return false, "couldn't read its Cluster: " + err.Error()
	}

	if _, restored, _ := unstructured.NestedMap(cluster.Object, "spec", "bootstrap", "recovery"); !restored {
		return false, "its Cluster doesn't start from a backup"
	}
	phase, _, _ := unstructured.NestedString(cluster.Object, "status", "phase")
	ready, _, _ := unstructured.NestedInt64(cluster.Object, "status", "readyInstances")
	if phase == cnpgHealthyPhase && ready >= 1 {
		return true, phase
	}
	if phase == "" {
		phase = "CloudNativePG hasn't picked it up"
	}
	return false, phase
}
