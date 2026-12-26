// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// databaseInventory is what the backups bucket holds for one database, in the point-in-time
// folder its backups go to now.
type databaseInventory struct {
	backedUpDatabase

	// Revision is the folder the backups are in, revision-N.
	Revision int

	// Earliest and Latest bound the times a point-in-time restore can reach: from the end of
	// the oldest usable base backup to the newest WAL file, or the last one before a gap. Both are
	// zero when the folder holds no usable base backup.
	Earliest time.Time
	Latest   time.Time

	// Holes are the times in between that can't be restored, because WAL is missing.
	Holes []timeRange

	// Gap is set when WAL is missing after Latest, so what was written since is lost.
	// NewestUnusable says the newest base backup itself misses WAL it can't start without.
	Gap            bool
	NewestUnusable bool

	// BaseBackups is when each usable base backup in the folder ended, newest first. Unusable counts
	// the finished ones that miss WAL they can't start without.
	BaseBackups []time.Time
	Unusable    int

	// LeaveOut is set in a drill: a database that isn't restored is left out of the copy, where
	// disaster recovery starts it empty.
	LeaveOut bool
}

// Restorable reports whether a point-in-time restore is possible at all.
func (d databaseInventory) Restorable() bool {
	return len(d.BaseBackups) > 0
}

// barmanTimeLayout is how barman writes begin_time and end_time in backup.info.
const barmanTimeLayout = "2006-01-02 15:04:05.999999-07:00"

// takeDatabaseInventory reads each database's point-in-time folder in the backups bucket.
func takeDatabaseInventory(ctx context.Context, client awsServices.S3API) ([]databaseInventory, error) {
	var inventories []databaseInventory
	for _, database := range backedUpDatabases() {
		inventory, err := readDatabaseInventory(ctx, client, database, databaseBackupValues(database.instance).Revision)
		if err != nil {
			return nil, err
		}
		inventories = append(inventories, inventory)
	}
	return inventories, nil
}

// readDatabaseInventory reads one database's revision-N folder in the backups bucket.
func readDatabaseInventory(
	ctx context.Context, client awsServices.S3API, database backedUpDatabase, revision int,
) (databaseInventory, error) {
	bucket := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.BucketName
	inventory := databaseInventory{backedUpDatabase: database, Revision: revision}
	folder := backupFolder(database.instance, revision)

	baseBackups, err := readBaseBackups(ctx, client, bucket, folder+"base/")
	if err != nil {
		return databaseInventory{}, fmt.Errorf("reading %s's base backups: %w", database.instance, err)
	}
	if len(baseBackups) == 0 {
		return inventory, nil
	}

	archive, err := readWALArchive(ctx, client, bucket, folder+"wals/")
	if err != nil {
		return databaseInventory{}, fmt.Errorf("reading %s's WAL: %w", database.instance, err)
	}
	inventory.setRestorePoints(baseBackups, archive, time.Now())
	return inventory, nil
}

// backupFolder is a database's point-in-time folder in the backups bucket.
func backupFolder(instance string, revision int) string {
	return fmt.Sprintf("cnpg/%s/revision-%d/", instance, revision)
}

// readBaseBackups returns each finished base backup under prefix: barman keeps one folder per
// backup, with a backup.info beside the data.
func readBaseBackups(ctx context.Context, client awsServices.S3API, bucket, prefix string) ([]baseBackup, error) {
	var infoKeys []string
	err := listObjects(ctx, client, bucket, prefix, func(key string, _ time.Time) {
		if path.Base(key) == "backup.info" {
			infoKeys = append(infoKeys, key)
		}
	})
	if err != nil {
		return nil, err
	}

	var backups []baseBackup
	for _, key := range infoKeys {
		output, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", key, err)
		}
		backup, done, err := parseBackupInfo(output.Body)
		_ = output.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", key, err)
		}
		if done {
			backup.end = wholeSecond(backup.end)
			backups = append(backups, backup)
		}
	}
	return backups, nil
}

// wholeSecond rounds up: a target time has whole seconds, and one before a base backup's end can't
// be reached from that backup.
func wholeSecond(t time.Time) time.Time {
	whole := t.Truncate(time.Second)
	if whole.Before(t) {
		whole = whole.Add(time.Second)
	}
	return whole
}

// parseBackupInfo reads a barman backup.info: when the backup ended, the WAL it needs, and whether
// it finished.
func parseBackupInfo(info io.Reader) (backup baseBackup, done bool, err error) {
	fields := map[string]string{}
	scanner := bufio.NewScanner(info)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), "=")
		if found {
			fields[key] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return baseBackup{}, false, err
	}

	if fields["status"] != "DONE" {
		return baseBackup{}, false, nil
	}
	end, err := time.Parse(barmanTimeLayout, fields["end_time"])
	if err != nil {
		return baseBackup{}, false, fmt.Errorf("end_time %q: %w", fields["end_time"], err)
	}
	// Unset or unreadable, it's Postgres' own default.
	segmentSize, _ := strconv.ParseUint(fields["xlog_segment_size"], 10, 64)
	return baseBackup{
		end: end.UTC(), firstWAL: fields["begin_wal"], lastWAL: fields["end_wal"], segmentSize: segmentSize,
	}, true, nil
}

func listObjects(
	ctx context.Context, client awsServices.S3API, bucket, prefix string, each func(key string, modified time.Time),
) error {
	input := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)}
	for {
		output, err := client.ListObjectsV2(ctx, input)
		if err != nil {
			return fmt.Errorf("listing %s/%s: %w", bucket, prefix, err)
		}
		for _, object := range output.Contents {
			each(aws.ToString(object.Key), aws.ToTime(object.LastModified))
		}
		if !aws.ToBool(output.IsTruncated) {
			return nil
		}
		input.ContinuationToken = output.NextContinuationToken
	}
}

// databaseBucketClient reaches the backups bucket with the keys in secrets.yaml.
func databaseBucketClient() awsServices.S3API {
	backups := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups
	keys := config.ParsedSecretsConfig.DisasterRecovery.DatabaseBackups
	return awsServices.NewS3Client(awsServices.S3Location{
		Endpoint:        backups.Endpoint,
		Region:          backups.Region,
		AccessKeyID:     keys.AccessKeyID,
		SecretAccessKey: keys.SecretAccessKey,
	})
}

// databaseApp is the ArgoCD App a database belongs to.
func databaseApp(database backedUpDatabase) string {
	if database.instance == constants.PostgresInstanceKeycloak {
		return constants.ArgoCDAppKeycloakx
	}
	return constants.ArgoCDAppNetbird
}

// appValuesFile is the values file in kubeaid-config holding a database's settings.
func appValuesFile(database backedUpDatabase) string {
	return "argocd-apps/values-" + databaseApp(database) + ".yaml"
}

// backupFolderEmpty reports whether a database's revision-N folder holds nothing.
func backupFolderEmpty(ctx context.Context, client awsServices.S3API, instance string, revision int) (bool, error) {
	bucket := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.BucketName
	empty := true
	err := listObjects(ctx, client, bucket, backupFolder(instance, revision), func(string, time.Time) { empty = false })
	return empty, err
}
