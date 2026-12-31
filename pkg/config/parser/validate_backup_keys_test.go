// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

func TestValidateBackupBucketKeys(t *testing.T) {
	keys := &config.S3Credentials{AccessKeyID: "test-id", SecretAccessKey: "test-secret"}
	databaseBackups := &config.DatabaseBackupsConfig{BucketName: "demo-backups"}

	tests := []struct {
		name             string
		disasterRecovery *config.DisasterRecoveryConfig
		credentials      *config.DisasterRecoveryCredentials
		wantErrSub       string
	}{
		{
			name: "no disaster recovery, no keys",
		},
		{
			name:             "database backups with their keys",
			disasterRecovery: &config.DisasterRecoveryConfig{DatabaseBackups: databaseBackups},
			credentials:      &config.DisasterRecoveryCredentials{DatabaseBackups: keys},
		},
		{
			name:             "database backups without keys",
			disasterRecovery: &config.DisasterRecoveryConfig{DatabaseBackups: databaseBackups},
			wantErrSub:       "disasterRecovery.databaseBackups.accessKeyID and secretAccessKey are required",
		},
		{
			name:             "database backups with half a key",
			disasterRecovery: &config.DisasterRecoveryConfig{DatabaseBackups: databaseBackups},
			credentials: &config.DisasterRecoveryCredentials{
				DatabaseBackups: &config.S3Credentials{AccessKeyID: "test-id"},
			},
			wantErrSub: "disasterRecovery.databaseBackups.accessKeyID and secretAccessKey are required",
		},
		{
			name:             "sealed-secrets keys with their bucket",
			disasterRecovery: &config.DisasterRecoveryConfig{SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "demo-sealed-secrets"}},
			credentials:      &config.DisasterRecoveryCredentials{SealedSecretsBackups: keys},
		},
		{
			name:        "sealed-secrets keys without a bucket",
			credentials: &config.DisasterRecoveryCredentials{SealedSecretsBackups: keys},
			wantErrSub:  "sealedSecretsBackups.bucketName is required",
		},
		{
			name:             "sealed-secrets keys missing the secret",
			disasterRecovery: &config.DisasterRecoveryConfig{SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "demo-sealed-secrets"}},
			credentials: &config.DisasterRecoveryCredentials{
				SealedSecretsBackups: &config.S3Credentials{AccessKeyID: "test-id"},
			},
			wantErrSub: "needs both accessKeyID and secretAccessKey",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBackupBucketKeys(tc.disasterRecovery, tc.credentials)
			if tc.wantErrSub == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErrSub)
		})
	}
}

// Elsewhere a folder in the bucket's name is where the key backups go; on AWS and Azure ClusterAid
// makes the bucket, so its name can't have one.
func TestValidateKeyBackupFolder(t *testing.T) {
	inFolder := &config.DisasterRecoveryConfig{SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "keys/sealed-secret"}}
	plain := &config.DisasterRecoveryConfig{SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "keys"}}

	require.NoError(t, validateKeyBackupFolder(constants.CloudProviderHetzner, inFolder))
	require.NoError(t, validateKeyBackupFolder(constants.CloudProviderAWS, plain))
	require.NoError(t, validateKeyBackupFolder(constants.CloudProviderAWS, nil))
	for _, provider := range []string{constants.CloudProviderAWS, constants.CloudProviderAzure} {
		assert.ErrorContains(t, validateKeyBackupFolder(provider, inFolder), "has a folder")
	}

	// The chart adds a slash of its own, so the backups would land under "sealed-secret//".
	trailing := &config.DisasterRecoveryConfig{SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "keys/sealed-secret/"}}
	assert.ErrorContains(t, validateKeyBackupFolder(constants.CloudProviderHetzner, trailing), "ends in a slash")
}
