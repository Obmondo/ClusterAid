// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	argoCDV1Aplha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/charmbracelet/huh"
	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"gopkg.in/yaml.v3"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// Tests replace these.
var (
	connectToRunningClusterFn = connectToRunningCluster
	readUnfinishedPlanFn      = readUnfinishedPlan
	readDatabaseInventoryFn   = func(ctx context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
		return readDatabaseInventory(ctx, databaseBucketClient(), database, revision)
	}
	backupFolderEmptyFn = func(ctx context.Context, instance string, revision int) (bool, error) {
		return backupFolderEmpty(ctx, databaseBucketClient(), instance, revision)
	}
	createBaseBackupFn = createCNPGBackup
)

// restoreInPlace restores the databases the operator picks, on the running cluster. Commit 1 puts
// their recovery settings in kubeaid-config. Then each picked database is deleted, and ArgoCD makes
// it again from its backups. Commit 2 puts kubeaid-config back to normal.
//
// A run that stops after commit 1 leaves recovery-plan.yaml in kubeaid-config, and the next one
// carries on from it.
func restoreInPlace(ctx context.Context, args RecoverClusterArgs) {
	if !args.Yes && !stdinIsTerminal() {
		stopWithoutReport(ctx, "There's no terminal to ask which databases to restore on. Nothing was changed. "+
			"Run recover in a terminal.")
		return
	}

	clusterClient, disconnect, err := connectToRunningClusterFn(ctx)
	if err != nil {
		stop(ctx, clusterNotReachedReport(err))
		return
	}
	defer disconnect()

	var unfinished *recoveryPlan
	showWhile(os.Stderr, lookingForUnfinished, func() { unfinished, err = readUnfinishedPlanFn(ctx, recoverKindRestoreInPlace) })
	if err != nil {
		stop(ctx, "Couldn't check kubeaid-config for an unfinished recovery: "+err.Error()+". Nothing was changed.")
		return
	}

	plan, refusal := planRestoreInPlace(ctx, clusterClient, unfinished, args)
	if refusal != "" {
		stop(ctx, refusal)
		return
	}

	started := time.Now()
	bar := progress.New("Restoring in place")
	defer bar.Finish()
	ctx = progress.WithBar(ctx, bar)

	if err := turnOffAutomaticSync(ctx, clusterClient, args.SkipPRWorkflow, plan); err != nil {
		stop(ctx, "Couldn't turn off the automatic sync of a picked database's app: "+err.Error()+". This run changed no database. "+
			"Check that kubeaid-config has the app's automatic sync as you want it, then run recover again.")
		return
	}

	bar.Describe("Committing the recovery settings")
	if !args.SkipPRWorkflow {
		bar.Println(os.Stderr, stopBeforeMergeNote(plan))
	}
	if err := commitToKubeAidConfigFn(ctx, args.SkipPRWorkflow, "recovery settings", recoverySettings(plan)); err != nil {
		stop(ctx, "Couldn't commit the recovery settings to kubeaid-config: "+err.Error()+". This run changed no database.")
		return
	}
	if err := raiseLocalRevisions(ctx, plan); err != nil {
		stop(ctx, "Committed the recovery settings, but couldn't raise the revisions in "+globals.GeneralConfigFilePath()+
			": "+err.Error()+". This run changed no database. Fix the file, then run recover again: it carries on from here. "+
			dontSyncNote(plan.Databases))
		return
	}

	bar.Describe("Restoring the databases")
	run := &databaseRestores{clusterClient: clusterClient, plan: plan, skipPRWorkflow: args.SkipPRWorkflow, yes: args.Yes}
	for i := range plan.Databases {
		state, err := restoreDatabaseInPlace(ctx, clusterClient, run.plan.Databases[i])
		if err != nil && state == databaseDeleting {
			state, err = run.settleInPlace(ctx, i, err)
		}
		if err != nil {
			stop(ctx, restoreStoppedReport(run.plan.Databases[i], state, err, run.plan.Databases[i+1:]))
			return
		}
	}
	plan = run.restored()
	backupNotes := startBaseBackups(ctx, clusterClient, plan)

	bar.Describe("Putting kubeaid-config back to normal")
	err = commitToKubeAidConfigFn(ctx, args.SkipPRWorkflow, "back to normal after the recovery", run.finishInPlace())
	if err != nil {
		stop(ctx, "The databases are restored and their apps are Healthy, but kubeaid-config isn't back to normal: "+
			err.Error()+". Run recover again: it carries on from here.")
		return
	}
	if err := turnAutomaticSyncBackOn(ctx, plan); err != nil {
		stop(ctx, "The databases are restored and kubeaid-config is back to normal, but the apps' automatic sync isn't "+
			"back on in ArgoCD: "+err.Error()+". Sync the root app in ArgoCD to turn it on.")
		return
	}

	bar.Finish()
	if len(run.left) > 0 {
		run.endWithout(ctx, run.leftInPlaceReport())
		return
	}
	fmt.Println(ui.RenderDoneBox("Restored in "+progress.FormatDuration(time.Since(started)),
		restoredBoxLines(plan, backupNotes)...))
}

// stopBeforeMergeNote says what to clean up when the operator stops at commit 1's pull request.
func stopBeforeMergeNote(plan recoveryPlan) string {
	note := "  If you stop before merging this pull request, close it: once it's\n" +
		"  merged, syncing " + strings.Join(planApps(plan), " or ") + " without this command spoils\n" +
		"  the new backup folder."
	if apps := automaticSyncApps(plan); len(apps) > 0 {
		note += "\n  Automatic sync of " + strings.Join(apps, " and ") + " stays off until a later\n" +
			"  restore of it finishes, or you remove\n" +
			"  spec.syncPolicy.automated.enabled from the app in kubeaid-config."
	}
	return note
}

// clusterNotReachedReport is for "Databases only" without a cluster to restore them on.
func clusterNotReachedReport(err error) string {
	why := err.Error() + "."
	fix := "connect to NetBird first if the cluster is only reachable over it, then run recover again."
	if errors.Is(err, fs.ErrNotExist) {
		why = "This machine has no kubeconfig for it: " + constants.OutputPathMainClusterKubeconfig + " doesn't exist."
		fix = "save its kubeconfig there, then run recover again."
	}
	return fmt.Sprintf("\"Databases only\" needs the running cluster, and %s can't be reached. Nothing was changed.\n  %s\n"+
		"\n  If it's running: %s\n  If it's gone:    run recover again and pick \"The whole cluster\".", clusterName(), why, fix)
}

// connectToRunningCluster checks that the cluster answers, then connects to it and its ArgoCD. The
// returned function closes the connection.
func connectToRunningCluster(ctx context.Context) (client.Client, func(), error) {
	kubeconfig := constants.OutputPathMainClusterKubeconfig
	err := checkClusterReachableOnScreen(os.Stderr, func() error {
		return kubernetes.CheckClusterReachable(ctx, kubeconfig, clusterReachableTimeout)
	})
	if err != nil {
		return nil, nil, err
	}

	utils.MustSetEnv(constants.EnvNameKubeconfig, kubeconfig)
	clusterClient, err := kubernetes.CreateKubernetesClient(ctx, kubeconfig)
	if err != nil {
		return nil, nil, err
	}
	if err := kubernetes.RecreateArgoCDApplicationClient(ctx, clusterClient); err != nil {
		return nil, nil, err
	}
	// The newest client, after any reconnect.
	return clusterClient, func() { _ = globals.ArgoCDApplicationClientCloser.Close() }, nil
}

// readUnfinishedPlan returns the plan a recovery of this kind left on kubeaid-config's default
// branch, or nil when there's none. It refuses a plan of another kind.
func readUnfinishedPlan(ctx context.Context, kind recoverKind) (*recoveryPlan, error) {
	fork := config.ParsedGeneralConfig.Forks.KubeaidConfigFork
	repo := git.CloneRepo(ctx, fork.URL, git.GetGitAuthMethod(ctx))
	return unfinishedPlanIn(repo, path.Join("k8s", fork.Directory, recoveryPlanFile), kind)
}

// unfinishedPlanIn reads the plan from HEAD's commit: after a fetch, the files on disk may be older.
func unfinishedPlanIn(repo *goGit.Repository, file string, kind recoverKind) (*recoveryPlan, error) {
	head, err := repo.Head()
	if err != nil {
		return nil, fmt.Errorf("getting the default branch: %w", err)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, fmt.Errorf("reading the default branch: %w", err)
	}
	planFile, err := commit.File(file)
	if errors.Is(err, object.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", file, err)
	}
	contents, err := planFile.Contents()
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", file, err)
	}

	plan := &recoveryPlan{}
	if err := yaml.Unmarshal([]byte(contents), plan); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", file, err)
	}
	if plan.Kind != string(kind) {
		return nil, fmt.Errorf("%s is from a %s that didn't get back to normal. Merge its last pull request, or remove the file "+
			"and the global.postgresql.recover settings in one of your own, then run recover again", file, plan.Kind)
	}
	if plan.Cluster != config.ParsedGeneralConfig.Cluster.Name {
		return nil, fmt.Errorf("%s is for the cluster %s", file, plan.Cluster)
	}
	for i, restore := range plan.Databases {
		index := slices.IndexFunc(backedUpDatabases(), func(d backedUpDatabase) bool { return d.instance == restore.Instance })
		if index < 0 {
			return nil, fmt.Errorf("%s restores %s, a database general.yaml sets up no backups for", file, restore.Instance)
		}
		plan.Databases[i].database = backedUpDatabases()[index]
	}
	return plan, nil
}

// planRestoreInPlace asks which databases to restore and to when, or whether to carry on with an
// unfinished plan, and has the operator type the cluster's name. It returns a refusal when the run
// must stop; this run has changed nothing by then.
func planRestoreInPlace(ctx context.Context, clusterClient client.Client, unfinished *recoveryPlan, args RecoverClusterArgs,
) (recoveryPlan, string) {
	if args.Yes {
		if unfinished == nil {
			failure.MarkNotAFailure()
			return recoveryPlan{}, "With --yes there's nobody to pick a database, and a restore in place leaves the ones " +
				"that aren't picked as they are. Nothing was changed. Run recover without --yes to pick."
		}
		fmt.Println(ui.RenderBox("Carrying on with an unfinished restore", ui.Accent, unfinishedBoxLines(*unfinished, args.SkipPRWorkflow)...))
		return *unfinished, ""
	}

	// The kind question has it already.
	if args.Kind != "" {
		fmt.Println(recoverHeading() + "\n")
	}

	plan, carriesOn, err := pickRestoreInPlace(ctx, clusterClient, unfinished, args.SkipPRWorkflow)
	if errors.Is(err, huh.ErrUserAborted) {
		return recoveryPlan{}, cancelledInPlace(unfinished)
	}
	if err != nil {
		return recoveryPlan{}, "Couldn't plan the restore: " + err.Error() + ". This run changed nothing."
	}
	if len(plan.Databases) == 0 {
		failure.MarkNotAFailure()
		return recoveryPlan{}, "No database was picked. Nothing was changed."
	}
	if refusal := databaseRecoveryRefusal(plan); refusal != "" {
		return recoveryPlan{}, refusal
	}

	// The box of a plan that's carried on with was shown before the question.
	if !carriesOn {
		fmt.Println(ui.RenderBox("Restore plan", ui.Accent, inPlaceBoxLines(plan, args.SkipPRWorkflow)...))
	}
	err = askInPlaceConfirm(plan)
	if errors.Is(err, huh.ErrUserAborted) {
		return recoveryPlan{}, cancelledInPlace(unfinished)
	}
	if err != nil {
		return recoveryPlan{}, "Couldn't ask to confirm the restore: " + err.Error() + ". This run changed nothing."
	}
	return plan, ""
}

func cancelledInPlace(unfinished *recoveryPlan) string {
	if unfinished != nil {
		fmt.Fprintln(os.Stderr, "  This run changed nothing; the earlier restore is still unfinished.\n  "+dontSyncNote(unfinished.Databases))
	}
	exitCancelledFn()
	return "Cancelled. This run changed nothing."
}

// pickRestoreInPlace asks for each database's restore, or carries on with the unfinished plan.
func pickRestoreInPlace(ctx context.Context, clusterClient client.Client, unfinished *recoveryPlan, skipPRWorkflow bool,
) (plan recoveryPlan, carriesOn bool, err error) {
	if unfinished != nil {
		fmt.Println(ui.RenderBox("Unfinished restore", ui.WarningColour, unfinishedBoxLines(*unfinished, skipPRWorkflow)...))
		again, err := askChooseAgain()
		if err != nil {
			return recoveryPlan{}, false, err
		}
		if !again {
			return *unfinished, true, nil
		}
	}

	plan = recoveryPlan{
		Cluster: config.ParsedGeneralConfig.Cluster.Name,
		Kind:    string(recoverKindRestoreInPlace),
		Created: time.Now().UTC().Truncate(time.Second),
	}
	databases := backedUpDatabases()
	for i, database := range databases {
		heading := databaseHeading(database, i+1, len(databases))
		restore, picked, err := pickDatabaseInPlace(ctx, clusterClient, database, earlierRestore(unfinished, database), heading)
		if err != nil {
			return recoveryPlan{}, false, err
		}
		if picked {
			plan.Databases = append(plan.Databases, restore)
		}
	}
	return plan, false, nil
}

func earlierRestore(unfinished *recoveryPlan, database backedUpDatabase) *databaseRestore {
	if unfinished == nil {
		return nil
	}
	for i := range unfinished.Databases {
		if unfinished.Databases[i].Instance == database.instance {
			return &unfinished.Databases[i]
		}
	}
	return nil
}

// pickDatabaseInPlace asks for one database. Leaving it as it is keeps the unfinished restore it's
// in, if any.
func pickDatabaseInPlace(ctx context.Context, clusterClient client.Client, database backedUpDatabase, earlier *databaseRestore,
	heading string,
) (restore databaseRestore, picked bool, err error) {
	running, err := getDatabaseCluster(ctx, clusterClient, database)
	if err != nil {
		return databaseRestore{}, false, err
	}
	runningRevision := 0
	if running != nil {
		runningRevision = backupRevision(running)
	}

	revision := databaseBackupValues(database.instance).Revision
	leave := restorePointOption("Leave as is", "", "it isn't running", restorePoint{})
	switch {
	case earlier != nil:
		// The folder the unfinished restore reads, since general.yaml already has the new one.
		revision = earlier.OldRevision
		leave = restorePointOption("Earlier choice", "", earlier.describe(), restorePoint{})

	case running != nil:
		if runningRevision != 0 && runningRevision != revision {
			return databaseRestore{}, false, fmt.Errorf("the running %s database backs up to revision-%d, but %s says "+
				"revision-%d. Set cloud.disasterRecovery.databaseBackups.revisions.%s to %d there, then run recover again",
				database.instance, runningRevision, globals.GeneralConfigFilePath(), revision, database.instance, runningRevision)
		}
		leave = restorePointOption("Leave as is", "", "it keeps running", restorePoint{})
	}

	var inventory databaseInventory
	showWhile(os.Stderr, readingDatabaseBackups, func() { inventory, err = readDatabaseInventoryFn(ctx, database, revision) })
	if err != nil {
		return databaseRestore{}, false, fmt.Errorf("reading the database backups: %w", err)
	}
	restore, picked, err = askInPlaceRestore(inventory, leave, heading)
	if err != nil {
		return databaseRestore{}, false, err
	}
	if !picked {
		if earlier == nil {
			return databaseRestore{}, false, nil
		}
		return *earlier, true, nil
	}

	restore.OldRevision = revision
	restore.NewRevision, err = nextEmptyRevision(ctx, database.instance, max(revision, runningRevision))
	if err != nil {
		return databaseRestore{}, false, err
	}
	if running != nil {
		restore.ClusterUID = running.GetUID()
	}
	automatic, err := appSyncsAutomaticallyFn(ctx, clusterClient, databaseApp(database))
	if err != nil {
		return databaseRestore{}, false, err
	}
	turnedOff, err := appHasAnnotationFn(ctx, clusterClient, databaseApp(database), automaticSyncOffAnnotation)
	if err != nil {
		return databaseRestore{}, false, err
	}
	restore.AutomaticSync = automatic || turnedOff
	return restore, true, nil
}

// maxRevisionsTried stops the search for an empty folder on a store that lists something for all.
const maxRevisionsTried = 100

// nextEmptyRevision is the first empty backup folder after a revision. An earlier restore may have
// written to the very next one.
func nextEmptyRevision(ctx context.Context, instance string, after int) (int, error) {
	for revision := after + 1; revision <= after+maxRevisionsTried; revision++ {
		empty, err := backupFolderEmptyFn(ctx, instance, revision)
		if err != nil {
			return 0, err
		}
		if empty {
			return revision, nil
		}
	}
	return 0, fmt.Errorf("found no empty backup folder for %s after revision-%d", instance, after)
}

// askInPlaceRestore is the per-database screen: the restore points, after leaving it as it is.
// Tests replace it.
var askInPlaceRestore = func(inventory databaseInventory, leave huh.Option[restorePoint], heading string) (databaseRestore, bool, error) {
	fmt.Println(heading)

	var picked restorePoint
	question := inPlaceQuestion(inventory, leave, time.Now(), &picked)
	if err := ui.NewForm(huh.NewGroup(question)).Run(); err != nil {
		return databaseRestore{}, false, err
	}
	if picked == (restorePoint{}) {
		fmt.Print("  ✓ not changed\n\n")
		return databaseRestore{}, false, nil
	}
	restore, err := restoreTo(inventory, picked)
	if err != nil {
		return databaseRestore{}, false, err
	}
	fmt.Println("  ✓ " + restore.describe() + "\n")
	return restore, true, nil
}

func inPlaceQuestion(inventory databaseInventory, leave huh.Option[restorePoint], now time.Time, picked *restorePoint,
) *huh.Select[restorePoint] {
	options := append([]huh.Option[restorePoint]{leave}, restorePointOptions(inventory, now)...)
	return restorePointList(inventory, options, picked)
}

// askChooseAgain asks what to do with an unfinished restore. Tests replace it.
var askChooseAgain = func() (bool, error) {
	again := false
	err := ui.NewForm(huh.NewGroup(chooseAgainQuestion(&again))).Run()
	return again, err
}

func chooseAgainQuestion(again *bool) *huh.Select[bool] {
	return huh.NewSelect[bool]().
		Title("An earlier restore didn't finish. What now?").
		Options(
			huh.NewOption("Carry on with it", false),
			huh.NewOption("Choose the restore points again", true),
		).
		Value(again)
}

// askInPlaceConfirm is the confirm before a restore in place starts. Tests replace it.
var askInPlaceConfirm = func(plan recoveryPlan) error {
	return ui.NewForm(huh.NewGroup(inPlaceConfirmInput(plan.Cluster))).Run()
}

func inPlaceConfirmInput(clusterName string) *huh.Input {
	return typedClusterNameInput(clusterName, "Type "+clusterName+" to start")
}

func planApps(plan recoveryPlan) []string {
	var apps []string
	for _, restore := range plan.Databases {
		apps = append(apps, databaseApp(restore.database))
	}
	return apps
}

// inPlaceBoxWidth is how wide the lines in a restore in place's boxes get, to fit 68 columns.
const inPlaceBoxWidth = 64

func inPlaceField(label, value string) string {
	width := inPlaceBoxWidth
	if terminal := ui.BoxContentWidth(); terminal > 0 {
		width = min(width, terminal)
	}
	return ui.Hang(ui.Field(label, 11, ""), value, width)
}

// title is the database's app, as people write it.
func (d backedUpDatabase) title() string {
	if d.instance == constants.PostgresInstanceNetBird {
		return "NetBird"
	}
	return "Keycloak"
}

func planTitles(plan recoveryPlan) string {
	var titles []string
	for _, restore := range plan.Databases {
		titles = append(titles, restore.database.title())
	}
	return strings.Join(titles, " and ")
}

// databaseBoxLines says what happens to each database, those left alone included.
func databaseBoxLines(plan recoveryPlan, second func(databaseRestore) string) []string {
	var lines []string
	for _, database := range backedUpDatabases() {
		label := strings.ToUpper(database.instance)
		restore := earlierRestore(&plan, database)
		if restore == nil {
			lines = append(lines, inPlaceField(label, "left as is"))
			continue
		}
		lines = append(lines, inPlaceField(label, restore.describe()))
		if text := second(*restore); text != "" {
			lines = append(lines, inPlaceField("", text))
		}
	}
	return lines
}

// loss is what a restore loses besides what describe says.
func (r databaseRestore) loss() string {
	switch r.Restore {
	case restoreLatest:
		if r.beforeGap {
			return "loses everything after that"
		}
		return "loses what isn't in the backups yet"
	case restoreAtTime:
		return "loses everything after that"
	case restoreEmpty:
	}
	return ""
}

// inPlaceBoxLines is a restore in place's plan, as the box before the confirm shows it.
func inPlaceBoxLines(plan recoveryPlan, skipPRWorkflow bool) []string {
	deletes := "both databases and their disks, never a backup"
	if len(plan.Databases) == 1 {
		deletes = planTitles(plan) + "'s database and disks, never a backup"
	}
	commits := 2
	if len(automaticSyncApps(plan)) > 0 {
		commits++
	}
	return restoreBoxLines(plan, deletes, commits, skipPRWorkflow)
}

// unfinishedBoxLines is inPlaceBoxLines for a plan an earlier run left, which may have deleted some
// of its databases already. Its recovery settings are merged, so one commit is left.
func unfinishedBoxLines(plan recoveryPlan, skipPRWorkflow bool) []string {
	return restoreBoxLines(plan, "what the earlier run didn't, never a backup", 1, skipPRWorkflow)
}

func restoreBoxLines(plan recoveryPlan, deletes string, commits int, skipPRWorkflow bool) []string {
	lines := append(databaseBoxLines(plan, databaseRestore.loss), "",
		inPlaceField("Down", planTitles(plan)+", until the restore is done"))
	// Without Keycloak nobody can log in to NetBird, so either one can cut devices off.
	if config.VPNClusterEnabled() {
		lines = append(lines, inPlaceField("Access",
			ui.Warning("NetBird may not connect devices meanwhile: have another way in to the cluster")))
	}
	merges := pluralize(commits, "pull request")
	if skipPRWorkflow {
		merges = "none: " + pluralize(commits, "commit") + " pushed to the default branch"
	}
	return append(lines, inPlaceField("Deletes", deletes), inPlaceField("Merges", merges))
}

// automaticSyncOffAnnotation marks an App whose automatic sync recover turned off, so a later run
// turns it back on, but leaves one the operator turned off alone.
const automaticSyncOffAnnotation = "clusteraid.obmondo.com/automatic-sync-off-by-recover"

// appManifestFile is the App itself in the cluster's folder, where its automatic sync is set.
func appManifestFile(app string) string {
	return "argocd-apps/templates/" + app + ".yaml"
}

const (
	automaticSyncOff = `.spec.syncPolicy.automated.enabled = false | .metadata.annotations["` + automaticSyncOffAnnotation + `"] = "true"`
	automaticSyncOn  = `del(.spec.syncPolicy.automated.enabled) | del(.metadata.annotations["` + automaticSyncOffAnnotation + `"])` +
		` | del(.metadata.annotations | select(length == 0))`
)

// turnOffAutomaticSync turns off the automatic sync of the plan's Apps, in a commit of its own:
// commit 1 would otherwise reach a running database, which would write into its new backup folder.
func turnOffAutomaticSync(ctx context.Context, clusterClient client.Client, skipPRWorkflow bool, plan recoveryPlan) error {
	var automatic []string
	for _, app := range planApps(plan) {
		on, err := appSyncsAutomaticallyFn(ctx, clusterClient, app)
		if err != nil {
			return err
		}
		if on {
			automatic = append(automatic, app)
		}
	}
	if len(automatic) == 0 {
		return nil
	}

	progress.FromCtx(ctx).Describe("Turning off automatic sync")
	err := commitToKubeAidConfigFn(ctx, skipPRWorkflow, "automatic sync off during the recovery",
		func(ctx context.Context, clusterDir, _ string, _ *goGit.Worktree) error {
			for _, app := range automatic {
				file := path.Join(clusterDir, appManifestFile(app))
				if _, err := os.Stat(file); err != nil {
					return fmt.Errorf("finding the %s app in kubeaid-config: %w", app, err)
				}
				if err := yqEdit(ctx, file, automaticSyncOff); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		return err
	}

	if err := syncApplications(ctx, automatic); err != nil {
		return err
	}
	return waitFor(ctx, gitChangeSeenTimeout, func(ctx context.Context) (bool, error) {
		for _, app := range automatic {
			on, err := appSyncsAutomaticallyFn(ctx, clusterClient, app)
			if err != nil {
				return false, err
			}
			if on {
				return false, fmt.Errorf("ArgoCD still syncs the %s app automatically", app)
			}
		}
		return true, nil
	})
}

// syncApplications syncs only these Applications of the root App.
func syncApplications(ctx context.Context, apps []string) error {
	var resources []*argoCDV1Aplha1.SyncOperationResource
	for _, app := range apps {
		resources = append(resources, &argoCDV1Aplha1.SyncOperationResource{
			Group: argoCDV1Aplha1.ApplicationSchemaGroupVersionKind.Group, Kind: "Application", Name: app,
		})
	}
	if err := syncArgoCDAppFn(ctx, constants.ArgoCDAppRoot, resources); err != nil {
		return fmt.Errorf("syncing the root app: %w", err)
	}
	return nil
}

func automaticSyncApps(plan recoveryPlan) []string {
	var apps []string
	for _, restore := range plan.Databases {
		if restore.AutomaticSync {
			apps = append(apps, databaseApp(restore.database))
		}
	}
	return apps
}

// finishInPlace is commit 2: the automatic sync that was turned off goes back on for the apps whose
// database is restored, along with finish.
func (r *databaseRestores) finishInPlace() clusterFolderChange {
	return func(ctx context.Context, clusterDir, relativeDir string, workTree *goGit.Worktree) error {
		for _, app := range automaticSyncApps(r.restored()) {
			if err := yqEdit(ctx, path.Join(clusterDir, appManifestFile(app)), automaticSyncOn); err != nil {
				return err
			}
		}
		return r.finish()(ctx, clusterDir, relativeDir, workTree)
	}
}

// settleInPlace settles a database that didn't come back, then starts its app on it.
func (r *databaseRestores) settleInPlace(ctx context.Context, index int, problem error) (databaseState, error) {
	outcome, err := r.settle(ctx, index, problem)
	if err != nil || outcome == restoreLeft {
		return databaseDeleting, err
	}
	database := r.plan.Databases[index].database
	bar := progress.FromCtx(ctx)
	bar.Substep("Restored the " + database.instance + " database")
	release := bar.InProgress("Starting " + databaseApp(database) + " on the restored database")
	defer release()
	return databaseBack, startAppOnRestoredDatabase(ctx, r.clusterClient, database)
}

func turnAutomaticSyncBackOn(ctx context.Context, plan recoveryPlan) error {
	apps := automaticSyncApps(plan)
	if len(apps) == 0 {
		return nil
	}
	return syncApplications(ctx, apps)
}

// startBaseBackups starts a base backup of each restored database. Its new folder is empty, so
// until one finishes there's nothing to restore from but the old folder. It returns, by database,
// how that went.
func startBaseBackups(ctx context.Context, clusterClient client.Client, plan recoveryPlan) map[string]string {
	notes := map[string]string{}
	for _, restore := range plan.Databases {
		notes[restore.Instance] = "its first new backup has started"
		if err := createBaseBackupFn(ctx, clusterClient, restore.database.namespace, restore.Instance); err != nil {
			notes[restore.Instance] = ui.Warning("couldn't start a new backup, so take one yourself: " + err.Error())
		}
	}
	return notes
}

func restoredBoxLines(plan recoveryPlan, backupNotes map[string]string) []string {
	lines := databaseBoxLines(plan, func(restore databaseRestore) string { return backupNotes[restore.Instance] })
	return append(lines, "",
		inPlaceField("Backups", "not proven yet: check with `clusteraid backup status`"),
		inPlaceField("Sync", planTitles(plan)+" may show OutOfSync in ArgoCD until you sync"))
}

// restoreStoppedReport says what state a failed restore left, and what to do.
func restoreStoppedReport(failed databaseRestore, state databaseState, err error, waiting []databaseRestore) string {
	instance, app := failed.Instance, databaseApp(failed.database)
	report := &strings.Builder{}
	switch state {
	case databaseUntouched:
		fmt.Fprintf(report, "Didn't restore the %s database: %s.\n  It wasn't deleted, and still runs.", instance, err)
	case databaseDeleting:
		fmt.Fprintf(report, "The %s database isn't restored: %s.\n  %s is down: its old database is deleted, or being deleted. "+
			"Its backups are untouched, in %s.", instance, err, app, backupFolder(instance, failed.OldRevision))
	case databaseBack:
		fmt.Fprintf(report, "The %s database is restored, but its app isn't running on it yet: %s.", instance, err)
	}

	for _, restore := range waiting {
		fmt.Fprintf(report, "\n  The %s database hasn't been looked at in this run.", restore.Instance)
	}
	fmt.Fprintf(report, "\n  kubeaid-config still has the recovery settings. Fix the cause, then run `%s` again and pick "+
		"\"Databases only\": it carries on from here, or lets you choose the restore points again.", rerunCommand())

	unsafe := waiting
	if state == databaseUntouched {
		unsafe = append([]databaseRestore{failed}, waiting...)
	}
	if len(unsafe) > 0 {
		report.WriteString("\n  " + dontSyncNote(unsafe))
	}
	return report.String()
}

// dontSyncNote warns about the window between commit 1 and the delete.
func dontSyncNote(restores []databaseRestore) string {
	return "Until then, don't sync " + strings.Join(planApps(recoveryPlan{Databases: restores}), " or ") +
		" in ArgoCD: a database that isn't deleted yet would write into its new backup folder and spoil it."
}
