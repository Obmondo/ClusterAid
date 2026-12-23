// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/charmbracelet/huh"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/render"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const stepBackups = "Backups"

// backupsAsked reports whether config generate asks about backups. On AWS and Azure, disaster
// recovery rides each cloud's own access, and general.yaml sets it by hand; a rerun keeps it.
func backupsAsked(cfg *PromptedConfig) bool {
	return cfg.CloudProvider == constants.CloudProviderHetzner
}

// databaseBackupsAsked reports whether the cluster runs databases of its own to back up:
// NetBird's, and Keycloak's when managed, which only a VPN cluster has.
func databaseBackupsAsked(cfg *PromptedConfig) bool {
	return cfg.ClusterType == constants.ClusterTypeVPN
}

func (s *promptSession) collectBackupsIfNeeded() error {
	if s.state.Backups || !backupsAsked(s.cfg) {
		return nil
	}
	s.beginStep(stepBackups)
	if err := runBackupsFormFn(s.cfg); err != nil {
		return fmt.Errorf("collecting backups config: %w", err)
	}
	s.state.Backups = true
	return nil
}

// runBackupsFormFn is the test seam for the backups form.
var runBackupsFormFn = runBackupsForm

// bucketAnswers is one bucket's screen.
type bucketAnswers struct {
	endpoint, bucket, accessKeyID, secretAccessKey string
}

func runBackupsForm(cfg *PromptedConfig) error {
	setUp := cfg.DisasterRecovery != nil
	if err := ui.NewForm(
		huh.NewGroup(
			ui.NewConfirm().
				Title("Set up backups now?").
				Affirmative("Yes").
				Negative("Not now (cluster recover will have nothing to restore)").
				Value(&setUp),
		).Description(docsLink("reference/config-reference.md#disasterrecoveryconfig")),
	).Run(); err != nil {
		return err
	}
	if !setUp {
		cfg.DisasterRecovery = withoutAskedBackups(cfg.DisasterRecovery)
		return nil
	}

	disasterRecovery := cfg.DisasterRecovery
	if disasterRecovery == nil {
		disasterRecovery = &render.DisasterRecovery{}
	}

	var groups []*huh.Group
	databases := databaseBucketAnswers(disasterRecovery)
	if databaseBackupsAsked(cfg) {
		groups = append(groups,
			bucketGroup("Backups bucket (the NetBird and Keycloak databases)", &databases))
	}
	sealedSecrets := sealedSecretsBucketAnswers(disasterRecovery)
	groups = append(groups, bucketGroup("Sealed-secrets bucket (key backups)", &sealedSecrets))

	if err := ui.NewForm(groups...).Run(); err != nil {
		return err
	}

	if databaseBackupsAsked(cfg) {
		applyDatabaseBucketAnswers(disasterRecovery, databases)
	}
	applySealedSecretsBucketAnswers(disasterRecovery, sealedSecrets)
	cfg.DisasterRecovery = disasterRecovery
	return nil
}

func bucketGroup(title string, answers *bucketAnswers) *huh.Group {
	return huh.NewGroup(
		huh.NewInput().
			Title("Endpoint").
			Description("The S3 store's URL. Leave it empty for AWS.").
			Value(&answers.endpoint).
			Validate(ObjectStoreEndpoint),
		huh.NewInput().Title("Bucket").Value(&answers.bucket).Validate(NonEmpty),
		huh.NewInput().Title("Access key ID").Value(&answers.accessKeyID).Validate(NonEmpty),
		huh.NewInput().
			Title("Secret access key").
			EchoMode(huh.EchoModePassword).
			Value(&answers.secretAccessKey).
			Validate(NonEmpty),
	).Title(title)
}

func databaseBucketAnswers(disasterRecovery *render.DisasterRecovery) bucketAnswers {
	var answers bucketAnswers
	if backups := disasterRecovery.DatabaseBackups; backups != nil {
		answers.endpoint, answers.bucket = backups.Endpoint, backups.BucketName
	}
	if keys := disasterRecovery.DatabaseBackupKeys; keys != nil {
		answers.accessKeyID, answers.secretAccessKey = keys.AccessKeyID, keys.SecretAccessKey
	}
	return answers
}

// applyDatabaseBucketAnswers keeps the region and each database's revision: neither is asked,
// and the revision is where a recovery moved the backups to.
func applyDatabaseBucketAnswers(disasterRecovery *render.DisasterRecovery, answers bucketAnswers) {
	if disasterRecovery.DatabaseBackups == nil {
		disasterRecovery.DatabaseBackups = &render.DatabaseBackups{}
	}
	disasterRecovery.DatabaseBackups.Endpoint = answers.endpoint
	disasterRecovery.DatabaseBackups.BucketName = answers.bucket
	disasterRecovery.DatabaseBackupKeys = &render.S3Keys{
		AccessKeyID:     answers.accessKeyID,
		SecretAccessKey: answers.secretAccessKey,
	}
}

func sealedSecretsBucketAnswers(disasterRecovery *render.DisasterRecovery) bucketAnswers {
	answers := bucketAnswers{
		endpoint: disasterRecovery.SealedSecretsBackupsEndpoint,
		bucket:   disasterRecovery.SealedSecretsBackupsBucketName,
	}
	if keys := disasterRecovery.SealedSecretsBackupKeys; keys != nil {
		answers.accessKeyID, answers.secretAccessKey = keys.AccessKeyID, keys.SecretAccessKey
	}
	return answers
}

func applySealedSecretsBucketAnswers(disasterRecovery *render.DisasterRecovery, answers bucketAnswers) {
	disasterRecovery.SealedSecretsBackupsEndpoint = answers.endpoint
	disasterRecovery.SealedSecretsBackupsBucketName = answers.bucket
	disasterRecovery.SealedSecretsBackupKeys = &render.S3Keys{
		AccessKeyID:     answers.accessKeyID,
		SecretAccessKey: answers.secretAccessKey,
	}
}

// withoutAskedBackups drops what the step asks about, and keeps the rest of the block, such as
// a Velero bucket set by hand. It returns nil when nothing is left.
func withoutAskedBackups(disasterRecovery *render.DisasterRecovery) *render.DisasterRecovery {
	if disasterRecovery == nil || disasterRecovery.VeleroBackupsBucketName == "" {
		return nil
	}
	return &render.DisasterRecovery{VeleroBackupsBucketName: disasterRecovery.VeleroBackupsBucketName}
}

// ObjectStoreEndpoint accepts an empty endpoint (AWS) or an http or https URL with a host.
// Plain http is for an S3 store on the local network, such as RustFS in a lab.
func ObjectStoreEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New("must be a URL such as https://s3.example.com, or empty for AWS")
	}
	return nil
}

func backupsRows(cfg *PromptedConfig) []string {
	disasterRecovery := cfg.DisasterRecovery
	if disasterRecovery == nil || (disasterRecovery.DatabaseBackups == nil && disasterRecovery.SealedSecretsBackupsBucketName == "") {
		return []string{summaryRow("Backups", "not now")}
	}

	var rows []string
	if backups := disasterRecovery.DatabaseBackups; backups != nil {
		rows = append(rows, summaryRow("Databases", bucketLabel(backups.Endpoint, backups.BucketName)))
	}
	if disasterRecovery.SealedSecretsBackupsBucketName != "" {
		rows = append(rows, summaryRow("Keys", bucketLabel(
			disasterRecovery.SealedSecretsBackupsEndpoint, disasterRecovery.SealedSecretsBackupsBucketName)))
	}
	return rows
}

func bucketLabel(endpoint, bucket string) string {
	if endpoint == "" {
		return bucket + " (AWS)"
	}
	return bucket + " at " + endpoint
}

// disasterRecoveryFromConfig copies general.yaml's whole block, so a rerun writes back the
// parts the step doesn't ask about too.
func disasterRecoveryFromConfig(disasterRecovery *config.DisasterRecoveryConfig) *render.DisasterRecovery {
	if disasterRecovery == nil {
		return nil
	}
	copied := &render.DisasterRecovery{
		VeleroBackupsBucketName:        disasterRecovery.VeleroBackupsBucketName,
		SealedSecretsBackupsBucketName: disasterRecovery.SealedSecretsBackupsBucketName,
		SealedSecretsBackupsEndpoint:   disasterRecovery.SealedSecretsBackupsEndpoint,
		SealedSecretsBackupsRegion:     disasterRecovery.SealedSecretsBackupsRegion,
	}
	if backups := disasterRecovery.DatabaseBackups; backups != nil {
		copied.DatabaseBackups = &render.DatabaseBackups{
			Endpoint:   backups.Endpoint,
			BucketName: backups.BucketName,
			Region:     backups.Region,
			Revisions:  backups.Revisions,
		}
	}
	return copied
}

// applyBackupKeys adds secrets.yaml's bucket keys to the block general.yaml gave. Keys with no
// block in general.yaml stay out: they'd have no bucket to go with.
func applyBackupKeys(credentials *config.DisasterRecoveryCredentials, cfg *PromptedConfig) {
	if credentials == nil || cfg.DisasterRecovery == nil {
		return
	}
	if keys := credentials.SealedSecretsBackups; keys != nil {
		cfg.DisasterRecovery.SealedSecretsBackupKeys = &render.S3Keys{
			AccessKeyID: keys.AccessKeyID, SecretAccessKey: keys.SecretAccessKey,
		}
	}
	if keys := credentials.DatabaseBackups; keys != nil {
		cfg.DisasterRecovery.DatabaseBackupKeys = &render.S3Keys{
			AccessKeyID: keys.AccessKeyID, SecretAccessKey: keys.SecretAccessKey,
		}
	}
}
