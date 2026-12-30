// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

// setUpRecoverTest is setUpPivotTest for recover: nothing on this machine is looked at, listened
// to or deleted, and the keys and the bootstrap are stubbed. Returns the stop messages and what
// the bootstrap was called with. Mutates package state — sequential only.
func setUpRecoverTest(t *testing.T, provider string) (*[]string, *[]BootstrapClusterArgs) {
	t.Helper()
	messages := setUpPivotTest(t)
	useLockBucket(t)

	origProvider, origSecrets, origTemp := globals.CloudProviderName, config.ParsedSecretsConfig, constants.TempDirectory
	origRead, origBootstrap, origInterrupt := readSealedSecretsKeyBackupsFn, bootstrapClusterFn, onInterruptFn
	origExists, origDelete, origRemove := k3dClusterExistsFn, deleteK3DClusterFn, removeAllFn
	origUnfinished, origServers, origFolder := readUnfinishedPlanFn, runningClusterServersFn, readDatabaseInventoryFn
	origClusterFolder, origConfirm, origTerminal := readClusterFolderFn, askTypedClusterName, stdinIsTerminal
	origRobot, origEKS := bareMetalCloudFn, oldEKSClusterFn
	t.Cleanup(func() {
		globals.CloudProviderName, config.ParsedSecretsConfig, constants.TempDirectory = origProvider, origSecrets, origTemp
		readSealedSecretsKeyBackupsFn, bootstrapClusterFn, onInterruptFn = origRead, origBootstrap, origInterrupt
		k3dClusterExistsFn, deleteK3DClusterFn, removeAllFn = origExists, origDelete, origRemove
		readUnfinishedPlanFn, runningClusterServersFn, readDatabaseInventoryFn = origUnfinished, origServers, origFolder
		readClusterFolderFn, askTypedClusterName, stdinIsTerminal = origClusterFolder, origConfirm, origTerminal
		bareMetalCloudFn, oldEKSClusterFn = origRobot, origEKS
	})

	globals.CloudProviderName = provider
	config.ParsedSecretsConfig = &config.SecretsConfig{}
	constants.TempDirectory = filepath.Join(t.TempDir(), "absent")
	onInterruptFn = func(func()) func() { return func() {} }
	k3dClusterExistsFn = func(context.Context, string) (bool, error) { return false, nil }
	deleteK3DClusterFn = func(context.Context, string) error { t.Fatal("deleted k3d"); return nil }
	removeAllFn = func(string) error { t.Fatal("deleted the folder"); return nil }

	readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
		return []kubernetes.SealedSecretsKeyBackup{{Name: "20261201.gz", Content: []byte("{}")}}, nil
	}
	readClusterFolderFn = func(context.Context) (clusterFolder, error) { return clusterFolder{}, nil }
	haveValuesFiles(t)
	readUnfinishedPlanFn = func(context.Context, recoverKind) (*recoveryPlan, error) { return nil, nil }
	runningClusterServersFn = func(context.Context, string) ([]string, error) { return nil, nil }
	askTypedClusterName = func(string) error { return nil }
	stdinIsTerminal = func() bool { return true }
	bareMetalCloudFn = func() (bareMetalCloud, error) { return nil, errors.New("no Robot account in this test") }
	oldEKSClusterFn = func(context.Context, string) (awsCloudProvider.EKSLeft, error) {
		return awsCloudProvider.EKSLeft{}, nil
	}
	bootstraps := &[]BootstrapClusterArgs{}
	bootstrapClusterFn = func(_ context.Context, args BootstrapClusterArgs) {
		*bootstraps = append(*bootstraps, args)
	}
	return messages, bootstraps
}

func withDisasterRecovery(kubeAidVersion string) {
	config.ParsedGeneralConfig.Forks.KubeaidFork.Version = kubeAidVersion
	config.ParsedGeneralConfig.Cloud.DisasterRecovery = &config.DisasterRecoveryConfig{
		SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "acme-sealed-secrets"},
	}
}

// Recover restores from the disaster-recovery backups clusteraid sets up only on AWS and
// Azure. Every other provider stops with a report naming it, before anything is read or
// bootstrapped; AWS and Azure get past that, to the check for the backups' config.
func TestRecoverClusterStopsWithoutDisasterRecoveryBackups(t *testing.T) {
	testCases := []struct {
		provider   string
		allowLocal string
		wantReport string
	}{
		{provider: constants.CloudProviderHetzner, wantReport: "disasterRecovery"},
		{provider: constants.CloudProviderBareMetal, wantReport: "bare-metal"},
		{provider: constants.CloudProviderLocal, wantReport: "local"},
		{provider: constants.CloudProviderLocal, allowLocal: "1", wantReport: "local"},
		{provider: constants.CloudProviderLocal, allowLocal: "true", wantReport: "disasterRecovery"},
		{provider: constants.CloudProviderAWS, wantReport: "disasterRecovery"},
		{provider: constants.CloudProviderAzure, wantReport: "disasterRecovery"},
	}
	for _, tc := range testCases {
		t.Run(tc.provider+" "+tc.allowLocal, func(t *testing.T) {
			messages, bootstraps := setUpRecoverTest(t, tc.provider)
			t.Setenv(constants.EnvNameTestAllowLocalRecover, tc.allowLocal)
			stdinIsTerminal = func() bool { return false }

			report := runStopping(t, messages, func() {
				RecoverCluster(context.Background(), RecoverClusterArgs{ManagementClusterName: "mgmt-acme"})
			})

			assert.Contains(t, report, tc.wantReport)
			assert.Empty(t, *bootstraps)
		})
	}
}

func TestRecoverClusterStopsOnAnOldKubeAid(t *testing.T) {
	messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
	withDisasterRecovery("40.0.0")
	stdinIsTerminal = func() bool { return false }
	readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
		t.Fatal("read the keys before checking the KubeAid version")
		return nil, nil
	}

	report := runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{})
	})

	assert.Contains(t, report, "KubeAid 40.0.0")
	assert.Contains(t, report, "Move the cluster to KubeAid "+constants.OldestSupportedKubeAidVersion+" or newer")
	assert.Empty(t, *bootstraps)
}

func TestRecoverClusterStopsWithoutKeyBackups(t *testing.T) {
	for name, read := range map[string]func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error){
		"the bucket can't be read": func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
			return nil, errors.New("access denied")
		},
		"the bucket is empty": func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
			return nil, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
			withDisasterRecovery("42.0.0")
			readSealedSecretsKeyBackupsFn = read

			report := runStopping(t, messages, func() {
				RecoverCluster(context.Background(), RecoverClusterArgs{})
			})

			assert.Contains(t, report, "Nothing was changed")
			assert.Empty(t, *bootstraps)
		})
	}
}

// The keys go to the bootstrap in memory; with no Velero bucket there's nothing more to restore.
func TestRecoverClusterHandsTheKeysToTheBootstrap(t *testing.T) {
	messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
	withDisasterRecovery("42.0.0")

	report := runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{ManagementClusterName: "mgmt-acme", Yes: true})
	})

	assert.Empty(t, report)
	require.Len(t, *bootstraps, 1)
	args := (*bootstraps)[0].CreateDevEnvArgs
	assert.True(t, args.IsPartOfDisasterRecovery)
	assert.Equal(t, "mgmt-acme", args.ManagementClusterName)
	assert.Equal(t, []kubernetes.SealedSecretsKeyBackup{{Name: "20261201.gz", Content: []byte("{}")}},
		args.SealedSecretsKeyBackups)
}

func TestKubeAidVersionTooOld(t *testing.T) {
	t.Parallel()

	tests := []struct {
		version   string
		wantOld   bool
		wantKnown bool
	}{
		{version: "41.0.0", wantOld: true, wantKnown: true},
		{version: "v0.21.5", wantOld: true, wantKnown: true},
		{version: constants.OldestSupportedKubeAidVersion, wantKnown: true},
		{version: "41.2.0", wantKnown: true},
		{version: "v42.0.0", wantKnown: true},
		{version: "main"},
		{version: "kd-32.9.1"},
	}
	for _, tc := range tests {
		t.Run(tc.version, func(t *testing.T) {
			t.Parallel()
			tooOld, known := kubeAidVersionTooOld(tc.version)
			assert.Equal(t, tc.wantOld, tooOld)
			assert.Equal(t, tc.wantKnown, known)
		})
	}
}

func TestCheckKubeAidVersion_LetsThroughWhatItCantCompare(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"", "main", "41.1.0"} {
		assert.NoError(t, checkKubeAidVersion(context.Background(), version), version)
	}
}

// Mutates package state — sequential only.
func TestRecoverLeftovers(t *testing.T) {
	setUp := func(t *testing.T, provider string, k3dExists bool) (folder string, deleted *[]string) {
		t.Helper()
		setUpRecoverTest(t, provider)
		folder = filepath.Join(t.TempDir(), "workspace")
		require.NoError(t, os.MkdirAll(folder, 0o750))
		constants.TempDirectory = folder

		deleted = &[]string{}
		k3dClusterExistsFn = func(_ context.Context, name string) (bool, error) { return k3dExists && name == "mgmt-acme", nil }
		deleteK3DClusterFn = func(_ context.Context, name string) error {
			*deleted = append(*deleted, "k3d "+name)
			return nil
		}
		removeAllFn = func(path string) error {
			*deleted = append(*deleted, "folder "+path)
			return nil
		}
		return folder, deleted
	}

	t.Run("--yes deletes the k3d cluster and the folder, once", func(t *testing.T) {
		folder, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(true, false, false)
		leftovers := newRecoverLeftovers("", c)

		leftovers.offerToDelete(context.Background())
		leftovers.offerToDelete(context.Background())

		assert.Equal(t, []string{"k3d mgmt-acme", "folder " + folder}, *deleted)
		assert.Empty(t, recorded.asked)
	})

	t.Run("another run here owns them: --yes deletes nothing either", func(t *testing.T) {
		_, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(true, false, false)
		saved := globals.ConfigsDirectory
		t.Cleanup(func() { globals.ConfigsDirectory = saved })
		globals.ConfigsDirectory = t.TempDir()
		// The other run has the note locked, as a run in another process does.
		other, busy := lockLocalFile(os.O_CREATE)
		require.NotNil(t, other)
		require.False(t, busy)
		t.Cleanup(func() { _ = other.Close() })

		newRecoverLeftovers("", c).offerToDelete(context.Background())

		assert.Empty(t, *deleted)
		assert.Empty(t, recorded.asked)
	})

	t.Run("asks on a terminal, and Keep deletes nothing", func(t *testing.T) {
		_, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(false, true, false)

		newRecoverLeftovers("", c).offerToDelete(context.Background())

		require.Len(t, recorded.asked, 1)
		assert.Equal(t, "Delete them now?", recorded.asked[0].question)
		assert.Equal(t, "Delete", recorded.asked[0].affirmative)
		assert.Empty(t, *deleted)
	})

	t.Run("after Ctrl+C, asks nothing and deletes nothing, even with --yes", func(t *testing.T) {
		_, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(true, true, false)
		leftovers := newRecoverLeftovers("", c)
		leftovers.stopped.Store(true)

		leftovers.offerToDelete(context.Background())

		assert.Empty(t, recorded.asked)
		assert.Empty(t, *deleted)
	})

	t.Run("without a terminal, deletes nothing", func(t *testing.T) {
		_, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(false, false, false)

		newRecoverLeftovers("", c).offerToDelete(context.Background())

		assert.Empty(t, recorded.asked)
		assert.Empty(t, *deleted)
	})

	t.Run("on Local, the k3d cluster is the cluster, not a leftover", func(t *testing.T) {
		folder, deleted := setUp(t, constants.CloudProviderLocal, true)
		c, _ := testConsent(true, false, false)

		newRecoverLeftovers("", c).offerToDelete(context.Background())

		assert.Equal(t, []string{"folder " + folder}, *deleted)
	})

	t.Run("lists the k3d cluster with why it matters", func(t *testing.T) {
		folder, _ := setUp(t, constants.CloudProviderAWS, true)

		found := newRecoverLeftovers("", consent{}).find(context.Background())

		lines := leftoverLines(found)
		require.Len(t, lines, 2)
		assert.Contains(t, lines[0], "mgmt-acme")
		assert.Contains(t, lines[0], "holds the sealed-secrets keys")
		assert.Contains(t, lines[1], folder)
		assert.Contains(t, keptLeftoversNote(found, ""), "k3d cluster delete mgmt-acme")
	})

	t.Run("a stop runs the offer on its way out", func(t *testing.T) {
		messages, _ := setUpRecoverTest(t, constants.CloudProviderHetzner)
		folder := filepath.Join(t.TempDir(), "workspace")
		require.NoError(t, os.MkdirAll(folder, 0o750))
		constants.TempDirectory = folder
		removed := []string{}
		removeAllFn = func(path string) error { removed = append(removed, path); return nil }

		runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Yes: true})
		})

		assert.Equal(t, []string{folder}, removed)
	})
}

// setUpDatabaseRecoverTest is setUpRecoverTest on a Hetzner VPN cluster whose databases back up,
// with the bucket's inventory and the kubeaid-config commits stubbed. Returns the stop messages,
// the bootstrap's args and each commit's message.
func setUpDatabaseRecoverTest(t *testing.T, kubeAidVersion string) (*[]string, *[]BootstrapClusterArgs, *[]string) {
	t.Helper()
	messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderHetzner)
	useRecoveryConfig(t, kubeAidVersion)

	savedInventory, savedCommit, savedTerminal := takeDatabaseInventoryFn, commitToKubeAidConfigFn, stdinIsTerminal
	savedDir, savedContents := globals.ConfigsDirectory, config.GeneralConfigFileContents
	t.Cleanup(func() {
		takeDatabaseInventoryFn, commitToKubeAidConfigFn, stdinIsTerminal = savedInventory, savedCommit, savedTerminal
		globals.ConfigsDirectory, config.GeneralConfigFileContents = savedDir, savedContents
	})

	globals.ConfigsDirectory = t.TempDir()
	require.NoError(t, os.WriteFile(globals.GeneralConfigFilePath(), []byte("cloud: {}\n"), 0o600))

	takeDatabaseInventoryFn = func(context.Context) ([]databaseInventory, error) {
		return []databaseInventory{restorableInventory(t)}, nil
	}
	stdinIsTerminal = func() bool { return true }
	commits := &[]string{}
	commitToKubeAidConfigFn = func(_ context.Context, _ bool, message string, _ clusterFolderChange) error {
		*commits = append(*commits, message)
		return nil
	}
	return messages, bootstraps, commits
}

// Commit 1 lands before the rebuild, and commit 2 once the apps are up.
func TestRecoverClusterCommitsAroundTheRebuild(t *testing.T) {
	messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)

	report := runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{Yes: true})
	})

	assert.Empty(t, report)
	require.Len(t, *bootstraps, 1)
	assert.Equal(t, []string{"recovery settings"}, *commits, "commit 1 comes before the rebuild")
	assert.Equal(t, 3, config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions[constants.PostgresInstanceKeycloak])

	require.NotNil(t, (*bootstraps)[0].AfterAppsUp)
	(*bootstraps)[0].AfterAppsUp(context.Background())
	assert.Equal(t, []string{"recovery settings", "back to normal after the recovery"}, *commits)
}

// Everything but the last commit is done when it fails: the report says so, and how to finish.
func TestRecoverClusterLastCommitFails(t *testing.T) {
	messages, bootstraps, _ := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	runStopping(t, messages, func() { RecoverCluster(context.Background(), RecoverClusterArgs{Yes: true}) })
	require.Len(t, *bootstraps, 1)

	commitToKubeAidConfigFn = func(context.Context, bool, string, clusterFolderChange) error {
		return errors.New("invalid pkt-len found")
	}
	report := runStopping(t, messages, func() { (*bootstraps)[0].AfterAppsUp(context.Background()) })
	assert.Contains(t, report, "is back and its databases are restored, but kubeaid-config isn't back to normal")
	assert.Contains(t, report, "the last commit failed: invalid pkt-len found")
	assert.Contains(t, report, "Make it yourself: remove recovery-plan.yaml and the global.postgresql.recover settings")
}

func TestRecoverClusterStopsBeforeAnyChange(t *testing.T) {
	t.Run("no terminal to ask on", func(t *testing.T) {
		messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		stdinIsTerminal = func() bool { return false }

		report := runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{})
		})

		assert.Contains(t, report, "Nothing was changed. Run recover in a terminal")
		assert.Empty(t, *commits)
		assert.Empty(t, *bootstraps)
	})

	t.Run("KubeAid can't restore a database", func(t *testing.T) {
		messages, bootstraps, commits := setUpDatabaseRecoverTest(t, "42.0.0")

		report := runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Yes: true})
		})

		assert.Contains(t, report, "KubeAid "+constants.OldestDatabaseRecoveryKubeAidVersion+" or newer")
		assert.Empty(t, *commits)
		assert.Empty(t, *bootstraps)
	})
}

// A cluster without database backups is rebuilt only once its name is typed, too.
func TestRecoverClusterConfirmsWithoutDatabaseBackups(t *testing.T) {
	setUp := func(t *testing.T) (*[]string, *[]BootstrapClusterArgs) {
		t.Helper()
		messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
		withDisasterRecovery("42.0.0")
		stdinIsTerminal = func() bool { return true }
		return messages, bootstraps
	}
	runWith := func(t *testing.T, messages *[]string, args RecoverClusterArgs) string {
		t.Helper()
		return runStopping(t, messages, func() { RecoverCluster(context.Background(), args) })
	}
	run := func(t *testing.T, messages *[]string) string {
		t.Helper()
		return runWith(t, messages, RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
	}

	t.Run("confirmed", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		asked := ""
		askTypedClusterName = func(name string) error { asked = name; return nil }

		assert.Empty(t, run(t, messages))
		assert.Equal(t, config.ParsedGeneralConfig.Cluster.Name, asked)
		assert.Len(t, *bootstraps, 1)
	})

	t.Run("cancelled", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		cancelled := stubCancel(t)
		askTypedClusterName = func(string) error { return huh.ErrUserAborted }

		run(t, messages)
		assert.Equal(t, 1, *cancelled)
		assert.Empty(t, *bootstraps)
	})

	t.Run("--yes doesn't confirm it", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		cancelled := stubCancel(t)
		askTypedClusterName = func(string) error { return huh.ErrUserAborted }

		runWith(t, messages, RecoverClusterArgs{Yes: true})
		assert.Equal(t, 1, *cancelled)
		assert.Empty(t, *bootstraps)
	})

	for _, yes := range []bool{false, true} {
		t.Run(fmt.Sprintf("no terminal, --yes=%t", yes), func(t *testing.T) {
			messages, bootstraps := setUp(t)
			stdinIsTerminal = func() bool { return false }
			savedOpen := openBackupsBucketFn
			t.Cleanup(func() { openBackupsBucketFn = savedOpen })
			openBackupsBucketFn = func(context.Context) (objectstore.Bucket, string, error) {
				t.Error("opened the backups bucket, for the lock")
				return nil, "", nil
			}
			readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
				t.Error("read the key backups")
				return nil, nil
			}

			got := runWith(t, messages, RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery), Yes: yes})
			assert.Contains(t, got, "Nothing was changed. Run recover in a terminal")
			assert.Empty(t, *bootstraps)
		})
	}

	t.Run("kubeaid-config can't be read", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		readClusterFolderFn = func(context.Context) (clusterFolder, error) { return clusterFolder{}, errors.New("no key") }

		assert.Contains(t, run(t, messages), "no key. Nothing was changed.")
		assert.Empty(t, *bootstraps)
	})
}

func haveValuesFiles(t *testing.T) {
	t.Helper()
	saved := missingValuesFilesFn
	t.Cleanup(func() { missingValuesFilesFn = saved })
	missingValuesFilesFn = func([]backedUpDatabase) []backedUpDatabase { return nil }
}

// "Run it again" picks the same kind, on the same config, the same way.
func TestRecoverRerunCommand(t *testing.T) {
	dir := t.TempDir()
	got := recoverRerunCommand(dir, "demo-cluster", recoverKindDisasterRecovery, true, "")
	assert.Contains(t, got, "cluster recover --configs-directory "+dir)
	assert.Contains(t, got, "--kind disaster-recovery")
	assert.True(t, strings.HasSuffix(got, " --skip-pr-workflow"), got)
	assert.NotContains(t, got, "management-cluster-name", "the default needs no flag")

	got = recoverRerunCommand(dir, "demo-cluster", recoverKindRestoreInPlace, false, "mgmt-demo")
	assert.NotContains(t, got, "skip-pr-workflow")
	assert.Contains(t, got, "--management-cluster-name mgmt-demo", "a rebuild carries on with the same k3d cluster")
}

// Key backups in a folder of the bucket aren't read unless bucketName names it, so the refusal says
// which folders there are.
func TestNoKeyBackupsNamesTheFolders(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	savedRead, savedFolders := readSealedSecretsKeyBackupsFn, keyBackupFoldersFn
	t.Cleanup(func() { readSealedSecretsKeyBackupsFn, keyBackupFoldersFn = savedRead, savedFolders })
	readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) { return nil, nil }
	keyBackupFoldersFn = func(context.Context) ([]string, error) { return []string{"sealed-secret/"}, nil }

	_, refusal := keyBackupsToRestore(context.Background())
	assert.Contains(t, refusal, "holds no key backups")
	assert.Contains(t, refusal, "It has 1 folder: sealed-secret/")
	assert.Contains(t, refusal, "such as demo-sealed-secrets/sealed-secret, and run recover again")

	keyBackupFoldersFn = func(context.Context) ([]string, error) { return nil, nil }
	_, refusal = keyBackupsToRestore(context.Background())
	assert.NotContains(t, refusal, "It has")
}

// After Ctrl+C, what's on this machine is what the rerun carries on with, so it isn't to be deleted yet.
func TestStoppedLeftoversNote(t *testing.T) {
	note := stoppedLeftoversNote([]leftover{{command: "k3d cluster delete mgmt-acme"}})
	assert.Contains(t, note, "running recover again uses them")
	assert.Contains(t, note, "Once the recovery is done, delete them")
	assert.Contains(t, note, "k3d cluster delete mgmt-acme")
	assert.NotContains(t, note, "before you leave this machine")
}
