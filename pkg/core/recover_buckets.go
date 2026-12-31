// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/charmbracelet/huh"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// backupsBucket is a bucket an app's database keeps its backups in.
type backupsBucket struct{ endpoint, name string }

// typedBucketKeys are the keys the operator typed in this run, for buckets the ones in secrets.yaml
// can't read. They're only ever read with, and never saved.
var typedBucketKeys = map[backupsBucket]config.S3Credentials{}

func (d backedUpDatabase) bucket() backupsBucket { return backupsBucket{d.Endpoint, d.Bucket} }

// databaseBucketClient reaches the bucket with the database's backups.
func databaseBucketClient(database backedUpDatabase) *s3.Client {
	return awsServices.NewS3Client(databaseBucketLocation(database))
}

func databaseBucketLocation(database backedUpDatabase) awsServices.S3Location {
	location := awsServices.S3Location{Endpoint: database.Endpoint, Region: constants.DefaultS3Region}
	if databaseBackupsEnabled() {
		backups := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups
		if database.App == "" || database.Endpoint == backups.Endpoint {
			location.Endpoint, location.Region = backups.Endpoint, backups.Region
		}
	}
	if keys := config.ParsedSecretsConfig.DisasterRecovery; keys != nil && keys.DatabaseBackups != nil {
		location.AccessKeyID, location.SecretAccessKey = keys.DatabaseBackups.AccessKeyID, keys.DatabaseBackups.SecretAccessKey
	}
	if typed, ok := typedBucketKeys[database.bucket()]; ok && database.App != "" {
		location.AccessKeyID, location.SecretAccessKey = typed.AccessKeyID, typed.SecretAccessKey
	}
	return location
}

// readInventoryAsking reads a database's backups.
func readInventoryAsking(
	ctx context.Context, database backedUpDatabase, revision int, canAsk bool,
) (inventory databaseInventory, err error) {
	err = readBucketAsking(ctx, database.bucket(), database.instance, canAsk, func() (err error) {
		inventory, err = readDatabaseInventoryFn(ctx, database, revision)
		return err
	})
	if err != nil {
		return databaseInventory{}, err
	}
	return inventory, nil
}

// readBucketAsking reads a database's bucket. When the keys at hand can't, it asks for ones that
// can, until they do or the operator leaves the question empty.
func readBucketAsking(ctx context.Context, bucket backupsBucket, database string, canAsk bool, read func() error) error {
	for {
		var err error
		progress.While(os.Stderr, readingDatabaseBackups, func() { err = read() })
		if err == nil || errors.Is(err, errNoSnapshotRepository) {
			return err
		}
		slog.WarnContext(ctx, "Couldn't read a database's backups", slog.String("database", database), logger.Error(err))
		// Other keys can't help when the store doesn't answer, and starting the database empty
		// would lose it: the run stops.
		if bucketUnreachable(err) {
			return fmt.Errorf("%w %s: %w", errBucketUnreachable, bucket.name, err)
		}
		if !canAsk || skippedBuckets[bucket] {
			return err
		}

		keys, askErr := askBucketKeys(bucket.name, database)
		if askErr != nil {
			return askErr
		}
		if keys == nil {
			skippedBuckets[bucket] = true
			return err
		}
		typedBucketKeys[bucket] = *keys
	}
}

// errBucketUnreachable stops the run: the store with the backups doesn't answer.
var errBucketUnreachable = errors.New("can't reach the bucket")

// unreachableNextStep is what to do when err is a store that doesn't answer, or "".
func unreachableNextStep(err error) string {
	if !errors.Is(err, errBucketUnreachable) {
		return ""
	}
	return " Check that the S3 store is up and this machine can reach it, then run `" + rerunCommand() + "` again."
}

// bucketUnreachable reports whether err says the store didn't answer, rather than that it refused.
func bucketUnreachable(err error) bool {
	var opErr *net.OpError
	var dnsErr *net.DNSError
	var netErr net.Error
	return errors.As(err, &opErr) || errors.As(err, &dnsErr) || (errors.As(err, &netErr) && netErr.Timeout())
}

// skippedBuckets are the ones the operator gave no keys for, so the next app doesn't ask again.
var skippedBuckets = map[backupsBucket]bool{}

// readAppInventories reads the backups of each app's Postgres. One that can't be read is returned as
// not restored, and the rest goes on.
func readAppInventories(
	ctx context.Context, databases []foundDatabase, canAsk bool,
) (inventories []databaseInventory, unread []unrestoredDatabase, err error) {
	for _, database := range databases {
		inventory, err := readInventoryAsking(ctx, database.backedUpDatabase, database.revision, canAsk)
		if isAborted(err) || errors.Is(err, errBucketUnreachable) {
			return nil, nil, err
		}
		if err != nil {
			unread = append(unread, unreadableDatabase(database))
			continue
		}
		inventories = append(inventories, inventory)
	}
	return inventories, unread, nil
}

func unreadableDatabase(database foundDatabase) unrestoredDatabase {
	return unrestoredDatabase{
		name: database.instance, engine: enginePostgres, unreadable: true,
		backups: fmt.Sprintf("s3://%s/%s", database.Bucket, strings.TrimSuffix(database.backupFolder(database.revision), "/")),
	}
}

func isAborted(err error) bool { return errors.Is(err, huh.ErrUserAborted) }

// askBucketKeys returns nil when the operator has no keys for the bucket. Tests replace it.
var askBucketKeys = func(bucket, database string) (*config.S3Credentials, error) {
	var id, secret string
	if err := ui.NewForm(huh.NewGroup(bucketKeysQuestions(bucket, database, &id, &secret)...)).Run(); err != nil {
		return nil, err
	}
	keys := &config.S3Credentials{AccessKeyID: strings.TrimSpace(id), SecretAccessKey: strings.TrimSpace(secret)}
	if keys.AccessKeyID == "" {
		return nil, nil
	}
	failure.AddSecret(keys.AccessKeyID)
	failure.AddSecret(keys.SecretAccessKey)
	return keys, nil
}

func bucketKeysQuestions(bucket, database string, id, secret *string) []huh.Field {
	return []huh.Field{
		huh.NewInput().
			Title("Access key ID to read " + bucket).
			Description("The keys in secrets.yaml can't read this bucket, which has\n" +
				database + "'s backups. A read-only key is enough.\n" +
				"Leave it empty to go on without them.").
			Value(id),
		huh.NewInput().
			Title("Its secret access key").
			EchoMode(huh.EchoModePassword).
			Value(secret).
			Validate(func(typed string) error {
				if strings.TrimSpace(*id) != "" && strings.TrimSpace(typed) == "" {
					return errors.New("enter the secret access key that goes with it")
				}
				return nil
			}),
	}
}

// addAppInventories reads the backups of the apps' databases. The ones that can't be read move to
// the databases that aren't restored.
func (f *clusterFolder) addAppInventories(
	ctx context.Context, inventories []databaseInventory, canAsk bool,
) ([]databaseInventory, error) {
	found, unread, err := readAppInventories(ctx, f.data.databases, canAsk)
	if err != nil {
		return nil, err
	}
	f.data.unrestored = append(f.data.unrestored, unread...)
	return append(inventories, found...), nil
}
