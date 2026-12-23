// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/cloud/azure"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/assert"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// RecoverClusterArgs are recover's flags.
type RecoverClusterArgs struct {
	// The k3d cluster's name, from --management-cluster-name.
	ManagementClusterName string

	SkipPRWorkflow bool

	// Delete what the run leaves on this machine without asking, from --yes.
	Yes bool
}

var (
	readSealedSecretsKeyBackupsFn = readSealedSecretsKeyBackups
	bootstrapClusterFn            = BootstrapCluster
)

// RecoverCluster rebuilds the cluster from its backups: it reads the sealed-secrets keys into
// memory, bootstraps the cluster with them, and restores the newest Velero backup. However the run
// ends, it lists what it left on this machine and offers to delete it.
func RecoverCluster(ctx context.Context, args RecoverClusterArgs) {
	leftovers := newRecoverLeftovers(args.ManagementClusterName, newConsent(args.Yes))
	offerToDeleteLeftovers := func() { leftovers.offerToDelete(ctx) }
	failure.BeforeExit(offerToDeleteLeftovers)
	stopListening := onInterruptFn(offerToDeleteLeftovers)
	defer stopListening()
	defer offerToDeleteLeftovers()

	if refusal := recoverRefusal(); refusal != "" {
		stop(ctx, refusal)
		return
	}
	if err := checkKubeAidVersion(ctx, config.ParsedGeneralConfig.Forks.KubeaidFork.Version); err != nil {
		stop(ctx, err.Error())
		return
	}

	backups, err := readSealedSecretsKeyBackupsFn(ctx)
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

	// Bootstrap the new cluster, putting the keys in before the sealed-secrets controller starts.
	bootstrapClusterFn(ctx, BootstrapClusterArgs{
		CreateDevEnvArgs: &CreateDevEnvArgs{
			ManagementClusterName:    args.ManagementClusterName,
			SkipMonitoringSetup:      false,
			SkipPRWorkflow:           args.SkipPRWorkflow,
			IsPartOfDisasterRecovery: true,
			SealedSecretsKeyBackups:  backups,
		},
		SkipClusterctlMove: false,
	})

	restoreNewestVeleroBackup(ctx)

	slog.InfoContext(ctx, "Cluster recovered successfully 🎊")
}

// recoverRefusal says why recover can't run on this cluster's provider, or "" when it can.
func recoverRefusal() string {
	switch globals.CloudProviderName {
	case constants.CloudProviderAWS, constants.CloudProviderAzure:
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

	if globals.CloudProviderName == constants.CloudProviderAzure {
		return readSealedSecretsKeyBackupsFromAzure(ctx, bucket)
	}

	client, err := sealedSecretsBucketClient(ctx)
	if err != nil {
		return nil, err
	}
	objects, err := awsServices.ReadTopLevelGzippedObjects(ctx, client, bucket)
	if err != nil {
		return nil, err
	}

	backups := make([]kubernetes.SealedSecretsKeyBackup, 0, len(objects))
	for _, object := range objects {
		backups = append(backups, kubernetes.SealedSecretsKeyBackup{Name: object.Key, Content: object.Content})
	}
	return backups, nil
}

func readSealedSecretsKeyBackupsFromAzure(ctx context.Context, container string) ([]kubernetes.SealedSecretsKeyBackup, error) {
	credentials, err := azure.GetClientSecretCredentials()
	if err != nil {
		return nil, fmt.Errorf("getting Azure client secret credentials: %w", err)
	}
	blobClient, err := azblob.NewClient(azure.GetStorageAccountURL(), credentials, nil)
	if err != nil {
		return nil, fmt.Errorf("creating Azure Blob client: %w", err)
	}

	blobs, err := azure.ReadTopLevelGzippedBlobs(ctx, blobClient, container)
	if err != nil {
		return nil, err
	}

	backups := make([]kubernetes.SealedSecretsKeyBackup, 0, len(blobs))
	for _, blob := range blobs {
		backups = append(backups, kubernetes.SealedSecretsKeyBackup{Name: blob.Name, Content: blob.Content})
	}
	return backups, nil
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

// restoreNewestVeleroBackup restores the newest Velero backup into the rebuilt cluster. A cluster
// with no Velero bucket has no volumes to restore.
func restoreNewestVeleroBackup(ctx context.Context) {
	if config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackupsBucketName == "" {
		slog.InfoContext(ctx, "No Velero bucket in disasterRecovery: no volumes to restore")
		return
	}

	kubeconfig := utils.MustGetEnv(constants.EnvNameKubeconfig)
	clusterClient, err := kubernetes.CreateKubernetesClient(ctx, kubeconfig)
	assert.AssertErrNil(ctx, err,
		"Failed creating cluster client",
		slog.String("kubeconfig", kubeconfig),
	)

	latestVeleroBackup, err := kubernetes.GetLatestVeleroBackup(ctx, clusterClient)
	assert.AssertErrNil(ctx, err, "Failed identifying latest Velero backup")

	err = kubernetes.RestoreVeleroBackup(ctx, clusterClient, latestVeleroBackup)
	assert.AssertErrNil(ctx, err, "Failed restoring Velero backup")
}
