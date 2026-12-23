// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"fmt"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// DatabaseBackupValues is one database's backup settings, as its app's values file and
// sealed Secrets render them.
type DatabaseBackupValues struct {
	Instance string
	Endpoint string
	Bucket   string
	Region   string
	Revision int

	AccessKeyID     string
	SecretAccessKey string
}

// DestinationPath is the database's own folder in the bucket. Its point-in-time backups go
// to revision-N under it, and its dumps to logical_backups.
func (d *DatabaseBackupValues) DestinationPath() string {
	return fmt.Sprintf("s3://%s/cnpg/%s", d.Bucket, d.Instance)
}

// databaseBackupsEnabled reports whether general.yaml sets database backups.
func databaseBackupsEnabled() bool {
	disasterRecovery := config.ParsedGeneralConfig.Cloud.DisasterRecovery
	return disasterRecovery != nil && disasterRecovery.DatabaseBackups != nil
}

// databaseBackupValues returns the backup settings of the database with this instance name,
// or nil when general.yaml sets no database backups.
func databaseBackupValues(instance string) *DatabaseBackupValues {
	if !databaseBackupsEnabled() {
		return nil
	}
	backups := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups

	values := &DatabaseBackupValues{
		Instance: instance,
		Endpoint: backups.Endpoint,
		Bucket:   backups.BucketName,
		Region:   backups.Region,
		Revision: constants.DefaultDatabaseBackupRevision,
	}
	if revision, ok := backups.Revisions[instance]; ok {
		values.Revision = revision
	}
	if values.Region == "" {
		values.Region = constants.DefaultS3Region
	}

	credentials := config.ParsedSecretsConfig.DisasterRecovery
	if credentials != nil && credentials.DatabaseBackups != nil {
		values.AccessKeyID = credentials.DatabaseBackups.AccessKeyID
		values.SecretAccessKey = credentials.DatabaseBackups.SecretAccessKey
	}
	return values
}

// sealedSecretsBackupKeys returns the static keys the sealed-secrets key backup writes with,
// or nil when secrets.yaml has none and the backup uses the cloud's own access instead.
func sealedSecretsBackupKeys() *config.S3Credentials {
	if config.ParsedGeneralConfig.Cloud.DisasterRecovery == nil {
		return nil
	}
	credentials := config.ParsedSecretsConfig.DisasterRecovery
	if credentials == nil || credentials.SealedSecretsBackups == nil {
		return nil
	}
	return credentials.SealedSecretsBackups
}
