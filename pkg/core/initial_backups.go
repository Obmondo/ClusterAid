// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// initialBackup is one backup bootstrap takes once the apps are up, so a recovery has
// something to restore before the first nightly run.
type initialBackup struct {
	description string
	// database is the instance it backs up, or empty for the other backups.
	database string
	take     func(ctx context.Context, clusterClient client.Client) error
}

// initialBackups lists the backups this cluster has: Velero only where ClusterAid renders it,
// the sealed-secrets keys only where their backup is turned on, and a base backup and a dump
// for each database that backs up.
func initialBackups() []initialBackup {
	var backups []initialBackup

	if veleroEnabled() {
		backups = append(backups, initialBackup{
			description: "Velero backup",
			take: func(ctx context.Context, clusterClient client.Client) error {
				// A recovered cluster's Velero lists the old cluster's backups, its "init" one too.
				return kubernetes.CreateBackup(ctx, fmt.Sprintf("init-%d", time.Now().Unix()), clusterClient)
			},
		})
	}

	if sealedSecretsKeyBackupEnabled() {
		backups = append(backups, initialBackup{
			description: "sealed-secrets key backup",
			take:        triggerCRONJob(constants.NamespaceSealedSecrets, constants.CRONJobNameBackupSealedSecrets),
		})
	}

	for _, database := range backedUpDatabases() {
		backups = append(backups,
			initialBackup{
				description: database.instance + " database base backup",
				database:    database.instance,
				take: func(ctx context.Context, clusterClient client.Client) error {
					return createCNPGBackup(ctx, clusterClient, database.namespace, database.instance)
				},
			},
			initialBackup{
				description: database.instance + " database dump",
				database:    database.instance,
				take:        triggerCRONJob(database.namespace, database.instance+"-pgsql-logical-backup"),
			},
		)
	}

	return backups
}

// backedUpDatabase is a database ClusterAid sets up, and the namespace of its app.
type backedUpDatabase struct {
	instance  string
	namespace string
}

// backedUpDatabases lists the databases this cluster renders backups for.
func backedUpDatabases() []backedUpDatabase {
	if !databaseBackupsEnabled() {
		return nil
	}
	return clusterDatabases()
}

// clusterDatabases lists the databases ClusterAid sets up on this cluster, backed up or not.
func clusterDatabases() []backedUpDatabase {
	var databases []backedUpDatabase
	if config.ManagedKeycloakEnabled() {
		databases = append(databases, backedUpDatabase{constants.PostgresInstanceKeycloak, constants.NamespaceKeycloak})
	}
	if config.VPNClusterEnabled() {
		databases = append(databases, backedUpDatabase{constants.PostgresInstanceNetBird, constants.NamespaceNetBird})
	}
	return databases
}

// veleroEnabled reports whether ClusterAid renders Velero, which it does for disaster recovery
// on AWS and Azure.
func veleroEnabled() bool {
	if config.ParsedGeneralConfig.Cloud.DisasterRecovery == nil {
		return false
	}
	return globals.CloudProviderName == constants.CloudProviderAWS ||
		globals.CloudProviderName == constants.CloudProviderAzure
}

// sealedSecretsKeyBackupEnabled reports whether values-sealed-secrets turns the key backup on:
// with static keys on any provider, or through the storage account on Azure.
func sealedSecretsKeyBackupEnabled() bool {
	if config.ParsedGeneralConfig.Cloud.DisasterRecovery == nil {
		return false
	}
	return sealedSecretsBackupKeys() != nil || globals.CloudProviderName == constants.CloudProviderAzure
}

func triggerCRONJob(namespace, name string) func(context.Context, client.Client) error {
	return func(ctx context.Context, clusterClient client.Client) error {
		return kubernetes.TriggerCRONJob(ctx, types.NamespacedName{Namespace: namespace, Name: name}, clusterClient)
	}
}

// createCNPGBackup asks CNPG for a base backup of the database, through the barman-cloud
// plugin its ScheduledBackup uses.
func createCNPGBackup(ctx context.Context, clusterClient client.Client, namespace, instance string) error {
	backup := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Backup",
		"metadata": map[string]any{
			"generateName": instance + "-pgsql-init-",
			"namespace":    namespace,
		},
		"spec": map[string]any{
			"cluster": map[string]any{"name": instance + "-pgsql"},
			"method":  "plugin",
			"pluginConfiguration": map[string]any{
				"name": "barman-cloud.cloudnative-pg.io",
			},
		},
	}}
	if err := clusterClient.Create(ctx, backup); err != nil {
		return fmt.Errorf("creating CNPG Backup for %s-pgsql: %w", instance, err)
	}
	return nil
}
