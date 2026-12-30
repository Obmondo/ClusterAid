// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/templates"
)

// disasterRecoveryLayouts are the same buckets in both layouts general.yaml may have.
var disasterRecoveryLayouts = map[string]string{
	"flat": `cloud:
  disasterRecovery:
    veleroBackupsBucketName: demo-velero # kept
    sealedSecretsBackupsBucketName: demo-sealed-secrets
    sealedSecretsBackupsEndpoint: http://127.0.0.1:19000
    databaseBackups:
      bucketName: demo-backups
`,
	"blocks": `cloud:
  disasterRecovery:
    veleroBackups:
      bucketName: demo-velero # kept
    sealedSecretsBackups:
      bucketName: demo-sealed-secrets
      endpoint: http://127.0.0.1:19000
    databaseBackups:
      bucketName: demo-backups
`,
}

func parseDisasterRecovery(t *testing.T, contents string) *config.DisasterRecoveryConfig {
	t.Helper()
	var general config.GeneralConfig
	//nolint:musttag // GeneralConfig is the YAML schema type.
	require.NoError(t, yaml.Unmarshal([]byte(contents), &general))
	return general.Cloud.DisasterRecovery
}

func TestBackupValuesAreTheSameInBothLayouts(t *testing.T) {
	aws := TemplateValues{AWSConfig: &config.AWSConfig{Region: "eu-west-1"}, AWSAccountID: "123456789012"}
	azure := TemplateValues{AzureConfig: &config.AzureConfig{StorageAccount: "demostorage"}}
	staticKeys := TemplateValues{SealedSecretsBackupKeys: &config.S3Credentials{AccessKeyID: "id", SecretAccessKey: "key"}}

	for _, tc := range []struct {
		name, file, bucket string
		values             TemplateValues
	}{
		{"Velero on AWS", "values-velero.yaml", "bucket: demo-velero\n", aws},
		{"Velero on Azure", "values-velero.yaml", "bucket: demo-velero\n", azure},
		{"sealed-secrets on AWS", "values-sealed-secrets.yaml", "s3Bucket: demo-sealed-secrets\n", aws},
		{"sealed-secrets on Azure", "values-sealed-secrets.yaml", "destinationContainer: demo-sealed-secrets\n", azure},
		{
			"sealed-secrets with keys", "values-sealed-secrets.yaml",
			"s3Bucket: demo-sealed-secrets\n  s3Endpoint: http://127.0.0.1:19000\n", staticKeys,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered := map[string]string{}
			for layout, contents := range disasterRecoveryLayouts {
				values := tc.values
				values.ClusterConfig = vpnClusterWithManagedKeycloak()
				values.DisasterRecoveryConfig = parseDisasterRecovery(t, contents)
				rendered[layout] = string(templates.ParseAndExecuteTemplate(t.Context(), &KubeaidConfigFileTemplates,
					"templates/argocd-apps/"+tc.file+".tmpl", &values))
			}
			assert.Contains(t, rendered["blocks"], tc.bucket)
			assert.Equal(t, rendered["blocks"], rendered["flat"])
		})
	}
}

// Raising the revisions edits the file's text, so its bucket names must still be read afterwards.
func TestRaiseRevisionsInBothLayouts(t *testing.T) {
	for layout, contents := range disasterRecoveryLayouts {
		t.Run(layout, func(t *testing.T) {
			useRecoveryConfig(t, "42.1.0")
			savedDir, savedContents := globals.ConfigsDirectory, config.GeneralConfigFileContents
			t.Cleanup(func() { globals.ConfigsDirectory, config.GeneralConfigFileContents = savedDir, savedContents })
			globals.ConfigsDirectory = t.TempDir()
			clusterDir := t.TempDir()
			files := []string{globals.GeneralConfigFilePath(), filepath.Join(clusterDir, generalConfigCopyFile)}
			for _, file := range files {
				require.NoError(t, os.WriteFile(file, []byte(contents), 0o600))
			}

			plan := recoveryPlan{Databases: []databaseRestore{{Instance: constants.PostgresInstanceKeycloak, NewRevision: 3}}}
			require.NoError(t, raiseLocalRevisions(t.Context(), plan))
			require.NoError(t, raiseRevisions(t.Context(), files[1], plan))

			want := parseDisasterRecovery(t, contents)
			want.DatabaseBackups.Revisions = map[string]int{constants.PostgresInstanceKeycloak: 3}
			for _, file := range files {
				edited, err := os.ReadFile(file)
				require.NoError(t, err)
				assert.Equal(t, want, parseDisasterRecovery(t, string(edited)))
				assert.Contains(t, string(edited), "demo-velero # kept")
			}
		})
	}
}

func TestDrillRefusesTheLiveBucketsOfBothLayouts(t *testing.T) {
	for layout, contents := range disasterRecoveryLayouts {
		for _, bucket := range []string{"demo-velero", "demo-sealed-secrets", "demo-backups"} {
			t.Run(layout+" "+bucket, func(t *testing.T) {
				live, plan, clusterDir, _ := renderDrill(t)
				live.Cloud.DisasterRecovery = parseDisasterRecovery(t, contents)
				require.NoError(t, checkDrillFiles(clusterDir, plan, live))

				file := filepath.Join(clusterDir, "argocd-apps/values-sealed-secrets.yaml")
				values, err := os.ReadFile(file)
				require.NoError(t, err)
				values = append(values, "\nlive: "+bucket+"\n"...)
				require.NoError(t, os.WriteFile(file, values, 0o600)) //nolint:gosec // The test wrote this folder.

				require.ErrorContains(t, checkDrillFiles(clusterDir, plan, live), "names the live bucket "+bucket)
			})
		}
	}
}

// A live bucket named with a folder is still the bucket for a drill app that writes to it.
func TestLiveBucketsLeaveOutTheFolder(t *testing.T) {
	live := &config.GeneralConfig{}
	live.Cloud.DisasterRecovery = &config.DisasterRecoveryConfig{
		VeleroBackups:        config.VeleroBackupsConfig{BucketName: "demo-velero"},
		SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "keys/sealed-secret"},
	}
	assert.Equal(t, []string{"demo-velero", "keys"}, liveBuckets(live))
}
