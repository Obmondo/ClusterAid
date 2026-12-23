// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

const (
	testBackupsBucket   = "demo-backups"
	testBackupsEndpoint = "https://s3.example.com"
)

// useDisasterRecoveryConfig sets the parsed general.yaml and secrets.yaml for one test, and
// restores them afterwards.
func useDisasterRecoveryConfig(
	t *testing.T,
	provider string,
	cluster config.ClusterConfig,
	disasterRecovery *config.DisasterRecoveryConfig,
	credentials *config.DisasterRecoveryCredentials,
) {
	t.Helper()

	savedProvider, savedGeneral, savedSecrets := globals.CloudProviderName, config.ParsedGeneralConfig, config.ParsedSecretsConfig
	t.Cleanup(func() {
		globals.CloudProviderName, config.ParsedGeneralConfig, config.ParsedSecretsConfig = savedProvider, savedGeneral, savedSecrets
	})

	globals.CloudProviderName = provider
	config.ParsedGeneralConfig = &config.GeneralConfig{
		Cluster: cluster,
		Cloud:   config.CloudConfig{DisasterRecovery: disasterRecovery},
	}
	config.ParsedSecretsConfig = &config.SecretsConfig{DisasterRecovery: credentials}
}

func vpnClusterWithManagedKeycloak() config.ClusterConfig {
	return config.ClusterConfig{
		Name:     "demo-cluster",
		Type:     constants.ClusterTypeVPN,
		Keycloak: &config.KeycloakConfig{Mode: constants.KeycloakModeManaged, DNS: "keycloak.example.com"},
		NetBird:  &config.NetBirdConfig{DNS: "netbird.example.com"},
	}
}

func databaseBackupKeys() *config.DisasterRecoveryCredentials {
	return &config.DisasterRecoveryCredentials{
		DatabaseBackups: &config.S3Credentials{AccessKeyID: "test-id", SecretAccessKey: "test-secret"},
	}
}

func TestDatabaseBackupValues(t *testing.T) {
	t.Run("nil without database backups", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, vpnClusterWithManagedKeycloak(),
			&config.DisasterRecoveryConfig{}, nil)

		assert.Nil(t, databaseBackupValues(constants.PostgresInstanceKeycloak))
	})

	t.Run("defaults to revision 1 and us-east-1", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, vpnClusterWithManagedKeycloak(),
			&config.DisasterRecoveryConfig{DatabaseBackups: &config.DatabaseBackupsConfig{BucketName: testBackupsBucket}},
			databaseBackupKeys())

		values := databaseBackupValues(constants.PostgresInstanceNetBird)
		require.NotNil(t, values)
		assert.Equal(t, 1, values.Revision)
		assert.Equal(t, constants.DefaultS3Region, values.Region)
		assert.Equal(t, "s3://demo-backups/cnpg/netbird", values.DestinationPath())
		assert.Equal(t, "test-id", values.AccessKeyID)
		assert.Equal(t, "test-secret", values.SecretAccessKey)
	})

	t.Run("each database keeps its own revision", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, vpnClusterWithManagedKeycloak(),
			&config.DisasterRecoveryConfig{DatabaseBackups: &config.DatabaseBackupsConfig{
				BucketName: testBackupsBucket,
				Revisions:  map[string]int{constants.PostgresInstanceKeycloak: 4},
			}},
			databaseBackupKeys())

		assert.Equal(t, 4, databaseBackupValues(constants.PostgresInstanceKeycloak).Revision)
		assert.Equal(t, 1, databaseBackupValues(constants.PostgresInstanceNetBird).Revision)
	})
}

func testDatabaseBackup(instance string) *DatabaseBackupValues {
	return &DatabaseBackupValues{
		Instance:        instance,
		Endpoint:        testBackupsEndpoint,
		Bucket:          testBackupsBucket,
		Region:          constants.DefaultS3Region,
		Revision:        3,
		AccessKeyID:     "test-id",
		SecretAccessKey: "test-secret",
	}
}

// postgresValues renders a values file and returns its global.postgresql block, which
// kubeaid-addons reads.
func postgresValues(t *testing.T, path string, tv *TemplateValues) map[string]any {
	t.Helper()

	return subMap(t, subMap(t, renderTemplateToMap(t, path, tv), "global"), "postgresql")
}

// TestDatabaseBackupAppValues checks that Keycloak's and NetBird's values back their
// databases up to their own folders, under the keys kubeaid-addons reads.
func TestDatabaseBackupAppValues(t *testing.T) {
	apps := []struct {
		name     string
		path     string
		instance string
		set      func(*TemplateValues, *DatabaseBackupValues)
	}{
		{
			name:     "keycloakx",
			path:     "templates/argocd-apps/values-keycloakx.yaml.tmpl",
			instance: constants.PostgresInstanceKeycloak,
			set:      func(tv *TemplateValues, b *DatabaseBackupValues) { tv.KeycloakDatabaseBackup = b },
		},
		{
			name:     "netbird",
			path:     "templates/argocd-apps/values-netbird.yaml.tmpl",
			instance: constants.PostgresInstanceNetBird,
			set:      func(tv *TemplateValues, b *DatabaseBackupValues) { tv.NetBirdDatabaseBackup = b },
		},
	}

	for _, app := range apps {
		t.Run(app.name+" with database backups", func(t *testing.T) {
			tv := &TemplateValues{ClusterConfig: vpnClusterWithManagedKeycloak()}
			app.set(tv, testDatabaseBackup(app.instance))

			postgresql := postgresValues(t, app.path, tv)
			assert.InDelta(t, 3, postgresql["revision"], 0)

			backups := subMap(t, postgresql, "backups")
			assert.Equal(t, true, backups["enabled"])
			assert.Equal(t, "aws", backups["provider"])
			assert.Equal(t, "s3://demo-backups/cnpg/"+app.instance, backups["destinationPath"])
			assert.Equal(t, testBackupsEndpoint, backups["endpointURL"])
			// CNPG schedules have a seconds field.
			assert.Equal(t, "0 0 2 * * *", backups["schedule"])
			assert.Equal(t, false, subMap(t, backups, "aws")["enableKube2IAMIntegration"])

			dumps := subMap(t, postgresql, "logicalbackup")
			assert.Equal(t, true, dumps["enabled"])
			assert.Equal(t, "s3", dumps["provider"])
			assert.Equal(t, testBackupsBucket, dumps["s3bucket"])
			assert.Equal(t, testBackupsEndpoint, dumps["s3endpoint"])
			assert.Equal(t, constants.DefaultS3Region, dumps["s3region"])
			// The dumps land in cnpg/<instance>/logical_backups, beside the point-in-time folders.
			assert.Equal(t, app.instance, dumps["s3bucketscopesuffix"])
		})

		t.Run(app.name+" on AWS leaves the endpoint out", func(t *testing.T) {
			backup := testDatabaseBackup(app.instance)
			backup.Endpoint = ""
			tv := &TemplateValues{ClusterConfig: vpnClusterWithManagedKeycloak()}
			app.set(tv, backup)

			postgresql := postgresValues(t, app.path, tv)
			assert.NotContains(t, subMap(t, postgresql, "backups"), "endpointURL")
			assert.NotContains(t, subMap(t, postgresql, "logicalbackup"), "s3endpoint")
		})

		t.Run(app.name+" without database backups", func(t *testing.T) {
			tv := &TemplateValues{ClusterConfig: vpnClusterWithManagedKeycloak()}

			postgresql := postgresValues(t, app.path, tv)
			assert.Equal(t, map[string]any{"enabled": false}, postgresql["backups"])
			assert.NotContains(t, postgresql, "revision")
		})
	}
}

func TestSealedSecretsKeyBackupWithStaticKeys(t *testing.T) {
	tv := &TemplateValues{
		ClusterConfig: config.ClusterConfig{Name: "demo-cluster"},
		DisasterRecoveryConfig: &config.DisasterRecoveryConfig{
			SealedSecretsBackupsBucketName: "demo-sealed-secrets",
			SealedSecretsBackupsEndpoint:   testBackupsEndpoint,
		},
		SealedSecretsBackupKeys: &config.S3Credentials{AccessKeyID: "test-id", SecretAccessKey: "test-secret"},
	}

	backup := subMap(t, renderTemplateToMap(t, "templates/argocd-apps/values-sealed-secrets.yaml.tmpl", tv), "backup")
	assert.Equal(t, true, backup["enabled"])
	assert.Equal(t, "aws", backup["provider"])
	assert.Equal(t, "demo-sealed-secrets", backup["s3Bucket"])
	assert.Equal(t, testBackupsEndpoint, backup["s3Endpoint"])
	assert.NotContains(t, backup, "kube2iamRole", "static keys take the place of kube2iam")
}

// TestBackupKeySecrets checks each Secret has the name and keys its reader looks up.
func TestBackupKeySecrets(t *testing.T) {
	keys := &config.S3Credentials{AccessKeyID: "test-id", SecretAccessKey: "test-secret"}
	tv := &TemplateValues{
		KeycloakDatabaseBackup:  testDatabaseBackup(constants.PostgresInstanceKeycloak),
		NetBirdDatabaseBackup:   testDatabaseBackup(constants.PostgresInstanceNetBird),
		SealedSecretsBackupKeys: keys,
	}

	tests := []struct {
		path, name, namespace, idKey, secretKey string
	}{
		{"keycloakx/keycloak-pgsql-backup-creds", "keycloak-pgsql-backup-creds", "keycloakx", "ACCESS_KEY_ID", "ACCESS_SECRET_KEY"},
		{"keycloakx/keycloak-postgres-pod-env", "keycloak-postgres-pod-env", "keycloakx", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"},
		{"netbird/netbird-pgsql-backup-creds", "netbird-pgsql-backup-creds", "netbird", "ACCESS_KEY_ID", "ACCESS_SECRET_KEY"},
		{"netbird/netbird-postgres-pod-env", "netbird-postgres-pod-env", "netbird", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"},
		{
			"sealed-secrets/backup-sealed-secrets-s3-credentials", "backup-sealed-secrets-s3-credentials", "sealed-secrets",
			"S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			secret := renderTemplateToMap(t, "templates/sealed-secrets/"+tc.path+".yaml.tmpl", tv)

			metadata := subMap(t, secret, "metadata")
			assert.Equal(t, tc.name, metadata["name"])
			assert.Equal(t, tc.namespace, metadata["namespace"])
			assert.Equal(t, map[string]any{tc.idKey: "test-id", tc.secretKey: "test-secret"}, secret["stringData"])
		})
	}
}

func TestBackupSecretTemplateNames(t *testing.T) {
	t.Run("database backups add both databases' key Secrets", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, vpnClusterWithManagedKeycloak(),
			&config.DisasterRecoveryConfig{DatabaseBackups: &config.DatabaseBackupsConfig{BucketName: testBackupsBucket}},
			databaseBackupKeys())

		names := getEmbeddedSecretTemplateNames()
		assert.Subset(t, names, constants.KeycloakDatabaseBackupSecretTemplateNames)
		assert.Subset(t, names, constants.NetBirdDatabaseBackupSecretTemplateNames)
		assert.NotContains(t, names, constants.SealedSecretsBackupKeysSecretTemplateName)
	})

	t.Run("sealed-secrets keys add their Secret", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, vpnClusterWithManagedKeycloak(),
			&config.DisasterRecoveryConfig{SealedSecretsBackupsBucketName: "demo-sealed-secrets"},
			&config.DisasterRecoveryCredentials{
				SealedSecretsBackups: &config.S3Credentials{AccessKeyID: "test-id", SecretAccessKey: "test-secret"},
			})

		names := getEmbeddedSecretTemplateNames()
		assert.Contains(t, names, constants.SealedSecretsBackupKeysSecretTemplateName)
		assert.NotContains(t, names, constants.KeycloakDatabaseBackupSecretTemplateNames[0])
	})
}

func initialBackupDescriptions() []string {
	var descriptions []string
	for _, backup := range initialBackups() {
		descriptions = append(descriptions, backup.description)
	}
	return descriptions
}

func TestInitialBackups(t *testing.T) {
	t.Run("nothing without disaster recovery", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderAWS, config.ClusterConfig{}, nil, nil)

		assert.Empty(t, initialBackups())
	})

	t.Run("AWS takes Velero only, without key backup keys", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderAWS, config.ClusterConfig{},
			&config.DisasterRecoveryConfig{VeleroBackupsBucketName: "demo-velero"}, nil)

		assert.Equal(t, []string{"Velero backup"}, initialBackupDescriptions())
	})

	t.Run("Hetzner VPN cluster takes the keys and both databases", func(t *testing.T) {
		credentials := databaseBackupKeys()
		credentials.SealedSecretsBackups = &config.S3Credentials{AccessKeyID: "test-id", SecretAccessKey: "test-secret"}
		useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, vpnClusterWithManagedKeycloak(),
			&config.DisasterRecoveryConfig{
				SealedSecretsBackupsBucketName: "demo-sealed-secrets",
				DatabaseBackups:                &config.DatabaseBackupsConfig{BucketName: testBackupsBucket},
			},
			credentials)

		assert.Equal(t, []string{
			"sealed-secrets key backup",
			"keycloak database base backup",
			"keycloak database dump",
			"netbird database base backup",
			"netbird database dump",
		}, initialBackupDescriptions())
	})

	t.Run("a workload cluster has no databases to back up", func(t *testing.T) {
		useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, config.ClusterConfig{Type: constants.ClusterTypeWorkload},
			&config.DisasterRecoveryConfig{DatabaseBackups: &config.DatabaseBackupsConfig{BucketName: testBackupsBucket}},
			databaseBackupKeys())

		assert.Empty(t, initialBackups())
	})
}
