// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/render"
)

const (
	testBackupsBucket = "demo-backups"
	testS3Endpoint    = "https://s3.example.com"
)

func TestObjectStoreEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", testS3Endpoint, "http://192.168.0.10:9000"} {
		assert.NoError(t, ObjectStoreEndpoint(endpoint), endpoint)
	}
	for _, endpoint := range []string{"s3.example.com", "ftp://s3.example.com", "https://"} {
		assert.Error(t, ObjectStoreEndpoint(endpoint), endpoint)
	}
}

func TestBackupsAsked(t *testing.T) {
	assert.True(t, backupsAsked(&PromptedConfig{CloudProvider: constants.CloudProviderHetzner}))
	assert.False(t, backupsAsked(&PromptedConfig{CloudProvider: constants.CloudProviderAWS}),
		"AWS sets disaster recovery by hand")
	assert.False(t, backupsAsked(&PromptedConfig{CloudProvider: constants.CloudProviderLocal}))
}

func TestWithoutAskedBackups(t *testing.T) {
	assert.Nil(t, withoutAskedBackups(nil))
	assert.Nil(t, withoutAskedBackups(&render.DisasterRecovery{SealedSecretsBackupsBucketName: "demo-sealed-secrets"}))
	assert.Equal(t,
		&render.DisasterRecovery{VeleroBackupsBucketName: "demo-velero"},
		withoutAskedBackups(&render.DisasterRecovery{
			VeleroBackupsBucketName:        "demo-velero",
			SealedSecretsBackupsBucketName: "demo-sealed-secrets",
			DatabaseBackups:                &render.DatabaseBackups{BucketName: testBackupsBucket},
		}),
		"a Velero bucket set by hand stays")
}

// Answering the bucket screens again keeps the region and each database's revision.
func TestApplyDatabaseBucketAnswersKeepsRevisions(t *testing.T) {
	disasterRecovery := &render.DisasterRecovery{DatabaseBackups: &render.DatabaseBackups{
		BucketName: "old-bucket",
		Region:     "eu-central",
		Revisions:  map[string]int{constants.PostgresInstanceKeycloak: 4},
	}}

	applyDatabaseBucketAnswers(disasterRecovery, bucketAnswers{
		endpoint: testS3Endpoint, bucket: testBackupsBucket, accessKeyID: "test-id", secretAccessKey: "test-secret",
	})

	assert.Equal(t, &render.DatabaseBackups{
		Endpoint:   testS3Endpoint,
		BucketName: testBackupsBucket,
		Region:     "eu-central",
		Revisions:  map[string]int{constants.PostgresInstanceKeycloak: 4},
	}, disasterRecovery.DatabaseBackups)
	assert.Equal(t, &render.S3Keys{AccessKeyID: "test-id", SecretAccessKey: "test-secret"}, disasterRecovery.DatabaseBackupKeys)
}

// A rerun of config generate loads general.yaml and secrets.yaml and writes them again: the
// whole disaster-recovery block, and both buckets' keys, must come back out as they went in.
func TestDisasterRecoveryRoundTrip(t *testing.T) {
	disasterRecovery := &config.DisasterRecoveryConfig{
		VeleroBackupsBucketName:        "demo-velero",
		SealedSecretsBackupsBucketName: "demo-sealed-secrets",
		SealedSecretsBackupsEndpoint:   testS3Endpoint,
		SealedSecretsBackupsRegion:     "eu-central",
		DatabaseBackups: &config.DatabaseBackupsConfig{
			Endpoint:   testS3Endpoint,
			BucketName: testBackupsBucket,
			Region:     "eu-central",
			Revisions: map[string]int{
				constants.PostgresInstanceKeycloak: 4,
				constants.PostgresInstanceNetBird:  2,
			},
		},
	}
	credentials := &config.DisasterRecoveryCredentials{
		SealedSecretsBackups: &config.S3Credentials{AccessKeyID: "keys-id", SecretAccessKey: "keys-secret"},
		DatabaseBackups:      &config.S3Credentials{AccessKeyID: "db-id", SecretAccessKey: "db-secret"},
	}

	cfg := defaultPromptedConfig(&autoDetectedConfig{})
	cfg.CloudProvider = constants.CloudProviderHetzner
	applyCloudConfigToPromptedConfig(&config.CloudConfig{DisasterRecovery: disasterRecovery}, cfg)
	applySecretsConfigToPromptedConfig(&config.SecretsConfig{DisasterRecovery: credentials}, cfg)

	general, secrets, err := Render(cfg)
	require.NoError(t, err)

	var renderedGeneral config.GeneralConfig
	//nolint:musttag // GeneralConfig is the YAML schema type.
	require.NoError(t, yaml.Unmarshal(general, &renderedGeneral))
	assert.Equal(t, disasterRecovery, renderedGeneral.Cloud.DisasterRecovery)

	var renderedSecrets config.SecretsConfig
	require.NoError(t, yaml.Unmarshal(secrets, &renderedSecrets))
	assert.Equal(t, credentials, renderedSecrets.DisasterRecovery)
}

func TestNoDisasterRecoveryRendersNoBlock(t *testing.T) {
	cfg := defaultPromptedConfig(&autoDetectedConfig{})
	cfg.CloudProvider = constants.CloudProviderHetzner

	general, secrets, err := Render(cfg)
	require.NoError(t, err)
	assert.NotContains(t, string(general), "disasterRecovery")
	assert.NotContains(t, string(secrets), "disasterRecovery")
}

func TestCollectBackupsAsksOnlyOnHetzner(t *testing.T) {
	asked := 0
	saved := runBackupsFormFn
	t.Cleanup(func() { runBackupsFormFn = saved })
	runBackupsFormFn = func(*PromptedConfig) error {
		asked++
		return nil
	}

	for provider, want := range map[string]int{
		constants.CloudProviderHetzner: 1,
		constants.CloudProviderAWS:     0,
	} {
		asked = 0
		session := &promptSession{
			cfg:   &PromptedConfig{CloudProvider: provider, ClusterType: constants.ClusterTypeVPN},
			state: &promptState{},
		}
		require.NoError(t, session.collectBackupsIfNeeded())
		assert.Equal(t, want, asked, provider)
	}
}

// A config from before this step has no disasterRecovery block, so a resumed run asks it.
func TestResumedConfigWithoutBackupsAsksTheStep(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "general.yaml"), []byte("cloud:\n  hetzner:\n    mode: hcloud\n"), 0o600))

	cfg := defaultPromptedConfig(&autoDetectedConfig{})
	require.NoError(t, loadExistingPromptedConfig(dir, cfg))
	assert.False(t, completedPromptStateFromValues(cfg).Backups)
}
