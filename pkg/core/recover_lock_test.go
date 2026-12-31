// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

// lockBucket is a bucket in memory that holds only the lock.
type lockBucket struct {
	content            []byte
	readErr, writeErr  error
	ignoresConditional bool
	// afterWrite runs once after the next write, as another run would.
	afterWrite func()
}

func (b *lockBucket) Read(context.Context, string) ([]byte, error) {
	if b.readErr != nil {
		return nil, b.readErr
	}
	if b.content == nil {
		return nil, objectstore.ErrNotFound
	}
	return b.content, nil
}

func (b *lockBucket) Create(ctx context.Context, name string, content []byte) error {
	if b.content != nil && !b.ignoresConditional {
		return objectstore.ErrExists
	}
	return b.Replace(ctx, name, content)
}

func (b *lockBucket) Replace(_ context.Context, _ string, content []byte) error {
	if b.writeErr != nil {
		return b.writeErr
	}
	b.content = content
	if after := b.afterWrite; after != nil {
		b.afterWrite = nil
		after()
	}
	return nil
}

func (b *lockBucket) Remove(context.Context, string) error {
	if b.writeErr != nil {
		return b.writeErr
	}
	b.content = nil
	return nil
}

func (b *lockBucket) record() recoveryLockRecord { return parseRecoveryLock(b.content) }

func otherLock(t *testing.T, id string) []byte {
	t.Helper()
	content, err := yaml.Marshal(recoveryLockRecord{
		ID: id, Cluster: "acme", Kind: string(recoverKindRestoreInPlace), By: "peer@laptop", Started: mustUTC(t, "2026-12-27T10:41:00Z"),
	})
	require.NoError(t, err)
	return content
}

// useLockBucket gives recover an empty backups bucket and a configs folder of its own. Nobody is
// asked to take over. Mutates package state — sequential only.
func useLockBucket(t *testing.T) *lockBucket {
	t.Helper()
	savedSettle, savedOpen, savedAsk, savedDir := recoveryLockSettle, openBackupsBucketFn, askTakeOverRecoverFn, globals.ConfigsDirectory
	t.Cleanup(func() {
		recoveryLockSettle, openBackupsBucketFn, askTakeOverRecoverFn, globals.ConfigsDirectory = savedSettle, savedOpen, savedAsk, savedDir
	})
	bucket := &lockBucket{}
	recoveryLockSettle, globals.ConfigsDirectory = 0, t.TempDir()
	require.NoError(t, os.WriteFile(globals.GeneralConfigFilePath(), []byte("cloud: {}\n"), 0o600))
	openBackupsBucketFn = func(context.Context) (objectstore.Bucket, string, error) { return bucket, "demo-backups", nil }
	askTakeOverRecoverFn = func(recoveryLockRecord, string) error { t.Fatal("asked to take over"); return nil }
	return bucket
}

func setUpLockTest(t *testing.T) *lockBucket {
	t.Helper()
	setUpPivotTest(t)
	return useLockBucket(t)
}

func takeTestLock(t *testing.T, canAsk bool) (*recoveryLock, string) {
	t.Helper()
	lock, refusal := takeRecoveryLock(t.Context(), recoverKindDisasterRecovery, canAsk)
	t.Cleanup(func() { endOfProcess(lock) })
	return lock, refusal
}

// endOfProcess lets go of the local file, as the system does when a run ends.
func endOfProcess(lock *recoveryLock) {
	if lock.local != nil {
		_ = lock.local.file.Close()
	}
}

func TestRecoveryLockIsWrittenAndRemoved(t *testing.T) {
	bucket := setUpLockTest(t)

	lock, refusal := takeTestLock(t, true)
	require.Empty(t, refusal)
	record := bucket.record()
	assert.Equal(t, "acme", record.Cluster)
	assert.Equal(t, string(recoverKindDisasterRecovery), record.Kind)
	assert.Equal(t, whoRecovers(), record.By)
	assert.WithinDuration(t, time.Now(), record.Started, time.Minute)

	lock.startsChanging()
	lock.release(t.Context())
	assert.Nil(t, bucket.content)
}

func TestRecoveryLockOfAStoppedRun(t *testing.T) {
	t.Run("before the first change it goes", func(t *testing.T) {
		bucket := setUpLockTest(t)
		lock, _ := takeTestLock(t, true)
		lock.leave(t.Context())
		assert.Nil(t, bucket.content)
	})

	t.Run("after it the lock stays, and a rerun here carries on, with --yes too", func(t *testing.T) {
		bucket := setUpLockTest(t)
		first, _ := takeTestLock(t, true)
		first.startsChanging()
		first.leave(t.Context())
		require.NotNil(t, bucket.content)
		endOfProcess(first)

		second, refusal := takeTestLock(t, false)
		require.Empty(t, refusal)
		second.release(t.Context())
		assert.Nil(t, bucket.content)
	})

	t.Run("while it still runs here, another run stops", func(t *testing.T) {
		for _, canAsk := range []bool{false, true} {
			bucket := setUpLockTest(t)
			first, _ := takeTestLock(t, true)
			before := string(bucket.content)
			askTakeOverRecoverFn = func(recoveryLockRecord, string) error {
				t.Error("asked to take over from a run on this machine")
				return nil
			}

			t.Cleanup(func() { anotherRunHere = false })
			second, refusal := takeTestLock(t, canAsk)
			assert.True(t, anotherRunHere, "what's on this machine is the other run's: it isn't offered for deletion")
			assert.Contains(t, refusal, "still running on this machine")
			assert.Contains(t, refusal, "Nothing was changed")
			second.leave(t.Context())
			assert.Equal(t, before, string(bucket.content))
			endOfProcess(first)
		}
	})

	t.Run("a cancelled run is cleaned up although its context is over", func(t *testing.T) {
		bucket := setUpLockTest(t)
		ctx, cancel := context.WithCancel(t.Context())
		lock, _ := takeRecoveryLock(ctx, recoverKindDisasterRecovery, true)
		cancel()
		lock.leave(ctx)
		assert.Nil(t, bucket.content)
	})
}

func TestAnotherRunsRecoveryLock(t *testing.T) {
	t.Run("with nobody to ask, it stops and names who", func(t *testing.T) {
		bucket := setUpLockTest(t)
		bucket.content = otherLock(t, "other")
		lock, refusal := takeTestLock(t, false)
		for _, want := range []string{"peer@laptop", "27 Dec 10:41 UTC", "demo-backups", "Nothing was changed", "without --yes"} {
			assert.Contains(t, refusal, want)
		}
		lock.leave(t.Context())
		assert.Equal(t, "other", bucket.record().ID)
	})

	t.Run("cancelled", func(t *testing.T) {
		bucket := setUpLockTest(t)
		cancelled := stubCancel(t)
		bucket.content = otherLock(t, "other")
		askTakeOverRecoverFn = func(recoveryLockRecord, string) error { return huh.ErrUserAborted }
		_, refusal := takeTestLock(t, true)
		assert.Equal(t, cancelledUnchanged, refusal)
		assert.Equal(t, 1, *cancelled)
		assert.Equal(t, "other", bucket.record().ID)
	})

	t.Run("taken over, and put back when nothing was changed", func(t *testing.T) {
		bucket := setUpLockTest(t)
		bucket.content = otherLock(t, "other")
		askTakeOverRecoverFn = func(record recoveryLockRecord, _ string) error {
			assert.Equal(t, "peer@laptop", record.By)
			return nil
		}
		lock, refusal := takeTestLock(t, true)
		require.Empty(t, refusal)
		assert.Equal(t, whoRecovers(), bucket.record().By)
		lock.leave(t.Context())
		assert.Equal(t, "other", bucket.record().ID)
	})

	t.Run("asks again when the lock changed meanwhile", func(t *testing.T) {
		bucket := setUpLockTest(t)
		bucket.content = otherLock(t, "other")
		asked := 0
		askTakeOverRecoverFn = func(recoveryLockRecord, string) error {
			asked++
			if asked == 1 {
				bucket.content = otherLock(t, "third")
			}
			return nil
		}
		_, refusal := takeTestLock(t, true)
		require.Empty(t, refusal)
		assert.Equal(t, 2, asked)
	})

	t.Run("a lock taken over from this run isn't removed", func(t *testing.T) {
		bucket := setUpLockTest(t)
		lock, _ := takeTestLock(t, true)
		bucket.content = otherLock(t, "other")
		lock.release(t.Context())
		assert.Equal(t, "other", bucket.record().ID)
	})

	t.Run("a broken lock still counts", func(t *testing.T) {
		bucket := setUpLockTest(t)
		bucket.content = []byte("\x1b[2Jnot a lock: [")
		_, refusal := takeTestLock(t, false)
		assert.Contains(t, refusal, "an unknown run")
	})
}

// Both runs saw no lock and the store let both write one: the last one counts.
func TestTwoRunsWriteTheRecoveryLockAtOnce(t *testing.T) {
	bucket := setUpLockTest(t)
	bucket.ignoresConditional = true
	bucket.afterWrite = func() { bucket.content = otherLock(t, "other") }

	lock, refusal := takeTestLock(t, false)
	assert.Contains(t, refusal, "peer@laptop")
	lock.leave(t.Context())
	assert.Equal(t, "other", bucket.record().ID)
}

// A missing lock never blocks a recovery.
func TestRecoverGoesOnWithoutALock(t *testing.T) {
	for name, setUp := range map[string]func(*lockBucket){
		"read-only keys":          func(b *lockBucket) { b.writeErr = objectstore.ErrDenied },
		"keys that can't read it": func(b *lockBucket) { b.readErr = objectstore.ErrDenied },
		"the store doesn't answer": func(b *lockBucket) {
			b.readErr = errors.New("timeout")
		},
		"no backups bucket": func(*lockBucket) {
			openBackupsBucketFn = func(context.Context) (objectstore.Bucket, string, error) { return nil, "", nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			bucket := setUpLockTest(t)
			setUp(bucket)
			lock, refusal := takeTestLock(t, false)
			assert.Empty(t, refusal)
			lock.startsChanging()
			lock.release(t.Context())
		})
	}

	t.Run("a store that refuses the connection stops the run", func(t *testing.T) {
		bucket := setUpLockTest(t)
		bucket.readErr = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
		lock, refusal := takeTestLock(t, false)
		assert.Contains(t, refusal, "Can't reach the backups bucket demo-backups")
		assert.Contains(t, refusal, "connection refused. Nothing was changed.")
		assert.Nil(t, bucket.content, "no lock is written")
		lock.release(t.Context())
	})

	t.Run("a control-plane restore goes on without it: its snapshots are elsewhere", func(t *testing.T) {
		bucket := setUpLockTest(t)
		bucket.readErr = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
		lock, refusal := takeRecoveryLock(t.Context(), recoverKindControlPlane, false)
		t.Cleanup(func() { endOfProcess(lock) })
		assert.Empty(t, refusal)
		lock.release(t.Context())
	})

	t.Run("read-only keys still see another run's lock", func(t *testing.T) {
		bucket := setUpLockTest(t)
		bucket.content, bucket.writeErr = otherLock(t, "other"), objectstore.ErrDenied
		_, refusal := takeTestLock(t, false)
		assert.Contains(t, refusal, "peer@laptop")
	})
}

func TestBackupsBucketForTheLock(t *testing.T) {
	open := func(t *testing.T) string {
		t.Helper()
		_, name, err := openBackupsBucket(t.Context())
		require.NoError(t, err)
		return name
	}
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	assert.Equal(t, testBackupsBucket, open(t))

	config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups = nil
	assert.Empty(t, open(t))
	config.ParsedGeneralConfig.Cloud.DisasterRecovery = nil
	assert.Empty(t, open(t), "only apps have backups")
}

// A sealed-secrets key reader pointed at the same bucket reads only *.gz.
func TestKeyBackupReadersSkipTheRecoveryLock(t *testing.T) {
	assert.Equal(t, []string{"20261201.gz"}, objectstore.TopLevelGzipped([]string{"20261201.gz", recoveryLockObject}))
	assert.NotContains(t, recoveryLockObject, "/", "Velero refuses a bucket with a folder it doesn't know")
}

func TestRecoveryLockScreen(t *testing.T) {
	setUpPivotTest(t)
	record := parseRecoveryLock(otherLock(t, "other"))
	record.By = "someone.with.a.long.name@a-machine-with-a-very-long-name.example.com"
	for _, line := range recoveryLockLines(record, "demo-backups", record.Started.Add(12*time.Minute)) {
		t.Log(line)
		assertFitsScreen(t, line)
	}
	input := takeOverInput("acme")
	input.Focus()
	t.Log("\n" + input.View())
	assert.Contains(t, input.View(), "Type acme to take over")
	assertFitsScreen(t, input.View())
}

func TestRebuildHoldsTheLock(t *testing.T) {
	t.Run("from before commit 1 to after commit 2", func(t *testing.T) {
		messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		bucket := useLockBucket(t)
		writeEmptyGeneralConfig(t)
		commitToKubeAidConfigFn = func(_ context.Context, _ bool, message string, _ clusterFolderChange) error {
			assert.NotNil(t, bucket.content, message)
			*commits = append(*commits, message)
			return nil
		}
		bootstrapClusterFn = func(ctx context.Context, args BootstrapClusterArgs) {
			*bootstraps = append(*bootstraps, args)
			assert.NotNil(t, bucket.content)
			args.AfterAppsUp(ctx)
			assert.Nil(t, bucket.content)
		}
		assert.Empty(t, runStopping(t, messages, func() { RecoverCluster(t.Context(), RecoverClusterArgs{Yes: true}) }))
		assert.Len(t, *commits, 2)
		assert.Len(t, *bootstraps, 1)
	})

	t.Run("commit 1 fails", func(t *testing.T) {
		messages, _, _ := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		bucket := useLockBucket(t)
		writeEmptyGeneralConfig(t)
		commitToKubeAidConfigFn = func(context.Context, bool, string, clusterFolderChange) error { return errors.New("no push") }
		report := runStopping(t, messages, func() { RecoverCluster(t.Context(), RecoverClusterArgs{Yes: true}) })
		assert.Contains(t, report, "no push")
		assert.Nil(t, bucket.content)
	})

	t.Run("the rebuild stops", func(t *testing.T) {
		messages, _, _ := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		bucket := useLockBucket(t)
		writeEmptyGeneralConfig(t)
		bootstrapClusterFn = func(ctx context.Context, _ BootstrapClusterArgs) { stop(ctx, "no servers") }
		runStopping(t, messages, func() { RecoverCluster(t.Context(), RecoverClusterArgs{Yes: true}) })
		assert.NotNil(t, bucket.content)
	})

	t.Run("another run has it", func(t *testing.T) {
		messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		useLockBucket(t).content = otherLock(t, "other")
		readUnfinishedPlanFn = func(context.Context, recoverKind) (*recoveryPlan, error) {
			t.Fatal("read the plan while another run can change it")
			return nil, nil
		}
		report := runStopping(t, messages, func() { RecoverCluster(t.Context(), RecoverClusterArgs{Yes: true}) })
		assert.Contains(t, report, "peer@laptop")
		assert.Empty(t, *commits)
		assert.Empty(t, *bootstraps)
	})
}

func writeEmptyGeneralConfig(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(globals.GeneralConfigFilePath(), []byte("cloud: {}\n"), 0o600))
}

func TestRestoreInPlaceHoldsTheLock(t *testing.T) {
	t.Run("until after commit 2", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		bucket := useLockBucket(t)
		writeEmptyGeneralConfig(t)
		commitToKubeAidConfigFn = func(_ context.Context, _ bool, message string, _ clusterFolderChange) error {
			assert.NotNil(t, bucket.content, message)
			return nil
		}
		assert.Empty(t, w.run(t, RecoverClusterArgs{}))
		assert.Nil(t, bucket.content)
	})

	t.Run("a restore that stops keeps it", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		bucket := useLockBucket(t)
		writeEmptyGeneralConfig(t)
		w.brokenRestore = constants.PostgresInstanceKeycloak
		askAfterFailedRestore = func(databaseRestore, bool, bool) (failedRestoreChoice, error) { return stopHere, nil }
		assert.NotEmpty(t, w.run(t, RecoverClusterArgs{}))
		assert.NotNil(t, bucket.content)
	})

	t.Run("another run has it", func(t *testing.T) {
		w := setUpInPlaceTest(t)
		useLockBucket(t).content = otherLock(t, "other")
		stubCancel(t)
		askTakeOverRecoverFn = func(recoveryLockRecord, string) error { return huh.ErrUserAborted }
		assert.Equal(t, cancelledUnchanged, w.run(t, RecoverClusterArgs{}))
		assertNothingDeleted(t, w)
	})
}

func TestControlPlaneRestoreHoldsTheLock(t *testing.T) {
	t.Run("until it's done", func(t *testing.T) {
		w, messages := setUpEtcdTest(t)
		bucket := useLockBucket(t)
		askControlPlaneConfirm = func(string) error {
			assert.Equal(t, string(recoverKindControlPlane), bucket.record().Kind)
			return nil
		}
		assert.Empty(t, w.run(t, messages))
		assert.Nil(t, bucket.content)
	})

	t.Run("a snapshot that doesn't restore gives it back", func(t *testing.T) {
		w, messages := setUpEtcdTest(t)
		bucket := useLockBucket(t)
		w.fail["cp-1 build"] = errors.New("damaged")
		assert.Contains(t, w.run(t, messages), "damaged")
		assert.Nil(t, bucket.content)
	})

	t.Run("one that stops halfway keeps it", func(t *testing.T) {
		w, messages := setUpEtcdTest(t)
		bucket := useLockBucket(t)
		w.fail["cp-2 stop_control_plane"] = errors.New("still runs")
		assert.Contains(t, w.run(t, messages), "still runs")
		assert.NotNil(t, bucket.content)
	})

	t.Run("another run has it", func(t *testing.T) {
		w, messages := setUpEtcdTest(t)
		useLockBucket(t).content = otherLock(t, "other")
		stubCancel(t)
		askTakeOverRecoverFn = func(recoveryLockRecord, string) error { return huh.ErrUserAborted }
		assert.Equal(t, cancelledUnchanged, w.run(t, messages))
		assert.Empty(t, w.events)
	})
}
