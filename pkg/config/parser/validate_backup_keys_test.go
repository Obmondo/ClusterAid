// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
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
			disasterRecovery: &config.DisasterRecoveryConfig{SealedSecretsBackupsBucketName: "demo-sealed-secrets"},
			credentials:      &config.DisasterRecoveryCredentials{SealedSecretsBackups: keys},
		},
		{
			name:        "sealed-secrets keys without a bucket",
			credentials: &config.DisasterRecoveryCredentials{SealedSecretsBackups: keys},
			wantErrSub:  "sealedSecretsBackupsBucketName is required",
		},
		{
			name:             "sealed-secrets keys missing the secret",
			disasterRecovery: &config.DisasterRecoveryConfig{SealedSecretsBackupsBucketName: "demo-sealed-secrets"},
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
