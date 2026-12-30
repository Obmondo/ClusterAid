// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	goGit "github.com/go-git/go-git/v5"
	batchV1 "k8s.io/api/batch/v1"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// failedRestoreChoice is what to do with a database that didn't come back.
type failedRestoreChoice string

const (
	keepWaiting  failedRestoreChoice = "keep-waiting"
	tryAgain     failedRestoreChoice = "try-again"
	anotherPoint failedRestoreChoice = "another-point"
	startEmpty   failedRestoreChoice = "start-empty"
	leaveForNow  failedRestoreChoice = "leave"
	stopHere     failedRestoreChoice = "stop"
)

// restoreOutcome is how a database's restore ended.
type restoreOutcome int

const (
	restoreDone restoreOutcome = iota
	// restoreLeft is a database the run goes on without. A later restore in place picks it up.
	restoreLeft
	restoreStopped
)

// errRestoreGaveUp is a restore Kubernetes won't try again. Without it, a database may just be slow.
var errRestoreGaveUp = errors.New("its restore failed")

// Tests replace this.
var lastLoggedErrorFn = kubernetes.LastLoggedError

// databaseRestores is a run's restores, as its plan in kubeaid-config has them.
type databaseRestores struct {
	clusterClient  client.Client
	plan           recoveryPlan
	skipPRWorkflow bool
	// yes leaves a database that doesn't come back, with nobody to ask.
	yes bool
	// carriesOn is set when the run carries on with an earlier run's plan: its report's time is
	// this run's only.
	carriesOn bool

	// left holds the restores the run went on without, and leftWhy what went wrong with each.
	left    []databaseRestore
	leftWhy []string
}

func (r *databaseRestores) indexOf(instance string) int {
	return slices.IndexFunc(r.plan.Databases, func(restore databaseRestore) bool { return restore.Instance == instance })
}

// restored is the plan without the databases that were left.
func (r *databaseRestores) restored() recoveryPlan {
	plan := r.plan
	plan.Databases = slices.DeleteFunc(slices.Clone(plan.Databases), func(restore databaseRestore) bool {
		return slices.ContainsFunc(r.left, func(left databaseRestore) bool { return left.Instance == restore.Instance })
	})
	return plan
}

// settle asks what to do with a database that didn't come back, until it's back, it's left, or the
// operator stops. The error is what went wrong last, unless the database is back.
func (r *databaseRestores) settle(ctx context.Context, index int, problem error) (restoreOutcome, error) {
	restore := &r.plan.Databases[index]
	// The folder with the backups, which another choice reads again.
	restore.OldRevision = cmp.Or(restore.OldRevision, restore.FromRevision, restore.NewRevision-1)

	for problem != nil {
		if ctx.Err() != nil {
			return restoreStopped, problem
		}
		// What failed is what the choice is about: a database that something else made since isn't deleted.
		failedUID, err := r.uidOf(ctx, index)
		if err != nil {
			return restoreStopped, err
		}
		choice, picked, err := r.choose(ctx, index, problem)
		if err != nil {
			return restoreStopped, err
		}

		if choice == tryAgain || choice == anotherPoint || choice == startEmpty {
			if blocked := r.automaticSyncProblem(ctx, index); blocked != nil {
				problem = blocked
				continue
			}
		}
		switch choice {
		case keepWaiting:
			problem = r.whileWorking(ctx, index, func() error { return waitForRestoredDatabase(ctx, r.clusterClient, *restore) })
		case tryAgain:
			problem = r.tryAgain(ctx, index, failedUID)
		case anotherPoint, startEmpty:
			problem = r.change(ctx, index, picked, failedUID)
			if problem == nil {
				problem = r.replace(ctx, index)
			}
		case leaveForNow:
			r.leave(ctx, index, failedUID, problem)
			return restoreLeft, nil
		case stopHere:
			// The operator chose to stop, and the report says how to carry on.
			failure.MarkNotAFailure()
			return restoreStopped, problem
		}
	}
	return restoreDone, nil
}

// automaticSyncProblem says when ArgoCD would make the database again before the failed copy's
// volumes are gone.
func (r *databaseRestores) automaticSyncProblem(ctx context.Context, index int) error {
	app := databaseApp(r.plan.Databases[index].database)
	on, err := appSyncsAutomaticallyFn(ctx, r.clusterClient, app)
	if err != nil {
		return fmt.Errorf("checking whether ArgoCD syncs the %s app on its own: %w", app, err)
	}
	if on {
		return fmt.Errorf("ArgoCD syncs the %s app on its own, and would make the database again while the failed copy "+
			"is being deleted. Nothing was deleted. Turn off the app's automatic sync in ArgoCD first", app)
	}
	return nil
}

func (r *databaseRestores) uidOf(ctx context.Context, index int) (types.UID, error) {
	cluster, err := getDatabaseCluster(ctx, r.clusterClient, r.plan.Databases[index].database)
	if err != nil || cluster == nil {
		return "", err
	}
	return cluster.GetUID(), nil
}

// choose shows what went wrong and asks what now. For another point or an empty start, it returns
// the restore to do instead.
func (r *databaseRestores) choose(ctx context.Context, index int, problem error) (failedRestoreChoice, databaseRestore, error) {
	bar := progress.FromCtx(ctx)
	bar.PauseForInput()
	defer bar.Resume()

	restore := r.plan.Databases[index]
	fmt.Println(ui.Hang("  ✗ "+restore.Instance+"  ", ui.Warning(problem.Error()), ui.BoxContentWidth()) + "\n")
	if r.yes {
		return leaveForNow, databaseRestore{}, nil
	}

	for {
		choice, err := askAfterFailedRestore(restore, !errors.Is(problem, errRestoreGaveUp), r.skipPRWorkflow)
		if errors.Is(err, huh.ErrUserAborted) {
			return stopHere, databaseRestore{}, nil
		}
		if err != nil {
			return "", databaseRestore{}, fmt.Errorf("asking what now for %s: %w", restore.Instance, err)
		}
		if choice != anotherPoint && choice != startEmpty {
			return choice, databaseRestore{}, nil
		}

		inventory := databaseInventory{backedUpDatabase: restore.database, Revision: restore.OldRevision}
		if choice == startEmpty {
			return choice, newDatabaseRestore(inventory, restoreEmpty), nil
		}
		progress.While(os.Stderr, readingDatabaseBackups, func() {
			inventory, err = readDatabaseInventoryFn(ctx, restore.database, restore.OldRevision)
		})
		if err == nil && !inventory.Restorable() {
			err = errors.New("they hold no point to restore to")
		}
		if err != nil {
			fmt.Println(ui.Hang("  ✗ ", ui.Warning(restore.Instance+"'s backups: "+err.Error()), ui.BoxContentWidth()) + "\n")
			continue
		}
		picked, err := askAnotherPoint(inventory)
		if errors.Is(err, huh.ErrUserAborted) {
			continue
		}
		if err != nil {
			return "", databaseRestore{}, fmt.Errorf("asking for another point: %w", err)
		}
		return choice, picked, nil
	}
}

// askAfterFailedRestore asks what to do with a database that didn't come back. Tests replace it.
var askAfterFailedRestore = func(restore databaseRestore, mayBeSlow, skipPRWorkflow bool) (failedRestoreChoice, error) {
	var choice failedRestoreChoice
	err := ui.NewForm(huh.NewGroup(failedRestoreQuestion(restore, mayBeSlow, skipPRWorkflow, &choice))).Run()
	return choice, err
}

func failedRestoreQuestion(
	restore databaseRestore, mayBeSlow, skipPRWorkflow bool, choice *failedRestoreChoice,
) *huh.Select[failedRestoreChoice] {
	option := func(name, detail string, choice failedRestoreChoice) huh.Option[failedRestoreChoice] {
		return huh.NewOption(fmt.Sprintf("%-20s %s", name, detail), choice)
	}
	changes := "one more pull request"
	if skipPRWorkflow {
		changes = "one more commit"
	}
	var options []huh.Option[failedRestoreChoice]
	if mayBeSlow {
		options = append(options, option("Keep waiting", "it may just be slow", keepWaiting))
	}
	options = append(options, option("Try again", "same point, after you fix the cause", tryAgain))
	if restore.pointInTime() {
		options = append(options,
			option("Pick another point…", changes, anotherPoint),
			option("Start empty", "its data is lost, "+changes, startEmpty))
	}
	options = append(options,
		option("Leave it for now", restore.Instance+" stays down, restore it later", leaveForNow),
		option("Stop here", "run the same command again to carry on", stopHere))

	*choice = options[0].Value
	return huh.NewSelect[failedRestoreChoice]().
		Title("What now for " + restore.Instance + "?").
		Description("Only the failed copy is deleted, never a backup.").
		Options(options...).
		Value(choice)
}

// askAnotherPoint asks for a restore point again. Tests replace it.
var askAnotherPoint = func(inventory databaseInventory) (databaseRestore, error) {
	options := slices.DeleteFunc(restorePointOptions(inventory, time.Now()), func(option huh.Option[restorePoint]) bool {
		return option.Value.kind == restoreEmpty
	})
	picked := options[0].Value
	if err := ui.NewForm(huh.NewGroup(restorePointList(inventory, options, &picked))).Run(); err != nil {
		return databaseRestore{}, err
	}
	return restoreTo(inventory, picked)
}

func (r *databaseRestores) whileWorking(ctx context.Context, index int, work func() error) error {
	release := progress.FromCtx(ctx).InProgress("Restoring the " + r.plan.Databases[index].Instance + " database")
	defer release()
	return work()
}

// tryAgain makes the database again from the settings kubeaid-config has. The backup folder moves
// only when the failed copy wrote to it, since CNPG refuses one that isn't empty.
func (r *databaseRestores) tryAgain(ctx context.Context, index int, failedUID types.UID) error {
	restore := &r.plan.Databases[index]
	cluster, err := getDatabaseCluster(ctx, r.clusterClient, restore.database)
	if err != nil {
		return err
	}
	if cluster != nil && checkRestoreSettings(cluster, *restore) == nil {
		if ready, _ := databaseReady(cluster); ready {
			return nil // It came back while the question was open.
		}
	}

	empty, err := backupFolderEmptyFn(ctx, restore.database, restore.NewRevision)
	if err != nil {
		return fmt.Errorf("checking its new backup folder: %w", err)
	}
	restore.ClusterUID = cmp.Or(failedUID, restore.ClusterUID)
	if !empty {
		if err := r.change(ctx, index, *restore, failedUID); err != nil {
			return err
		}
	}
	return r.replace(ctx, index)
}

// change puts another restore of the database in kubeaid-config, with a new backup folder.
func (r *databaseRestores) change(ctx context.Context, index int, restore databaseRestore, failedUID types.UID) error {
	current := r.plan.Databases[index]
	restore.OldRevision, restore.AutomaticSync = current.OldRevision, current.AutomaticSync
	restore.ClusterUID = cmp.Or(failedUID, current.ClusterUID)
	revision, err := nextEmptyRevision(ctx, restore.database, current.NewRevision)
	if err != nil {
		return err
	}
	restore.NewRevision = revision

	plan := r.plan
	plan.Databases = slices.Clone(plan.Databases)
	plan.Databases[index] = restore
	if refusal := databaseRecoveryRefusal(plan); refusal != "" {
		return errors.New(refusal)
	}
	// The databases that were left keep the settings they failed with.
	changed := plan
	changed.Databases = []databaseRestore{restore}
	err = commitToKubeAidConfigFn(ctx, r.skipPRWorkflow, "recovery settings of "+restore.Instance,
		func(ctx context.Context, clusterDir, relativeDir string, workTree *goGit.Worktree) error {
			if err := recoverySettings(changed)(ctx, clusterDir, relativeDir, workTree); err != nil {
				return err
			}
			return writePlan(clusterDir, plan)
		})
	if err != nil {
		return fmt.Errorf("committing the new settings to kubeaid-config: %w", err)
	}
	r.plan.Databases[index] = restore
	if err := raiseLocalRevisions(ctx, changed); err != nil {
		return fmt.Errorf("raising %s's revision in general.yaml: %w", restore.Instance, err)
	}
	return nil
}

// replace deletes the failed copy and has ArgoCD make the database again from kubeaid-config.
func (r *databaseRestores) replace(ctx context.Context, index int) error {
	restore := r.plan.Databases[index]
	return r.whileWorking(ctx, index, func() error {
		if err := waitForRestoreSettingsInArgoCD(ctx, restore); err != nil {
			return err
		}
		if err := deleteDatabase(ctx, r.clusterClient, restore); err != nil {
			return err
		}
		return recreateDatabase(ctx, r.clusterClient, restore)
	})
}

// leave notes the restore for a later restore in place, which replaces the failed copy and needs an
// empty backup folder of its own.
func (r *databaseRestores) leave(ctx context.Context, index int, failedUID types.UID, problem error) {
	restore := r.plan.Databases[index]
	revision, err := nextEmptyRevision(ctx, restore.database, restore.NewRevision)
	if err != nil {
		// The backups may be out of reach, which is why the restore failed. The next one is as good a guess.
		slog.InfoContext(ctx, "Couldn't look for an empty backup folder", logger.Error(err))
		revision = restore.NewRevision + 1
	}
	restore.NewRevision, restore.ClusterUID = revision, cmp.Or(failedUID, restore.ClusterUID)
	r.left = append(r.left, restore)
	r.leftWhy = append(r.leftWhy, shortWhy(problem))
}

// finish is the last commit: normal settings for the restored databases, and a plan with only the
// ones that were left, which a restore in place carries on with.
func (r *databaseRestores) finish() clusterFolderChange {
	return func(ctx context.Context, clusterDir, relativeDir string, workTree *goGit.Worktree) error {
		if len(r.left) == 0 {
			return backToNormal(r.plan)(ctx, clusterDir, relativeDir, workTree)
		}
		if err := removeRecoverSettings(ctx, clusterDir, r.restored()); err != nil {
			return err
		}
		plan := r.plan
		plan.Kind, plan.Databases, plan.Volumes = string(recoverKindRestoreInPlace), r.left, nil
		return writePlan(clusterDir, plan)
	}
}

func writePlan(clusterDir string, plan recoveryPlan) error {
	rendered, err := plan.render()
	if err != nil {
		return fmt.Errorf("rendering %s: %w", recoveryPlanFile, err)
	}
	return os.WriteFile(path.Join(clusterDir, recoveryPlanFile), rendered, 0o600)
}

// endWithout ends a run that left a database, after its report: a failure, unless the operator chose to
// leave it.
func (r *databaseRestores) endWithout(ctx context.Context) {
	var names []string
	for _, restore := range r.left {
		names = append(names, restore.Instance)
	}
	message := "Not every database is back: " + strings.Join(names, " and ") + ". The report above says what to do."
	if r.yes {
		stop(ctx, message)
		return
	}
	stopWithoutReport(ctx, message)
}

// stoppedRebuildReport is for a rebuild that stops at a database.
func (r *databaseRestores) stoppedRebuildReport(instance string, problem error) string {
	restore := r.plan.Databases[r.indexOf(instance)]
	return fmt.Sprintf("Stopped at the %s database, which isn't restored: %s.\n  Its backups are untouched, in %s. "+
		"The new servers keep running. Fix the cause, then run `%s` again: it carries on from here.",
		instance, problem, restore.database.backupFolder(restore.OldRevision), rerunCommand())
}

// afterAppSync waits for the database an app of the rebuilt cluster starts on, and settles it when
// it doesn't come back. It reports whether the app has its database.
func (r *databaseRestores) afterAppSync(ctx context.Context, clusterClient client.Client, instance string) (back bool, err error) {
	index := r.indexOf(instance)
	if index < 0 {
		return true, nil
	}
	r.clusterClient = clusterClient

	problem := r.whileWorking(ctx, index, func() error {
		return waitForRestoredDatabase(ctx, clusterClient, r.plan.Databases[index])
	})
	if problem == nil {
		progress.FromCtx(ctx).Substep("The " + instance + " database is back")
		return true, nil
	}

	outcome, err := r.settle(ctx, index, problem)
	if outcome != restoreDone {
		return false, err
	}
	progress.FromCtx(ctx).Substep("The " + instance + " database is back")
	return true, giveAppNewLogin(ctx, clusterClient, r.plan.Databases[index].database)
}

// restoreGaveUp returns why Kubernetes stopped trying to restore the database, or nil.
func restoreGaveUp(ctx context.Context, clusterClient client.Client, database backedUpDatabase, clusterUID types.UID) error {
	jobs := &batchV1.JobList{}
	err := clusterClient.List(ctx, jobs, client.InNamespace(database.namespace),
		client.MatchingLabels{cnpgClusterLabel: database.clusterName()})
	if err != nil {
		slog.InfoContext(ctx, "Couldn't list the database's jobs", logger.Error(err))
		return nil
	}
	gaveUp := slices.ContainsFunc(jobs.Items, func(job batchV1.Job) bool {
		ofCluster := slices.ContainsFunc(job.OwnerReferences, func(owner metaV1.OwnerReference) bool { return owner.UID == clusterUID })
		return ofCluster && slices.ContainsFunc(job.Status.Conditions, func(condition batchV1.JobCondition) bool {
			return condition.Type == batchV1.JobFailed && condition.Status == coreV1.ConditionTrue
		})
	})
	if !gaveUp {
		return nil
	}

	why, err := lastLoggedErrorFn(ctx, database.namespace, cnpgClusterLabel+"="+database.clusterName())
	if err != nil {
		slog.InfoContext(ctx, "Couldn't read the database's logs", logger.Error(err))
	}
	if why == "" {
		return errRestoreGaveUp
	}
	return fmt.Errorf("%w: %w", errRestoreGaveUp, reasonFromLogs(why))
}

// reasonFromLogs is why a restore failed, as the database's logs say. A report that shows it
// needn't send the user to the logs as well.
type reasonFromLogs string

func (r reasonFromLogs) Error() string { return string(r) }

// cnpgPhaseUnrecoverable is the phase CNPG gives up in. CNPG 1.31 restores in the instance pod's
// init container, with no Job to fail, so the phase is the only sign.
const cnpgPhaseUnrecoverable = "Cluster is unrecoverable and needs manual intervention"

// pastBackupsEnd is what Postgres says when the restore point is after the last change the
// backups hold.
const pastBackupsEnd = "recovery ended before configured recovery target was reached"

// unrecoverable returns why CNPG gave up restoring the database, or nil.
func unrecoverable(ctx context.Context, database backedUpDatabase, phase string) error {
	if !strings.HasPrefix(phase, cnpgPhaseUnrecoverable) {
		return nil
	}
	why, err := lastLoggedErrorFn(ctx, database.namespace, cnpgClusterLabel+"="+database.clusterName())
	if err != nil {
		slog.InfoContext(ctx, "Couldn't read the database's logs", logger.Error(err))
	}
	if why == "" {
		return fmt.Errorf("%w: CNPG says %s", errRestoreGaveUp, strconv.Quote(phase))
	}
	if strings.Contains(why, pastBackupsEnd) {
		why += ". The backups may hold no change after that time: Latest restores everything they hold, so pick it"
	}
	return fmt.Errorf("%w: %w", errRestoreGaveUp, reasonFromLogs(why))
}

// waitForAppDatabases waits for the databases of the apps ClusterAid doesn't set up itself, once
// every app has synced, and starts their first new backup. It returns the one the run stops at.
func (r *databaseRestores) waitForAppDatabases(ctx context.Context, clusterClient client.Client) (instance string, err error) {
	for i := range r.plan.Databases {
		database := r.plan.Databases[i].database
		if database.App == "" {
			continue
		}
		back, err := r.afterAppSync(ctx, clusterClient, database.instance)
		if err != nil {
			return database.instance, err
		}
		if !back {
			continue
		}
		if err := createBaseBackupFn(ctx, clusterClient, database.namespace, database.instance); err != nil {
			// Its schedule takes the next one, and the database is back.
			slog.WarnContext(ctx, "Couldn't start the first backup", slog.String("database", database.instance), logger.Error(err))
		}
	}
	return "", nil
}
