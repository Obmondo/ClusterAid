// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

// CreateBackup creates a Velero Backup with the given name.
func CreateBackup(ctx context.Context, name string, clusterClient client.Client) error {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("backup-name", name),
	})

	backup := veleroV1.Backup{
		ObjectMeta: metaV1.ObjectMeta{
			Name:      name,
			Namespace: constants.NamespaceVelero,
		},

		Spec: veleroV1.BackupSpec{},
	}

	err := clusterClient.Create(ctx, &backup, &client.CreateOptions{})
	// An earlier run, stopped after this step, took it already. Unless it failed : then a new one,
	// next to it.
	if k8sAPIErrors.IsAlreadyExists(err) {
		existing := &veleroV1.Backup{}
		if err := clusterClient.Get(ctx, client.ObjectKeyFromObject(&backup), existing); err != nil {
			return fmt.Errorf("failed reading the existing velero backup: %w", err)
		}
		if !backupFailed(existing.Status.Phase) {
			slog.InfoContext(ctx, "Velero Backup exists already", slog.String("phase", string(existing.Status.Phase)))
			return nil
		}
		retry := fmt.Sprintf("%s-%d", name, time.Now().Unix())
		slog.WarnContext(ctx, "The Velero Backup an earlier run took failed, taking another",
			slog.String("phase", string(existing.Status.Phase)), slog.String("new-backup", retry))
		return CreateBackup(ctx, retry, clusterClient)
	}
	if err != nil {
		return fmt.Errorf("failed creating velero backup: %w", err)
	}

	slog.InfoContext(ctx, "Created Velero Backup")
	return nil
}

// backupFailed reports whether a Velero Backup in phase ended without a usable backup.
func backupFailed(phase veleroV1.BackupPhase) bool {
	switch phase { //nolint:exhaustive // every other phase is a backup that's done or still going.
	case veleroV1.BackupPhaseFailed, veleroV1.BackupPhasePartiallyFailed, veleroV1.BackupPhaseFailedValidation:
		return true
	}
	return false
}

// GetLatestVeleroBackup identifies and returns the latest / most recent Velero Backup.
func GetLatestVeleroBackup(ctx context.Context, clusterClient client.Client) (*veleroV1.Backup, error) {
	// List all Velero Backups.

	veleroBackupList := veleroV1.BackupList{}

	//nolint:godox
	// TODO : Consider pagination.
	err := clusterClient.List(ctx, &veleroBackupList, &client.ListOptions{
		Namespace: constants.NamespaceVelero,
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing velero backups: %w", err)
	}

	if len(veleroBackupList.Items) == 0 {
		return nil, errors.New("no backups found")
	}

	// Identify the latest / most recent Backup,
	// based on the status.startTimestamp field.

	var (
		latestVeleroBackup          veleroV1.Backup
		latestVeleroBackupStartTime = time.Unix(0, 0)
	)
	for _, veleroBackup := range veleroBackupList.Items {
		veleroBackupStartTime := veleroBackup.Status.StartTimestamp.Time
		if veleroBackupStartTime.After(latestVeleroBackupStartTime) {
			latestVeleroBackup = veleroBackup
			latestVeleroBackupStartTime = veleroBackupStartTime
		}
	}

	slog.InfoContext(ctx,
		"Identified latest / most recent Backup",
		slog.String("backup-name", latestVeleroBackup.Name),
	)

	return &latestVeleroBackup, nil
}

// RestoreVeleroBackup creates a Velero Restore object for the given Velero Backup.
func RestoreVeleroBackup(ctx context.Context,
	clusterClient client.Client,
	latestVeleroBackup *veleroV1.Backup,
) error {
	veleroRestore := veleroV1.Restore{
		ObjectMeta: metaV1.ObjectMeta{
			Name:      latestVeleroBackup.Name,
			Namespace: latestVeleroBackup.Namespace,
		},

		Spec: veleroV1.RestoreSpec{
			BackupName: latestVeleroBackup.Name,
			RestorePVs: aws.Bool(true),
		},
	}

	if err := clusterClient.Create(ctx, &veleroRestore, &client.CreateOptions{}); err != nil {
		return fmt.Errorf("failed creating velero restore: %w", err)
	}

	slog.InfoContext(ctx, "Created Velero Restore", slog.String("restore-name", veleroRestore.Name))
	return nil
}
