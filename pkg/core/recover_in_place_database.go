// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	coreV1 "k8s.io/api/core/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/core/netbird"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

var cnpgClusterGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}

const (
	// cnpgClusterLabel is on every pod and volume of a CNPG Cluster, with the Cluster's name.
	cnpgClusterLabel = "cnpg.io/cluster"

	barmanCloudPlugin = "barman-cloud.cloudnative-pg.io"

	backupFolderPrefix = "revision-"
)

// How long each step of a restore in place gets. A rerun carries on where one ran out.
var (
	restorePollInterval    = 5 * time.Second
	gitChangeSeenTimeout   = 10 * time.Minute
	databaseDeleteTimeout  = 15 * time.Minute
	databaseRestoreTimeout = time.Hour
	appRestartTimeout      = 10 * time.Minute
)

// Tests replace these.
var (
	argoCDAppTargetFn       = kubernetes.GetArgoCDAppTargetResource
	syncArgoCDAppFn         = kubernetes.SyncArgoCDApp
	waitForAppHealthyFn     = kubernetes.WaitForArgoCDAppHealthy
	patchNetBirdDSNFn       = netbird.WaitAndPatchPostgresDSN
	reconcileKeycloakFn     = reconcileNetBirdInKeycloak
	appSyncsAutomaticallyFn = kubernetes.ArgoCDAppSyncsAutomatically
	appHasAnnotationFn      = kubernetes.ArgoCDAppHasAnnotation
)

func (d backedUpDatabase) clusterName() string { return d.instance + "-pgsql" }

// credentialsSecret is the Secret the App's pods read the database's login from.
func (d backedUpDatabase) credentialsSecret() string {
	if d.instance == constants.PostgresInstanceNetBird {
		return constants.SecretNameNetBird
	}
	return d.clusterName() + "-app"
}

// getDatabaseCluster reads a database's CNPG Cluster, or nil when there's none.
func getDatabaseCluster(ctx context.Context, clusterClient client.Client, database backedUpDatabase) (*unstructured.Unstructured, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cnpgClusterGVK)
	err := clusterClient.Get(ctx, types.NamespacedName{Namespace: database.namespace, Name: database.clusterName()}, cluster)
	if k8sAPIErrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the CNPG Cluster %s/%s: %w", database.namespace, database.clusterName(), err)
	}
	return cluster, nil
}

// backupRevision is the N of the revision-N folder a CNPG Cluster archives to, or 0 when it has none.
func backupRevision(cluster *unstructured.Unstructured) int {
	plugins, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "plugins")
	for _, item := range plugins {
		plugin, ok := item.(map[string]any)
		if !ok || plugin["name"] != barmanCloudPlugin {
			continue
		}
		serverName, _, _ := unstructured.NestedString(plugin, "parameters", "serverName")
		return revisionOf(serverName)
	}
	return 0
}

func revisionOf(serverName string) int {
	number, found := strings.CutPrefix(serverName, backupFolderPrefix)
	if !found {
		return 0
	}
	revision, err := strconv.Atoi(number)
	if err != nil {
		return 0
	}
	return revision
}

// checkRestoreSettings says how a CNPG Cluster differs from what commit 1 asks for, or nil. A
// database made from anything else could come back empty, or write into the wrong folder.
func checkRestoreSettings(cluster *unstructured.Unstructured, restore databaseRestore) error {
	if got := backupRevision(cluster); got != restore.NewRevision {
		return fmt.Errorf("it backs up to revision-%d, not revision-%d", got, restore.NewRevision)
	}

	_, recovers, _ := unstructured.NestedMap(cluster.Object, "spec", "bootstrap", "recovery")
	if !restore.pointInTime() {
		if recovers {
			return errors.New("it restores a backup instead of starting empty")
		}
		return nil
	}
	if !recovers {
		return errors.New("it starts empty instead of restoring a backup")
	}

	source, _, _ := unstructured.NestedString(cluster.Object, "spec", "bootstrap", "recovery", "source")
	if got := externalClusterRevision(cluster, source); got != restore.FromRevision {
		return fmt.Errorf("it restores from revision-%d, not revision-%d", got, restore.FromRevision)
	}

	want := ""
	if restore.TargetTime != nil {
		want = restore.TargetTime.UTC().Format(time.RFC3339)
	}
	got, _, _ := unstructured.NestedString(cluster.Object, "spec", "bootstrap", "recovery", "recoveryTarget", "targetTime")
	if got != want {
		return fmt.Errorf("it restores to %q, not %q", got, want)
	}
	return nil
}

func externalClusterRevision(cluster *unstructured.Unstructured, source string) int {
	externalClusters, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "externalClusters")
	for _, item := range externalClusters {
		external, ok := item.(map[string]any)
		if !ok || external["name"] != source {
			continue
		}
		serverName, _, _ := unstructured.NestedString(external, "plugin", "parameters", "serverName")
		return revisionOf(serverName)
	}
	return 0
}

// databaseReady reports whether a CNPG Cluster has finished starting, a recovery included, and the
// phase it's in.
func databaseReady(cluster *unstructured.Unstructured) (ready bool, phase string) {
	phase, _, _ = unstructured.NestedString(cluster.Object, "status", "phase")
	if reason, _, _ := unstructured.NestedString(cluster.Object, "status", "phaseReason"); reason != "" {
		phase += " (" + reason + ")"
	}

	wanted, _, _ := unstructured.NestedInt64(cluster.Object, "spec", "instances")
	running, _, _ := unstructured.NestedInt64(cluster.Object, "status", "readyInstances")
	if running == 0 || running < wanted {
		return false, phase
	}

	conditions, _, _ := unstructured.NestedSlice(cluster.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(item any) bool {
		condition, ok := item.(map[string]any)
		return ok && condition["type"] == string(coreV1.PodReady) && condition["status"] == string(metaV1.ConditionTrue)
	}), phase
}

// waitFor polls check until it's done. A check's error is tried again, since the cluster's API can
// drop out for a moment, and is what the wait reports when the time runs out.
func waitFor(ctx context.Context, timeout time.Duration, check func(ctx context.Context) (done bool, err error)) error {
	var last error
	err := wait.PollUntilContextTimeout(ctx, restorePollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		done, err := check(ctx)
		if err != nil {
			slog.InfoContext(ctx, "Restore in place: waiting", logger.Error(err))
			last = err
			return false, nil
		}
		return done, nil
	})
	if err == nil {
		return nil
	}
	if ctx.Err() == nil && last != nil {
		return fmt.Errorf("gave up after %s: %w", progress.FormatDuration(timeout), last)
	}
	return err
}

// databaseState is how far a database's restore got, for the report when it stops.
type databaseState int

const (
	databaseUntouched databaseState = iota
	databaseDeleting
	databaseBack
)

// restoreDatabaseInPlace deletes the picked database and has ArgoCD make it again from commit 1. It
// looks at the cluster before each step, so a rerun carries on where an earlier run stopped.
func restoreDatabaseInPlace(ctx context.Context, clusterClient client.Client, restore databaseRestore) (databaseState, error) {
	bar := progress.FromCtx(ctx)
	database, app := restore.database, databaseApp(restore.database)

	running, err := getDatabaseCluster(ctx, clusterClient, database)
	if err != nil {
		return databaseUntouched, err
	}

	state := databaseDeleting
	if running == nil || running.GetUID() == restore.ClusterUID {
		if running != nil {
			state = databaseUntouched
		}
		if running != nil && running.GetDeletionTimestamp() == nil && backupRevision(running) == restore.NewRevision {
			return state, fmt.Errorf("something synced the %s app before the database was deleted, so the running "+
				"database already writes to its new backup folder, revision-%d, and a restored one can't. "+
				"Choose the restore point again on the rerun, which picks another folder", app, restore.NewRevision)
		}

		release := bar.InProgress("Waiting for ArgoCD to see the recovery settings of " + database.instance)
		err = waitForRestoreSettingsInArgoCD(ctx, restore)
		release()
		if err != nil {
			return state, err
		}

		release = bar.InProgress("Deleting the " + database.instance + " database and its volumes")
		state = databaseDeleting
		err = deleteDatabase(ctx, clusterClient, restore)
		release()
		if err != nil {
			return state, err
		}
		bar.Substep("Deleted the " + database.instance + " database and its volumes")
	}

	release := bar.InProgress("Restoring the " + database.instance + " database")
	err = recreateDatabase(ctx, clusterClient, restore)
	release()
	if err != nil {
		return state, err
	}
	bar.Substep("Restored the " + database.instance + " database")

	release = bar.InProgress("Starting " + app + " on the restored database")
	err = startAppOnRestoredDatabase(ctx, clusterClient, database)
	release()
	if err != nil {
		return databaseBack, err
	}
	bar.Substep(app + " is Healthy")
	return databaseBack, nil
}

// waitForRestoreSettingsInArgoCD waits until the App's next sync would make the database commit 1
// asks for. Syncing an older commit would make an empty one.
func waitForRestoreSettingsInArgoCD(ctx context.Context, restore databaseRestore) error {
	app := databaseApp(restore.database)
	err := waitFor(ctx, gitChangeSeenTimeout, func(ctx context.Context) (bool, error) {
		target, err := argoCDAppTargetFn(ctx, app, cnpgClusterGVK.Group, cnpgClusterGVK.Kind, restore.database.clusterName())
		if err != nil {
			return false, err
		}
		if target == nil {
			return false, fmt.Errorf("the app has no %s", restore.database.clusterName())
		}
		return true, checkRestoreSettings(target, restore)
	})
	if err != nil {
		return fmt.Errorf("ArgoCD's %s app doesn't have the recovery settings from kubeaid-config: %w", app, err)
	}
	return nil
}

// deleteDatabase deletes the CNPG Cluster the plan names, then whatever volumes are left of it, and
// waits until its pods, volumes and Secrets are gone: a new Cluster of the same name would trip
// over them. It never touches the backups, which are in the bucket.
func deleteDatabase(ctx context.Context, clusterClient client.Client, restore databaseRestore) error {
	database := restore.database
	inCluster := []client.ListOption{
		client.InNamespace(database.namespace), client.MatchingLabels{cnpgClusterLabel: database.clusterName()},
	}

	err := waitFor(ctx, databaseDeleteTimeout, func(ctx context.Context) (bool, error) {
		cluster, err := getDatabaseCluster(ctx, clusterClient, database)
		if err != nil {
			return false, err
		}
		if cluster != nil && cluster.GetUID() != restore.ClusterUID {
			return false, fmt.Errorf("%s was made again by something else", database.clusterName())
		}
		if cluster != nil {
			if cluster.GetDeletionTimestamp() == nil {
				uid := cluster.GetUID()
				if err := clusterClient.Delete(ctx, cluster, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
					return false, fmt.Errorf("deleting the CNPG Cluster %s: %w", database.clusterName(), err)
				}
			}
			return false, fmt.Errorf("the CNPG Cluster %s is still there", database.clusterName())
		}

		if err := deleteVolumes(ctx, clusterClient, inCluster); err != nil {
			return false, err
		}

		pods := &coreV1.PodList{}
		if err := clusterClient.List(ctx, pods, inCluster...); err != nil {
			return false, fmt.Errorf("listing its pods: %w", err)
		}
		if len(pods.Items) > 0 {
			return false, fmt.Errorf("%s of it still there", pluralize(len(pods.Items), "pod"))
		}
		return noSecretsOf(ctx, clusterClient, database, restore.ClusterUID)
	})
	if err != nil {
		return fmt.Errorf("deleting the database %s/%s: %w", database.namespace, database.clusterName(), err)
	}
	return nil
}

// deleteVolumes deletes a database's volumes. It returns an error until they're all gone.
func deleteVolumes(ctx context.Context, clusterClient client.Client, inCluster []client.ListOption) error {
	volumes := &coreV1.PersistentVolumeClaimList{}
	if err := clusterClient.List(ctx, volumes, inCluster...); err != nil {
		return fmt.Errorf("listing its volumes: %w", err)
	}
	if len(volumes.Items) == 0 {
		return nil
	}
	for i := range volumes.Items {
		volume := &volumes.Items[i]
		if volume.DeletionTimestamp != nil {
			continue
		}
		if err := clusterClient.Delete(ctx, volume); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting its volume %s: %w", volume.Name, err)
		}
	}
	return fmt.Errorf("%s of it still there", pluralize(len(volumes.Items), "volume"))
}

// noSecretsOf reports whether Kubernetes has cleaned up the deleted Cluster's Secrets: a new one
// that finds the old login would set the restored database up with it, then lose it.
func noSecretsOf(ctx context.Context, clusterClient client.Client, database backedUpDatabase, clusterUID types.UID) (bool, error) {
	secrets := &coreV1.SecretList{}
	if err := clusterClient.List(ctx, secrets, client.InNamespace(database.namespace)); err != nil {
		return false, fmt.Errorf("listing its Secrets: %w", err)
	}
	for _, secret := range secrets.Items {
		if slices.ContainsFunc(secret.OwnerReferences, func(owner metaV1.OwnerReference) bool { return owner.UID == clusterUID }) {
			return false, fmt.Errorf("its Secret %s is still there", secret.Name)
		}
	}
	return true, nil
}

// recreateDatabase syncs the App, which makes the database again, and waits until it has recovered.
func recreateDatabase(ctx context.Context, clusterClient client.Client, restore databaseRestore) error {
	app := databaseApp(restore.database)
	if err := syncArgoCDAppFn(ctx, app, nil); err != nil {
		return fmt.Errorf("syncing the %s app: %w", app, err)
	}
	return waitForRestoredDatabase(ctx, clusterClient, restore)
}

// waitForRestoredDatabase waits until the database has recovered, or Kubernetes gave up on it.
func waitForRestoredDatabase(ctx context.Context, clusterClient client.Client, restore databaseRestore) error {
	database, started := restore.database, time.Now()
	var gaveUp error
	err := waitFor(ctx, databaseRestoreTimeout, func(ctx context.Context) (bool, error) {
		cluster, err := getDatabaseCluster(ctx, clusterClient, database)
		if err != nil {
			return false, err
		}
		if cluster == nil {
			return false, fmt.Errorf("ArgoCD hasn't made %s yet", database.clusterName())
		}
		if err := checkRestoreSettings(cluster, restore); err != nil {
			return false, fmt.Errorf("%s isn't the database kubeaid-config asks for: %w", database.clusterName(), err)
		}
		ready, phase := databaseReady(cluster)
		if ready {
			return true, nil
		}
		if gaveUp = restoreGaveUp(ctx, clusterClient, database, cluster.GetUID()); gaveUp != nil {
			return true, nil
		}
		if gaveUp = unrecoverable(ctx, database, phase); gaveUp != nil {
			return true, nil
		}
		return false, fmt.Errorf("CNPG says %q", phase)
	})
	if gaveUp != nil {
		err = fmt.Errorf("after %s, %w", progress.FormatDuration(time.Since(started)), gaveUp)
	}
	if err != nil {
		return restoreProblem{database, err}
	}
	return nil
}

// giveAppNewLogin has the App's pods start again with the new database's login, which CNPG makes
// anew with every Cluster.
func giveAppNewLogin(ctx context.Context, clusterClient client.Client, database backedUpDatabase) error {
	if database.instance == constants.PostgresInstanceNetBird {
		if err := patchNetBirdDSNFn(ctx, clusterClient); err != nil {
			return err
		}
	}
	return restartPodsUsing(ctx, clusterClient, database.namespace, database.credentialsSecret())
}

// startAppOnRestoredDatabase gives the App the new database's login, and waits until the App is
// Healthy with it.
func startAppOnRestoredDatabase(ctx context.Context, clusterClient client.Client, database backedUpDatabase) error {
	if err := giveAppNewLogin(ctx, clusterClient, database); err != nil {
		return err
	}
	if err := waitForAppHealthyFn(ctx, databaseApp(database)); err != nil {
		return err
	}
	if database.instance != constants.PostgresInstanceKeycloak {
		return nil
	}
	// As bootstrap does: a restore from before NetBird's clients were set up doesn't have them.
	return reconcileKeycloakFn(ctx, clusterClient)
}

// restartPodsUsing deletes the pods that read the Secret when they started, and waits until they're
// gone. Their Deployment or StatefulSet starts new ones, which read it again.
func restartPodsUsing(ctx context.Context, clusterClient client.Client, namespace, secretName string) error {
	pods := &coreV1.PodList{}
	if err := clusterClient.List(ctx, pods, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("listing the pods in %s: %w", namespace, err)
	}

	old := map[types.UID]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !podReadsSecret(pod, secretName) {
			continue
		}
		if err := clusterClient.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("restarting the pod %s/%s: %w", namespace, pod.Name, err)
		}
		old[pod.UID] = true
	}

	err := waitFor(ctx, appRestartTimeout, func(ctx context.Context) (bool, error) {
		pods := &coreV1.PodList{}
		if err := clusterClient.List(ctx, pods, client.InNamespace(namespace)); err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			if old[pod.UID] {
				return false, fmt.Errorf("the pod %s is still stopping", pod.Name)
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("restarting the pods in %s that use the database: %w", namespace, err)
	}
	return nil
}

// podReadsSecret reports whether the pod takes environment variables or files from the Secret.
// CNPG's own pods don't count.
func podReadsSecret(pod *coreV1.Pod, secretName string) bool {
	if _, isDatabase := pod.Labels[cnpgClusterLabel]; isDatabase {
		return false
	}
	mounted := slices.ContainsFunc(pod.Spec.Volumes, func(volume coreV1.Volume) bool {
		return volume.Secret != nil && volume.Secret.SecretName == secretName
	})
	return mounted || slices.ContainsFunc(slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers), func(container coreV1.Container) bool {
		return slices.ContainsFunc(container.Env, func(env coreV1.EnvVar) bool {
			return env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil && env.ValueFrom.SecretKeyRef.Name == secretName
		}) || slices.ContainsFunc(container.EnvFrom, func(from coreV1.EnvFromSource) bool {
			return from.SecretRef != nil && from.SecretRef.Name == secretName
		})
	})
}
