// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"path"
	"slices"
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
	// the oldest finished base backup to the newest WAL file. Both are zero when the folder
	// holds no finished base backup.
	Earliest time.Time
	Latest   time.Time

	// BaseBackups is when each finished base backup in the folder ended, newest first.
	BaseBackups []time.Time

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
	slices.SortFunc(baseBackups, func(a, b time.Time) int { return b.Compare(a) })
	inventory.BaseBackups = baseBackups
	if !inventory.Restorable() {
		return inventory, nil
	}

	inventory.Earliest = baseBackups[len(baseBackups)-1]
	inventory.Latest = baseBackups[0]
	newestWAL, err := newestObject(ctx, client, bucket, folder+"wals/")
	if err != nil {
		return databaseInventory{}, fmt.Errorf("reading %s's WAL: %w", database.instance, err)
	}
	if newestWAL.After(inventory.Latest) {
		inventory.Latest = newestWAL
	}
	return inventory, nil
}

// backupFolder is a database's point-in-time folder in the backups bucket.
func backupFolder(instance string, revision int) string {
	return fmt.Sprintf("cnpg/%s/revision-%d/", instance, revision)
}

// readBaseBackups returns the end time of each finished base backup under prefix: barman keeps
// one folder per backup, with a backup.info beside the data.
func readBaseBackups(ctx context.Context, client awsServices.S3API, bucket, prefix string) ([]time.Time, error) {
	var infoKeys []string
	err := listObjects(ctx, client, bucket, prefix, func(key string, _ time.Time) {
		if path.Base(key) == "backup.info" {
			infoKeys = append(infoKeys, key)
		}
	})
	if err != nil {
		return nil, err
	}

	var ends []time.Time
	for _, key := range infoKeys {
		output, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", key, err)
		}
		end, done, err := parseBackupInfo(output.Body)
		_ = output.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", key, err)
		}
		if done {
			ends = append(ends, wholeSecond(end))
		}
	}
	return ends, nil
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

// parseBackupInfo reads a barman backup.info: its end time, and whether the backup finished.
func parseBackupInfo(info io.Reader) (end time.Time, done bool, err error) {
	fields := map[string]string{}
	scanner := bufio.NewScanner(info)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), "=")
		if found {
			fields[key] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return time.Time{}, false, err
	}

	if fields["status"] != "DONE" {
		return time.Time{}, false, nil
	}
	end, err = time.Parse(barmanTimeLayout, fields["end_time"])
	if err != nil {
		return time.Time{}, false, fmt.Errorf("end_time %q: %w", fields["end_time"], err)
	}
	return end.UTC(), true, nil
}

// newestObject returns when the newest object under prefix was written, or zero when there's none.
func newestObject(ctx context.Context, client awsServices.S3API, bucket, prefix string) (time.Time, error) {
	var newest time.Time
	err := listObjects(ctx, client, bucket, prefix, func(_ string, modified time.Time) {
		if modified.After(newest) {
			newest = modified
		}
	})
	return newest.UTC(), err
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
