// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/charmbracelet/huh"
	"golang.org/x/term"
	"sigs.k8s.io/controller-runtime/pkg/client"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/cloud/azure"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// RecoverClusterArgs are recover's flags.
type RecoverClusterArgs struct {
	// The k3d cluster's name, from --management-cluster-name.
	ManagementClusterName string

	// What to recover, from --kind. Empty asks, or with Yes, means disaster recovery.
	Kind string

	SkipPRWorkflow bool

	// Restore the latest backups in a rebuild, and delete what the run leaves on this machine, without
	// asking, from --yes. It confirms no recovery.
	Yes bool
}

var (
	readSealedSecretsKeyBackupsFn = ReadSealedSecretsKeyBackups
	bootstrapClusterFn            = BootstrapCluster
	restoreDisksFn                = kubernetes.RestoreDisks
	takeDatabaseInventoryFn       = func(ctx context.Context) ([]databaseInventory, error) {
		return takeDatabaseInventory(ctx, databaseBucketClient(backedUpDatabase{}))
	}
	stdinIsTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }
)

// What recover says while it reads, which can take a while.
const (
	lookingForUnfinished   = "Looking for an unfinished recovery in kubeaid-config"
	readingKeyBackups      = "Reading the sealed-secrets key backups"
	readingDatabaseBackups = "Reading the database backups"
	readingClusterFolder   = "Reading the cluster's folder in kubeaid-config"
)

// RecoverCluster asks what to recover, unless a flag says, and runs that kind. However the run
// ends, it lists what it left on this machine and offers to delete it.
func RecoverCluster(ctx context.Context, args RecoverClusterArgs) {
	leftovers := newRecoverLeftovers(args.ManagementClusterName, newConsent(args.Yes))
	offerToDeleteLeftovers := func() { leftovers.offerToDelete(ctx) }
	failure.BeforeExit(offerToDeleteLeftovers)
	// On Ctrl+C the run's work may still be going: nothing is asked or deleted, and it ends at once.
	stopListening := sync.OnceFunc(onInterruptFn(func() {
		// The spinner would draw over what follows.
		progress.StopActive()
		leftovers.stopped.Store(true)
		offerToDeleteLeftovers()
		if globals.CommandPath != "" {
			fmt.Fprintf(os.Stderr, "  To carry on, run `%s` again.%s\n", rerunCommand(), interruptNote())
		}
	}))
	defer stopListening()
	defer offerToDeleteLeftovers()

	kind, refusal := chooseRecoverKind(ctx, args)
	if refusal != "" {
		stopWithoutReport(ctx, refusal)
		return
	}
	// "Run it again" must pick the same kind, on the same config, the same way.
	globals.CommandPath = recoverRerunCommand(globals.ConfigsDirectory, clusterName(), kind, args.SkipPRWorkflow,
		args.ManagementClusterName)
	switch kind {
	case recoverKindRestoreInPlace:
		// This run makes no k3d cluster, and one that's here may still manage the running cluster.
		leftovers.keepManagementCluster = true
		restoreInPlace(ctx, args)

	case recoverKindControlPlane:
		// This run makes nothing on this machine.
		leftovers.keepAll = true
		recoverControlPlane(ctx, args)

	case recoverKindDrill:
		// A drill cleans up after itself, on Ctrl+C too. What's here besides belongs to the live cluster.
		leftovers.keepAll = true
		stopListening()
		runDrill(ctx, drillArgs{managementClusterName: args.ManagementClusterName, yes: args.Yes})

	case recoverKindDisasterRecovery:
		recoverFromDisaster(ctx, args)
	}
}

// recoverFromDisaster rebuilds the cluster from its backups. It reads the sealed-secrets keys into
// memory, asks how to restore the disks and each database, and commits the recovery settings to kubeaid-config.
// Then it bootstraps the cluster with the keys, restores the disks from the picked Velero backup before
// the apps start, and once they're up, commits kubeaid-config back to normal.
func recoverFromDisaster(ctx context.Context, args RecoverClusterArgs) {
	if refusal := recoverRefusal(); refusal != "" {
		stopWithoutReport(ctx, refusal)
		return
	}
	if err := checkKubeAidVersion(ctx, config.ParsedGeneralConfig.Forks.KubeaidFork.Version); err != nil {
		stop(ctx, err.Error())
		return
	}
	// Every rebuild is confirmed by typing the cluster's name, so without a terminal it can't start:
	// say so before the lock is written or a backup read.
	if !stdinIsTerminal() {
		stopWithoutReport(ctx, noTerminalToConfirm)
		return
	}

	lock, refusal := takeRecoveryLock(ctx, recoverKindDisasterRecovery, !args.Yes && stdinIsTerminal())
	defer lock.leave(ctx)
	if refusal != "" {
		stopWithoutReport(ctx, refusal)
		return
	}

	unfinished, refusal := unfinishedRebuild(ctx, !args.Yes && stdinIsTerminal())
	if refusal != "" {
		stop(ctx, refusal)
		return
	}
	// Once the recovery settings are merged, the servers there may be the new ones.
	if unfinished == nil {
		progress.While(os.Stderr, "Checking that the old servers are off", func() { refusal = oldServersRefusal(ctx) })
		if refusal != "" {
			stopWithoutReport(ctx, refusal)
			return
		}
	}

	backups, refusal := keyBackupsToRestore(ctx)
	if refusal != "" {
		stop(ctx, refusal)
		return
	}

	plan, scope, refusal := planRecovery(ctx, args, backups, unfinished)
	if refusal != "" {
		stop(ctx, refusal)
		return
	}

	bootstrapArgs := BootstrapClusterArgs{
		CreateDevEnvArgs: &CreateDevEnvArgs{
			ManagementClusterName:    args.ManagementClusterName,
			SkipMonitoringSetup:      false,
			SkipPRWorkflow:           args.SkipPRWorkflow,
			IsPartOfDisasterRecovery: true,
			SealedSecretsKeyBackups:  backups,
		},
		SkipClusterctlMove: false,
	}
	bootstrapArgs.BeforeAppSync = func(ctx context.Context, clusterClient client.Client) {
		if err := prepareForApps(ctx, clusterClient, &scope, plan); err != nil {
			stop(ctx, stoppedBeforeAppsReport(err))
		}
	}

	bootstrapArgs.AppSteps = scope.dumpSteps

	started := time.Now()
	run := &databaseRestores{plan: plan, skipPRWorkflow: args.SkipPRWorkflow, yes: args.Yes, carriesOn: unfinished != nil}
	if len(scope.bareMetal.all()) > 0 {
		lock.startsChanging()
	}
	settings, changed, refusal := prepareServers(ctx, scope.bareMetal, recoverySettings(plan))
	if refusal != "" {
		stop(ctx, refusal)
		return
	}
	// On bare metal, the plan in git also says that the old servers are stopped already.
	if plan.hasSettings() || config.UsingHetznerBareMetal() {
		if err := commitToKubeAidConfigFn(ctx, args.SkipPRWorkflow, "recovery settings", settings); err != nil {
			stop(ctx, "Couldn't commit the recovery settings to kubeaid-config: "+err.Error()+". "+changed)
			return
		}
		lock.startsChanging()
		if err := raiseLocalRevisions(ctx, plan); err != nil {
			stop(ctx, "Committed the recovery settings, but couldn't raise the revisions in "+
				globals.GeneralConfigFilePath()+": "+err.Error())
			return
		}
		bootstrapArgs.AfterAppsUp = func(ctx context.Context) {
			err := commitToKubeAidConfigFn(ctx, args.SkipPRWorkflow, "back to normal after the recovery", run.finish())
			if err != nil {
				stop(ctx, notBackToNormalReport(run, lock, err))
				return
			}
			lock.release(ctx)
		}
	}
	run.waitDuring(&bootstrapArgs)

	bootstrapArgs.ShowResult = func(ctx context.Context, keycloakAdminPassword string) {
		took, gitHubApp := time.Since(started), githubAppStep(ctx)
		showReport(ctx, keycloakAdminPassword, func(password string) recoveryReport {
			report := rebuildReport(scope, run, took, password)
			if report.complete {
				report.steps = append(report.steps, gitHubApp...)
			}
			return report
		})
	}

	// Bootstrap the new cluster, putting the keys in before the sealed-secrets controller starts.
	lock.startsChanging()
	bootstrapClusterFn(ctx, bootstrapArgs)
	lock.release(ctx)
	if scope.dumpsLeft() {
		slog.WarnContext(ctx, "Rebuilt the cluster, but not every database was loaded from its backup")
	}
	if len(run.left) > 0 {
		bootstrapArgs.ShowResult(ctx, "")
		run.endWithout(ctx)
		return
	}

	slog.InfoContext(ctx, "Cluster recovered successfully 🎊")
}

// waitDuring has the bootstrap wait for the databases the run restores.
func (r *databaseRestores) waitDuring(bootstrapArgs *BootstrapClusterArgs) {
	if len(r.plan.Databases) == 0 {
		return
	}
	bootstrapArgs.AfterAppSync = func(ctx context.Context, clusterClient client.Client) {
		if instance, err := r.waitForAppDatabases(ctx, clusterClient); err != nil {
			stop(ctx, r.stoppedRebuildReport(instance, err))
		}
	}
	bootstrapArgs.WaitForDatabase = func(ctx context.Context, clusterClient client.Client, instance string) (bool, error) {
		back, err := r.afterAppSync(ctx, clusterClient, instance)
		if err != nil {
			stop(ctx, r.stoppedRebuildReport(instance, err))
		}
		return back, err
	}
}

// keyBackupsToRestore reads the sealed-secrets key backups, or returns why the rebuild can't go on.
func keyBackupsToRestore(ctx context.Context) (backups []kubernetes.SealedSecretsKeyBackup, refusal string) {
	var err error
	progress.While(os.Stderr, readingKeyBackups, func() { backups, err = readSealedSecretsKeyBackupsFn(ctx) })
	if err != nil {
		return nil, "Couldn't read the sealed-secrets key backups: " + err.Error() + ". Nothing was changed."
	}
	if len(backups) == 0 {
		bucket := config.ParsedGeneralConfig.Cloud.DisasterRecovery.SealedSecretsBackups.BucketName
		return nil, fmt.Sprintf("The sealed-secrets bucket %s holds no key backups (*.gz at its top level), "+
			"so the cluster's SealedSecrets couldn't be decrypted. Nothing was changed.", bucket) + KeyBackupFolderHint(ctx)
	}
	return backups, ""
}

// KeyBackupFolderHint is for a sealed-secrets bucket with no key backups at its top level: the
// folders they may be in instead, on a line of its own, or "".
func KeyBackupFolderHint(ctx context.Context) string {
	folders, err := keyBackupFoldersFn(ctx)
	if err != nil || len(folders) == 0 {
		return ""
	}
	bucket := config.ParsedGeneralConfig.Cloud.DisasterRecovery.SealedSecretsBackups.BucketName
	return fmt.Sprintf("\n  It has %s: %s. If the key backups are in one, give it in "+
		"cloud.disasterRecovery.sealedSecretsBackups.bucketName, such as %s, and run recover again.",
		pluralize(len(folders), "folder"), strings.Join(folders, ", "), path.Join(bucket, folders[0]))
}

// keyBackupFolders lists the folders at the top of the sealed-secrets bucket, where the key backups
// may be instead. Tests replace it.
var keyBackupFoldersFn = func(ctx context.Context) ([]string, error) {
	// On AWS and Azure, ClusterAid makes the bucket, and the key backups are at its top level.
	if globals.CloudProviderName == constants.CloudProviderAzure || globals.CloudProviderName == constants.CloudProviderAWS {
		return nil, nil
	}
	client, err := sealedSecretsBucketClient(ctx)
	if err != nil {
		return nil, err
	}
	return awsServices.TopLevelFolders(ctx, client, config.ParsedGeneralConfig.Cloud.DisasterRecovery.SealedSecretsBackups.BucketName)
}

const noTerminalToConfirm = "There's no terminal to confirm the recovery on. Nothing was changed. Run recover in a terminal."

// addAppBackups adds the backups of the apps' own databases: their inventories, unless an
// unfinished rebuild already picked, and their dumps.
func (f *clusterFolder) addAppBackups(
	ctx context.Context, inventories []databaseInventory, canAsk bool, unfinished *recoveryPlan,
) ([]databaseInventory, error) {
	if unfinished == nil {
		var err error
		if inventories, err = f.addAppInventories(ctx, inventories, canAsk); err != nil {
			return inventories, err
		}
	}
	return inventories, f.addDumps(ctx, canAsk, unfinished.began())
}

// planRecovery shows where everything comes back from, asks how to restore the disks and each
// database the backups buckets hold, shows the plan and has the operator type the cluster's name, with
// --yes too. With an unfinished rebuild's plan, it shows that one and asks nothing else. It returns a
// refusal when the run must stop; this run has changed nothing by then.
func planRecovery(
	ctx context.Context, args RecoverClusterArgs, keyBackups []kubernetes.SealedSecretsKeyBackup, unfinished *recoveryPlan,
) (recoveryPlan, recoveryScope, string) {
	var inventories []databaseInventory
	var err error
	if unfinished == nil && len(backedUpDatabases()) > 0 {
		progress.While(os.Stderr, readingDatabaseBackups, func() { inventories, err = takeDatabaseInventoryFn(ctx) })
		if err != nil {
			return recoveryPlan{}, recoveryScope{}, "Couldn't read the database backups: " + err.Error() + ". Nothing was changed."
		}
	}
	var folder clusterFolder
	progress.While(os.Stderr, readingClusterFolder, func() { folder, err = readClusterFolderFn(ctx) })
	if err != nil {
		return recoveryPlan{}, recoveryScope{}, "Couldn't read the cluster's folder in kubeaid-config: " + err.Error() + ". Nothing was changed."
	}

	inventories, err = folder.addAppBackups(ctx, inventories, !args.Yes, unfinished)
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return recoveryPlan{}, recoveryScope{}, cancelledUnchanged
	}
	if err != nil {
		return recoveryPlan{}, recoveryScope{}, "Couldn't read the apps' database backups: " + err.Error() + ". Nothing was changed." +
			unreachableNextStep(err)
	}

	// --yes means the latest backups, which this KubeAid can't restore. Asked, the operator can
	// start the databases empty instead.
	if args.Yes && slices.ContainsFunc(inventories, func(inventory databaseInventory) bool { return len(inventory.BaseBackups) > 0 }) {
		if refusal := oldKubeAidRefusal(", or run recover without --yes and start the databases empty"); refusal != "" {
			failure.MarkNotAFailure()
			return recoveryPlan{}, recoveryScope{}, strings.ToUpper(refusal[:1]) + refusal[1:] + "."
		}
	}

	secrets, refusal := checkBackups(args, folder, keyBackups, inventories, unfinished != nil)
	if refusal != "" {
		return recoveryPlan{}, recoveryScope{}, refusal
	}

	scope := newRecoveryScope(keyBackups, inventories, folder)
	scope.secrets = secrets
	if unfinished == nil && config.UsingHetznerBareMetal() {
		if refusal := wipeRefusal(ctx, args); refusal != "" {
			return recoveryPlan{}, recoveryScope{}, refusal
		}
		progress.While(os.Stderr, "Looking up the servers in Hetzner Robot",
			func() { scope.bareMetal, refusal = findBareMetalServers(folder.bareMetal) })
		if refusal != "" {
			return recoveryPlan{}, recoveryScope{}, refusal
		}
	}
	var plan recoveryPlan
	title := "Recovery plan: rebuild " + config.ParsedGeneralConfig.Cluster.Name
	if unfinished != nil {
		plan, scope.settingsMerged = *unfinished, true
		title = "Carrying on with the recovery planned on " + shortTime(plan.Created) + " UTC"
		refusal = unfinishedVolumesRefusal(ctx, scope.velero, plan)
	} else {
		refusal = scope.readVolumeBackups(ctx)
	}
	if refusal != "" {
		return recoveryPlan{}, recoveryScope{}, refusal
	}
	if unfinished == nil {
		scope.printOverview()
		plan, err = askRecoveryPlan(ctx, &scope, inventories, args.Yes)
	}
	if plan.Volumes != nil {
		scope.volumes = plan.Volumes.Backup != ""
	}
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return recoveryPlan{}, recoveryScope{}, cancelledUnchanged
	}
	if err != nil {
		return recoveryPlan{}, recoveryScope{}, "Couldn't plan the recovery: " + err.Error() + ". Nothing was changed."
	}
	if refusal := databaseRecoveryRefusal(plan); refusal != "" {
		return recoveryPlan{}, recoveryScope{}, refusal
	}

	fmt.Println(ui.RenderBox(title, ui.Accent,
		scope.planLines(plan, args.SkipPRWorkflow, time.Now(), ui.BoxContentWidth())...))
	err = askTypedClusterName(plan.Cluster)
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return recoveryPlan{}, recoveryScope{}, cancelledUnchanged
	}
	if err != nil {
		return recoveryPlan{}, recoveryScope{}, "Couldn't ask to confirm the recovery: " + err.Error() + ". Nothing was changed."
	}
	return plan, scope, ""
}

// askRecoveryPlan asks which backup the disks come from, then how to restore each database.
func askRecoveryPlan(ctx context.Context, scope *recoveryScope, inventories []databaseInventory, yes bool) (recoveryPlan, error) {
	volumes, err := newVolumeRestore(ctx, scope, yes)
	if err != nil {
		return recoveryPlan{}, err
	}
	plan, err := newRecoveryPlan(inventories, yes)
	plan.Volumes = volumes
	for _, dump := range scope.dumps {
		plan.Dumps = append(plan.Dumps, dump.name)
	}
	return plan, err
}

// recoverRefusal says why disaster recovery can't run on this cluster's provider, or "" when it can.
func recoverRefusal() string {
	if config.AKSEnabled() {
		return "An AKS cluster can't be rebuilt from backups: ClusterAid can't set them up on AKS yet, so there are none. " +
			"That's planned. Nothing was changed. `clusteraid cluster bootstrap` makes a new cluster with the apps in " +
			"kubeaid-config, without their data."
	}

	switch globals.CloudProviderName {
	case constants.CloudProviderAWS, constants.CloudProviderAzure, constants.CloudProviderHetzner:
		return disasterRecoveryConfigRefusal()

	case constants.CloudProviderLocal:
		if localRecoverAllowed() {
			return disasterRecoveryConfigRefusal()
		}
	}

	return fmt.Sprintf("`cluster recover` doesn't support %s clusters: it restores from "+
		"the disaster-recovery backups that clusteraid sets up only on AWS and Azure.",
		globals.CloudProviderName,
	)
}

func hetznerMode() string {
	if hetznerConfig := config.ParsedGeneralConfig.Cloud.Hetzner; hetznerConfig != nil && hetznerConfig.Mode != "" {
		return hetznerConfig.Mode
	}
	return constants.HetznerModeHCloud
}

func disasterRecoveryConfigRefusal() string {
	if config.ParsedGeneralConfig.Cloud.DisasterRecovery == nil {
		return noBackupSettings() + ", so there are no backups to rebuild it from. Nothing was changed."
	}
	return ""
}

// ReadSealedSecretsKeyBackups reads the key backups the sealed-secrets backup CronJob wrote, the
// top-level *.gz objects of the sealed-secrets bucket, into memory. Each holds Secrets, one per
// sealed-secrets key. They're never written to a file.
func ReadSealedSecretsKeyBackups(ctx context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
	bucket := config.ParsedGeneralConfig.Cloud.DisasterRecovery.SealedSecretsBackups.BucketName

	objects, err := readTopLevelGzipped(ctx, bucket)
	if err != nil {
		return nil, err
	}

	backups := make([]kubernetes.SealedSecretsKeyBackup, 0, len(objects))
	for _, object := range objects {
		backups = append(backups, kubernetes.SealedSecretsKeyBackup{Name: object.Name, Content: object.Content, Taken: object.Modified})
	}
	return backups, nil
}

// readTopLevelGzipped reads the bucket's top-level *.gz objects into memory: from Azure Blob
// Storage on Azure, which doesn't speak the S3 API, and from an S3 store everywhere else.
func readTopLevelGzipped(ctx context.Context, bucket string) ([]objectstore.GzippedObject, error) {
	if globals.CloudProviderName == constants.CloudProviderAzure {
		credentials, err := azure.GetClientSecretCredentials()
		if err != nil {
			return nil, fmt.Errorf("getting Azure client secret credentials: %w", err)
		}
		blobClient, err := azblob.NewClient(azure.GetStorageAccountURL(), credentials, nil)
		if err != nil {
			return nil, fmt.Errorf("creating Azure Blob client: %w", err)
		}
		return azure.ReadTopLevelGzippedBlobs(ctx, blobClient, bucket)
	}

	client, err := sealedSecretsBucketClient(ctx)
	if err != nil {
		return nil, err
	}
	return awsServices.ReadTopLevelGzippedObjects(ctx, client, bucket)
}

// sealedSecretsBucketClient reaches the sealed-secrets bucket on any S3 store with the keys in
// secrets.yaml. On AWS without such keys, it falls back to the AWS SDK's own credentials.
func sealedSecretsBucketClient(ctx context.Context) (awsServices.S3API, error) {
	disasterRecovery := config.ParsedGeneralConfig.Cloud.DisasterRecovery

	if keys := sealedSecretsBucketKeys(); keys != nil {
		return awsServices.NewS3Client(awsServices.S3Location{
			Endpoint:        disasterRecovery.SealedSecretsBackups.Endpoint,
			Region:          disasterRecovery.SealedSecretsBackups.Region,
			AccessKeyID:     keys.AccessKeyID,
			SecretAccessKey: keys.SecretAccessKey,
		}), nil
	}

	if globals.CloudProviderName != constants.CloudProviderAWS {
		return nil, errors.New("secrets.yaml has no disasterRecovery.sealedSecretsBackups keys for the sealed-secrets bucket")
	}

	awsSDKConfig, err := awsCloudProvider.LoadSDKConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading the AWS SDK config: %w", err)
	}
	return s3.NewFromConfig(awsSDKConfig), nil
}

func sealedSecretsBucketKeys() *config.S3Credentials {
	credentials := config.ParsedSecretsConfig.DisasterRecovery
	if credentials == nil || credentials.SealedSecretsBackups == nil {
		return nil
	}
	if credentials.SealedSecretsBackups.AccessKeyID == "" {
		return nil
	}
	return credentials.SealedSecretsBackups
}

// prepareForApps makes the rebuilt cluster ready for the apps that use volumes: the network and the
// storage first, then the disks from Velero, which can bring storage classes with them, and last the
// databases' own.
func prepareForApps(ctx context.Context, clusterClient client.Client, scope *recoveryScope, plan recoveryPlan) error {
	if err := startNetworkAndStorage(ctx, clusterClient); err != nil {
		return err
	}
	if scope.volumes {
		var err error
		var from kubernetes.DiskBackup
		if plan.Volumes != nil {
			from = kubernetes.DiskBackup{Name: plan.Volumes.Backup, Namespaces: plan.Volumes.Namespaces}
		}
		if scope.disks, err = restoreDisksFn(ctx, clusterClient, from); err != nil {
			return err
		}
	}

	var valuesFiles []string
	for _, restore := range plan.Databases {
		valuesFiles = append(valuesFiles, path.Join(utils.GetClusterDir(), appValuesFile(restore.database)))
	}
	return waitForDatabaseStorage(ctx, clusterClient, valuesFiles)
}

// stoppedBeforeAppsReport says why the rebuild stopped before the apps, and how to carry on.
func stoppedBeforeAppsReport(problem error) string {
	next := "Fix the cause, then run `%s` again: it carries on from here."
	if errors.Is(problem, kubernetes.ErrDisksIncomplete) {
		next = "See why with `kubectl logs -n velero deployment/velero | grep level=error`. " +
			"To carry on without what's missing, run `%s` again."
	}
	return fmt.Sprintf("Stopped before the apps started: %s.\n  The backups are untouched, and the new servers keep running. "+
		next, problem, rerunCommand())
}

// recoverRerunCommand is how to run this recovery again: on the same config, of the same kind, with
// the same PR workflow, and on the same k3d management cluster, which a rebuild carries on with.
// --yes isn't kept: it also deletes what the run leaves on this machine.
func recoverRerunCommand(configsDirectory, cluster string, kind recoverKind, skipPRWorkflow bool,
	managementClusterName string,
) string {
	command := clusterdir.Command("cluster recover", configsDirectory, cluster) + " --" + constants.FlagNameKind + " " + string(kind)
	if managementClusterName != "" {
		command += " --" + constants.FlagNameManagementClusterName + " " + managementClusterName
	}
	if skipPRWorkflow {
		command += " --" + constants.FlagNameSkipPRWorkflow
	}
	return command
}

// notBackToNormalReport is for a rebuild whose last commit failed: everything else is done.
func notBackToNormalReport(run *databaseRestores, lock *recoveryLock, err error) string {
	back := " and its databases are restored"
	if summary := run.backSummary(); summary != "" {
		back = " (" + summary + ")"
	} else if len(run.plan.Databases) == 0 {
		back = ""
	}
	report := fmt.Sprintf("%s is back%s, but kubeaid-config isn't back to normal: the last commit failed: %s.",
		clusterName(), back, err)

	fix := "remove " + recoveryPlanFile + " and the global.postgresql.recover settings from the cluster's folder in kubeaid-config."
	if len(run.left) > 0 {
		// That's what the commit does: the plan stays for the restore in place of the ones left.
		fix = "in the cluster's folder in kubeaid-config, set kind to " + string(recoverKindRestoreInPlace) + " in " +
			recoveryPlanFile + " and keep only " + joinNames(run.leftNames()) + " in it"
		if restored := run.restored().Databases; len(restored) > 0 {
			fix += ", and remove the global.postgresql.recover settings of " + joinNames(instances(restored))
		}
		fix += "."
	}
	if lock.bucket != nil {
		fix += " Then delete " + recoveryLockObject + " from " + lock.bucketName + "."
	}
	return report + "\n  Make it yourself: " + fix + " A rerun can't, once the restored databases have new backups."
}
