// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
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
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/assert"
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

	// Delete what the run leaves on this machine without asking, from --yes.
	Yes bool
}

var (
	readSealedSecretsKeyBackupsFn = readSealedSecretsKeyBackups
	bootstrapClusterFn            = BootstrapCluster
	takeDatabaseInventoryFn       = func(ctx context.Context) ([]databaseInventory, error) {
		return takeDatabaseInventory(ctx, databaseBucketClient())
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
	stopListening := sync.OnceFunc(onInterruptFn(offerToDeleteLeftovers))
	defer stopListening()
	defer offerToDeleteLeftovers()

	kind, refusal := chooseRecoverKind(ctx, args)
	if refusal != "" {
		stopWithoutReport(ctx, refusal)
		return
	}
	switch kind {
	case recoverKindRestoreInPlace:
		// This run makes no k3d cluster, and one that's here may still manage the running cluster.
		leftovers.keepManagementCluster = true
		restoreInPlace(ctx, args)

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
// memory, asks how to restore each database, and commits the recovery settings to kubeaid-config.
// Then it bootstraps the cluster with the keys, restores the newest Velero backup before the apps
// start, and once they're up, commits kubeaid-config back to normal.
func recoverFromDisaster(ctx context.Context, args RecoverClusterArgs) {
	if refusal := recoverRefusal(); refusal != "" {
		stopWithoutReport(ctx, refusal)
		return
	}
	if err := checkKubeAidVersion(ctx, config.ParsedGeneralConfig.Forks.KubeaidFork.Version); err != nil {
		stop(ctx, err.Error())
		return
	}

	var unfinished *recoveryPlan
	var refusal string
	progress.While(os.Stderr, lookingForUnfinished, func() { unfinished, refusal = unfinishedRebuild(ctx) })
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

	var backups []kubernetes.SealedSecretsKeyBackup
	var err error
	progress.While(os.Stderr, readingKeyBackups, func() { backups, err = readSealedSecretsKeyBackupsFn(ctx) })
	if err != nil {
		stop(ctx, "Couldn't read the sealed-secrets key backups: "+err.Error()+". Nothing was changed.")
		return
	}
	if len(backups) == 0 {
		stop(ctx, fmt.Sprintf("The sealed-secrets bucket %s holds no key backups (*.gz at its top level), "+
			"so the cluster's SealedSecrets couldn't be decrypted. Nothing was changed.",
			config.ParsedGeneralConfig.Cloud.DisasterRecovery.SealedSecretsBackupsBucketName))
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
	if veleroEnabled() {
		bootstrapArgs.BeforeAppSync = restoreNewestVeleroBackup
	}

	started := time.Now()
	run := &databaseRestores{plan: plan, skipPRWorkflow: args.SkipPRWorkflow, yes: args.Yes}
	if len(plan.Databases) > 0 {
		if err := commitToKubeAidConfigFn(ctx, args.SkipPRWorkflow, "recovery settings", recoverySettings(plan)); err != nil {
			stop(ctx, "Couldn't commit the recovery settings to kubeaid-config: "+err.Error()+". This run changed no server or database.")
			return
		}
		if err := raiseLocalRevisions(ctx, plan); err != nil {
			stop(ctx, "Committed the recovery settings, but couldn't raise the revisions in "+
				globals.GeneralConfigFilePath()+": "+err.Error())
			return
		}
		bootstrapArgs.AfterAppsUp = func(ctx context.Context) {
			err := commitToKubeAidConfigFn(ctx, args.SkipPRWorkflow, "back to normal after the recovery", run.finish())
			assert.AssertErrNil(ctx, err, "Failed committing kubeaid-config back to normal")
		}
		bootstrapArgs.WaitForDatabase = func(ctx context.Context, clusterClient client.Client, instance string) (bool, error) {
			back, err := run.afterAppSync(ctx, clusterClient, instance)
			if err != nil {
				stop(ctx, run.stoppedRebuildReport(instance, err))
			}
			return back, err
		}
	}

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
	bootstrapClusterFn(ctx, bootstrapArgs)
	if len(run.left) > 0 {
		bootstrapArgs.ShowResult(ctx, "")
		run.endWithout(ctx)
		return
	}

	slog.InfoContext(ctx, "Cluster recovered successfully 🎊")
}

// planRecovery shows where everything comes back from, asks how to restore each database the
// backups bucket holds, shows the plan and, without --yes, has the operator type the cluster's
// name. With an unfinished rebuild's plan, it shows that one and asks nothing else. It returns a
// refusal when the run must stop; this run has changed nothing by then.
func planRecovery(
	ctx context.Context, args RecoverClusterArgs, keyBackups []kubernetes.SealedSecretsKeyBackup, unfinished *recoveryPlan,
) (recoveryPlan, recoveryScope, string) {
	if !args.Yes && !stdinIsTerminal() {
		failure.MarkNotAFailure()
		return recoveryPlan{}, recoveryScope{}, "There's no terminal to confirm the recovery on, and --yes wasn't set. " +
			"Nothing was changed. Run recover in a terminal, or with --yes to restore each database to its latest point."
	}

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

	secrets, refusal := checkBackups(args, folder, keyBackups, inventories, unfinished != nil)
	if refusal != "" {
		return recoveryPlan{}, recoveryScope{}, refusal
	}

	scope := newRecoveryScope(keyBackups, inventories, folder)
	scope.secrets = secrets
	var plan recoveryPlan
	title := "Recovery plan: rebuild " + config.ParsedGeneralConfig.Cluster.Name
	if unfinished != nil {
		plan, scope.settingsMerged = *unfinished, true
		title = "Carrying on with the recovery planned on " + shortTime(plan.Created) + " UTC"
	} else {
		scope.printOverview()
		plan, err = newRecoveryPlan(inventories, args.Yes)
	}
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return recoveryPlan{}, recoveryScope{}, cancelledUnchanged
	}
	if err != nil {
		return recoveryPlan{}, recoveryScope{}, "Couldn't ask how to restore the databases: " + err.Error() + ". Nothing was changed."
	}
	if refusal := databaseRecoveryRefusal(plan); refusal != "" {
		return recoveryPlan{}, recoveryScope{}, refusal
	}

	fmt.Println(ui.RenderBox(title, ui.Accent,
		scope.planLines(plan, args.SkipPRWorkflow, time.Now(), ui.BoxContentWidth())...))
	if args.Yes {
		return plan, scope, ""
	}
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

// recoverRefusal says why disaster recovery can't run on this cluster's provider, or "" when it can.
func recoverRefusal() string {
	if config.EKSEnabled() {
		return "`cluster recover` doesn't support EKS clusters yet — re-bootstrap and restore from the Velero backup manually"
	}
	if config.AKSEnabled() {
		return "`cluster recover` doesn't support AKS clusters yet — re-bootstrap and restore manually"
	}

	switch globals.CloudProviderName {
	case constants.CloudProviderAWS, constants.CloudProviderAzure:
		return disasterRecoveryConfigRefusal()

	case constants.CloudProviderHetzner:
		if mode := hetznerMode(); mode != constants.HetznerModeHCloud {
			return fmt.Sprintf("`cluster recover` doesn't support Hetzner %s clusters yet: the rebuild would claim "+
				"the same bare-metal servers, and recover can't yet check that the old cluster is off them.", mode)
		}
		return disasterRecoveryConfigRefusal()

	case constants.CloudProviderLocal:
		if os.Getenv(constants.EnvNameTestAllowLocalRecover) == "true" {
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
		return "disasterRecovery section in the config file, can't be empty"
	}
	return ""
}

// readSealedSecretsKeyBackups reads the key backups the sealed-secrets backup CronJob wrote, the
// top-level *.gz objects of the sealed-secrets bucket, into memory. Each holds Secrets, one per
// sealed-secrets key. They're never written to a file.
func readSealedSecretsKeyBackups(ctx context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
	bucket := config.ParsedGeneralConfig.Cloud.DisasterRecovery.SealedSecretsBackupsBucketName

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
			Endpoint:        disasterRecovery.SealedSecretsBackupsEndpoint,
			Region:          disasterRecovery.SealedSecretsBackupsRegion,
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

// restoreNewestVeleroBackup restores the newest Velero backup into the rebuilt cluster, before
// the apps that use the volumes start. A cluster with no Velero bucket has no volumes to restore.
func restoreNewestVeleroBackup(ctx context.Context, clusterClient client.Client) {
	if config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackupsBucketName == "" {
		slog.InfoContext(ctx, "No Velero bucket in disasterRecovery: no volumes to restore")
		return
	}

	latestVeleroBackup, err := kubernetes.GetLatestVeleroBackup(ctx, clusterClient)
	assert.AssertErrNil(ctx, err, "Failed identifying latest Velero backup")

	err = kubernetes.RestoreVeleroBackup(ctx, clusterClient, latestVeleroBackup)
	assert.AssertErrNil(ctx, err, "Failed restoring Velero backup")
}
