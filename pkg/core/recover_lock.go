// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v3"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/cloud/azure"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const (
	// recoveryLockObject is at the bucket's top level: Velero refuses a bucket with a folder it doesn't know.
	recoveryLockObject = "recovery.lock"

	// localLockFile holds the ID of the lock this machine wrote, so a rerun here knows it as its own.
	localLockFile = ".recovery-lock"

	recoveryLockTimeout = 30 * time.Second

	// recoveryLockTries stops a store that keeps answering differently.
	recoveryLockTries = 5
)

// Tests replace these.
var (
	// recoveryLockSettle is how long a new lock is left before it's read back. On a store that ignores
	// conditional writes, two runs can both write one, and the last one counts.
	recoveryLockSettle   = 5 * time.Second
	openBackupsBucketFn  = openBackupsBucket
	askTakeOverRecoverFn = askTakeOverRecover
)

// recoveryLockRecord is what recovery.lock holds.
type recoveryLockRecord struct {
	ID      string    `yaml:"id"`
	Cluster string    `yaml:"cluster"`
	Kind    string    `yaml:"kind"`
	By      string    `yaml:"by"`
	Started time.Time `yaml:"started"`
}

// recoveryLock keeps a second run from recovering the cluster at the same time. It's a guard, not a
// need: a run that can't have one says so and goes on.
type recoveryLock struct {
	bucket     objectstore.Bucket
	bucketName string
	id         string
	local      *localLock

	// written is set once this run may have written the lock.
	written bool
	// own is set for a lock an earlier run on this machine left.
	own bool
	// takenOver is the lock this run replaced, or nil.
	takenOver []byte
	// midway is set once a stop leaves the recovery half done.
	midway bool

	once sync.Once
}

// takeRecoveryLock writes the lock, before anything about the recovery is read: what's read later
// can't change under this run. It returns a refusal when another run has it and the operator doesn't
// take over. A run that ends early puts the bucket back as it was.
func takeRecoveryLock(ctx context.Context, kind recoverKind, canAsk bool) (*recoveryLock, string) {
	lock := &recoveryLock{}
	bucket, name, err := openBackupsBucketFn(ctx)
	if err != nil {
		warnNoRecoveryLock("couldn't open the backups bucket: " + err.Error())
		return lock, ""
	}
	if bucket == nil {
		warnNoRecoveryLock("general.yaml has no backups bucket to keep it in")
		return lock, ""
	}
	lock.bucket, lock.bucketName, lock.id = bucket, name, rand.Text()
	var busy bool
	lock.local, busy = openLocalLock()
	if busy {
		// The other run has the lock, and this one can't tell it's that run's: asking to take
		// over would let both run at once. What's on this machine is that run's too.
		anotherRunHere = true
		failure.MarkNotAFailure()
		return lock, fmt.Sprintf("Another recover of %s is still running on this machine, from %s. Finish it, "+
			"or stop it with Ctrl+C, then run recover again. Nothing was changed.", clusterName(), globals.ConfigsDirectory)
	}
	failure.BeforeExit(func() { lock.leave(ctx) })

	for range recoveryLockTries {
		found, err := lock.read(ctx)
		if refusal, done := lock.readFailed(err, kind); done {
			return lock, refusal
		}
		if err == nil {
			record := parseRecoveryLock(found)
			if record.ID == lock.id {
				return lock, ""
			}
			if lock.local.wrote(record.ID) {
				lock.id, lock.own = record.ID, true
				return lock, ""
			}
			refusal, again := lock.takeOver(ctx, kind, found, canAsk)
			if refusal != "" {
				return lock, refusal
			}
			if again {
				continue
			}
			return lock, ""
		}

		unreadable := errors.Is(err, objectstore.ErrDenied)
		err = lock.write(ctx, kind, lock.bucket.Create)
		if errors.Is(err, objectstore.ErrExists) && unreadable {
			// It's there, but only its existence is known.
			refusal, _ := lock.takeOver(ctx, kind, nil, canAsk)
			return lock, refusal
		}
		if errors.Is(err, objectstore.ErrExists) {
			continue
		}
		if err != nil {
			lock.goOnWithout(err)
			return lock, ""
		}
		if unreadable {
			return lock, ""
		}
	}
	lock.goOnWithout(errors.New("it keeps changing"))
	return lock, ""
}

// readFailed settles a read of the lock that failed for another reason than its being missing or
// unreadable to these keys. done is set when the run takes no lock, and refusal when it stops.
func (l *recoveryLock) readFailed(err error, kind recoverKind) (refusal string, done bool) {
	if err == nil || errors.Is(err, objectstore.ErrNotFound) || errors.Is(err, objectstore.ErrDenied) {
		return "", false
	}
	// A rebuild and a restore in place read their backups from here too, so they can't go on. The
	// etcd snapshots are in a bucket of their own.
	if bucketUnreachable(err) && kind != recoverKindControlPlane {
		return fmt.Sprintf("Can't reach the backups bucket %s: %s. Nothing was changed. Run recover again "+
			"once the store answers.", l.bucketName, err), true
	}
	l.goOnWithout(err)
	return "", true
}

// takeOver replaces another run's lock once the operator types the cluster's name. again is set when
// the lock must be looked at again.
func (l *recoveryLock) takeOver(ctx context.Context, kind recoverKind, found []byte, canAsk bool) (refusal string, again bool) {
	record := parseRecoveryLock(found)
	if !canAsk {
		failure.MarkNotAFailure()
		return fmt.Sprintf("%s in %s says %s started recovering this cluster%s. Nothing was changed. If that run "+
			"has stopped for good, run recover in a terminal, without --yes, to take over.",
			recoveryLockObject, l.bucketName, record.By, record.since()), false
	}

	err := askTakeOverRecoverFn(record, l.bucketName)
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return cancelledUnchanged, false
	}
	if err != nil {
		return "Couldn't ask whether to take over: " + err.Error() + ". Nothing was changed.", false
	}

	// Another run may have finished, or taken over, while the question was open.
	if found != nil {
		now, err := l.read(ctx)
		if err != nil || string(now) != string(found) {
			return "", true
		}
	}
	l.takenOver = found
	if err := l.write(ctx, kind, l.bucket.Replace); err != nil {
		l.goOnWithout(err)
		return "", false
	}
	return "", found != nil
}

// write writes this run's lock and leaves it to settle.
func (l *recoveryLock) write(
	ctx context.Context, kind recoverKind, put func(ctx context.Context, name string, content []byte) error,
) error {
	content, err := yaml.Marshal(recoveryLockRecord{
		ID: l.id, Cluster: clusterName(), Kind: string(kind), By: whoRecovers(), Started: time.Now().UTC().Truncate(time.Second),
	})
	if err != nil {
		return fmt.Errorf("rendering the lock: %w", err)
	}

	l.local.save(l.id)
	l.written = true
	progress.While(os.Stderr, "Taking the recovery lock", func() {
		putCtx, cancel := context.WithTimeout(ctx, recoveryLockTimeout)
		defer cancel()
		if err = put(putCtx, recoveryLockObject, content); err != nil {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(recoveryLockSettle):
		}
	})
	return err
}

func (l *recoveryLock) read(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, recoveryLockTimeout)
	defer cancel()
	return l.bucket.Read(ctx, recoveryLockObject)
}

// startsChanging notes that from now on a run that stops leaves the recovery half done, so its lock
// stays.
func (l *recoveryLock) startsChanging() { l.midway = true }

// release removes the lock once the recovery is done.
func (l *recoveryLock) release(ctx context.Context) {
	l.once.Do(func() { l.remove(ctx) })
}

// leave is for a run that ends early. Before the first change, it puts the bucket back as it was.
// After it, the lock stays.
func (l *recoveryLock) leave(ctx context.Context) {
	l.once.Do(func() {
		if !l.written && !l.own {
			return
		}
		if l.midway || l.own {
			printLockNote(ctx, fmt.Sprintf("%s stays in %s until the recovery is done. Carry on from this machine, "+
				"or type the cluster's name on another one to take over.", recoveryLockObject, l.bucketName))
			return
		}
		if l.takenOver == nil {
			l.remove(ctx)
			return
		}
		if !l.stillOurs(ctx) {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryLockTimeout)
		defer cancel()
		if err := l.bucket.Replace(ctx, recoveryLockObject, l.takenOver); err != nil {
			l.warnLeftBehind(ctx, err)
		}
	})
}

func (l *recoveryLock) remove(ctx context.Context) {
	if (!l.written && !l.own) || !l.stillOurs(ctx) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryLockTimeout)
	defer cancel()
	if err := l.bucket.Remove(ctx, recoveryLockObject); err != nil {
		l.warnLeftBehind(ctx, err)
		return
	}
	l.local.forget()
}

// stillOurs checks that no other run took over: its lock isn't this run's to remove.
func (l *recoveryLock) stillOurs(ctx context.Context) bool {
	found, err := l.read(context.WithoutCancel(ctx))
	if errors.Is(err, objectstore.ErrNotFound) {
		return false
	}
	if err != nil {
		l.warnLeftBehind(ctx, err)
		return false
	}
	record := parseRecoveryLock(found)
	if record.ID != l.id && l.midway {
		printLockNote(ctx, fmt.Sprintf("%s took over the recovery lock%s. Check with them that both runs didn't "+
			"change the same things.", record.By, record.since()))
	}
	return record.ID == l.id
}

func (l *recoveryLock) warnLeftBehind(ctx context.Context, err error) {
	printLockNote(ctx, fmt.Sprintf("%s may still be in %s: %s. Remove it there, or the next run from another machine "+
		"asks before it goes on.", recoveryLockObject, l.bucketName, err))
}

func (l *recoveryLock) goOnWithout(err error) {
	if errors.Is(err, objectstore.ErrDenied) {
		l.written = false
		warnNoRecoveryLock("the keys at hand can't write to " + l.bucketName)
		return
	}
	warnNoRecoveryLock(fmt.Sprintf("%s in %s: %s", recoveryLockObject, l.bucketName, err))
}

func warnNoRecoveryLock(why string) {
	printLockNote(context.Background(), "Going on without a recovery lock: "+why+". Make sure nobody else recovers "+
		clusterName()+" now.")
}

func printLockNote(ctx context.Context, text string) {
	progress.FromCtx(ctx).Println(os.Stderr, ui.Hang("  ! ", ui.Warning(text), inPlaceBoxWidth))
}

// parseRecoveryLock reads a lock. One that can't be read still counts, as an unknown run's.
func parseRecoveryLock(content []byte) recoveryLockRecord {
	var record recoveryLockRecord
	if err := yaml.Unmarshal(content, &record); err != nil {
		record = recoveryLockRecord{}
	}
	record.By, record.Kind, record.Cluster = printable(record.By), printable(record.Kind), printable(record.Cluster)
	if record.By == "" {
		record.By = "an unknown run"
	}
	return record
}

// printable drops what could change the terminal: anyone who can write to the bucket can write a lock.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, text)
}

func (r recoveryLockRecord) since() string {
	if r.Started.IsZero() {
		return ""
	}
	return " on " + shortTime(r.Started) + " UTC"
}

// whoRecovers names the OS user and the machine.
func whoRecovers() string {
	name, host := "unknown user", "unknown machine"
	if current, err := user.Current(); err == nil {
		name = current.Username
	}
	if hostname, err := os.Hostname(); err == nil {
		host = hostname
	}
	return name + "@" + host
}

// askTakeOverRecover shows another run's lock and has the operator type the cluster's name to replace it.
func askTakeOverRecover(record recoveryLockRecord, bucketName string) error {
	fmt.Println(ui.RenderBox("Another recovery has the lock", ui.WarningColour, recoveryLockLines(record, bucketName, time.Now())...))
	return ui.NewForm(huh.NewGroup(takeOverInput(clusterName()))).Run()
}

func recoveryLockLines(record recoveryLockRecord, bucketName string, now time.Time) []string {
	const labels = 11
	lines := []string{inPlaceField(labels, "Who", record.By)}
	if !record.Started.IsZero() {
		lines = append(lines, inPlaceField(labels, "Started", shortTime(record.Started)+" UTC, "+ago(now.Sub(record.Started))))
	}
	if record.Kind != "" {
		lines = append(lines, inPlaceField(labels, "Kind", record.Kind))
	}
	if record.Cluster != "" && record.Cluster != clusterName() {
		lines = append(lines, inPlaceField(labels, "Cluster", record.Cluster))
	}
	return append(lines, inPlaceField(labels, "Lock", recoveryLockObject+" in "+bucketName))
}

func takeOverInput(cluster string) *huh.Input {
	return typedClusterNameInput(cluster, "Type "+cluster+" to take over").
		Description("Only when that run has stopped for good: two at once can\nspoil the backups. Ctrl+C stops here.")
}

// openBackupsBucket opens the bucket ClusterAid's own databases back up to, or else Velero's. It
// returns nil when general.yaml has neither. An app's bucket isn't ClusterAid's to write to.
func openBackupsBucket(ctx context.Context) (objectstore.Bucket, string, error) {
	if databaseBackupsEnabled() {
		name := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.BucketName
		return awsServices.NewBucket(databaseBucketClient(backedUpDatabase{}), name), name, nil
	}
	if !veleroEnabled() || config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackups.BucketName == "" {
		return nil, "", nil
	}

	name := config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackups.BucketName
	if globals.CloudProviderName == constants.CloudProviderAzure {
		credentials, err := azure.GetClientSecretCredentials()
		if err != nil {
			return nil, "", fmt.Errorf("getting Azure client secret credentials: %w", err)
		}
		blobClient, err := azblob.NewClient(azure.GetStorageAccountURL(), credentials, nil)
		if err != nil {
			return nil, "", fmt.Errorf("creating Azure Blob client: %w", err)
		}
		return azure.NewBucket(blobClient, name), name, nil
	}
	awsSDKConfig, err := awsCloudProvider.LoadSDKConfig(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("loading the AWS SDK config: %w", err)
	}
	return awsServices.NewBucket(s3.NewFromConfig(awsSDKConfig), name), name, nil
}

// anotherRunHere is set when another recover runs on this machine: the files on it are that run's,
// so this one doesn't offer to delete them.
var anotherRunHere bool

// localLock is this machine's note of the lock it wrote. The run that has it open is the only one on
// this machine that may carry on from it. A nil one knows nothing.
type localLock struct {
	file *os.File
	id   string
}

// openLocalLock returns nil when it can't be opened, and busy too when another run on this machine
// has it open.
func openLocalLock() (lock *localLock, busy bool) {
	file, busy := lockLocalFile(os.O_CREATE)
	if file == nil {
		return nil, busy
	}
	content, err := objectstore.ReadSmall(file)
	if err != nil {
		_ = file.Close()
		return nil, false
	}
	localLockHeld = true
	return &localLock{file: file, id: strings.TrimSpace(string(content))}, false
}

// lockLocalFile opens and locks the note, with os.O_CREATE to make it. The system lets go of it
// when the process ends, however it ends.
func lockLocalFile(create int) (file *os.File, busy bool) {
	name := filepath.Join(globals.ConfigsDirectory, localLockFile)
	file, err := os.OpenFile(name, os.O_RDWR|create, 0o600) //nolint:gosec // In the operator's own configs folder.
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, errors.Is(err, syscall.EWOULDBLOCK)
	}
	return file, false
}

// localLockHeld is set once this run has the note open.
var localLockHeld bool

// anotherRunOnThisMachine reports whether another recover on this config runs on this machine now,
// whatever this run got to.
func anotherRunOnThisMachine() bool {
	if anotherRunHere {
		return true
	}
	if localLockHeld {
		return false
	}
	// A run that runs has made the note, so there's nothing to make.
	file, busy := lockLocalFile(0)
	if file != nil {
		_ = file.Close()
	}
	return busy
}

func (l *localLock) wrote(id string) bool { return l != nil && id != "" && l.id == id }

// save is best effort: without the note, a rerun asks before it goes on.
func (l *localLock) save(id string) {
	if l == nil {
		return
	}
	if err := l.file.Truncate(0); err != nil {
		return
	}
	if _, err := l.file.WriteAt([]byte(id+"\n"), 0); err == nil {
		l.id = id
	}
}

func (l *localLock) forget() {
	if l == nil {
		return
	}
	localLockHeld = false
	_ = os.Remove(l.file.Name())
	_ = l.file.Close()
}
