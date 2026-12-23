// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	goGit "github.com/go-git/go-git/v5"
	gitObject "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// fakeBucket is an S3 bucket in memory that honours prefixes, and pages its listings two
// objects at a time.
type fakeBucket struct {
	objects map[string]fakeObject
}

type fakeObject struct {
	body     string
	modified time.Time
}

func (b *fakeBucket) CreateBucket(context.Context, *s3.CreateBucketInput, ...func(*s3.Options)) (*s3.CreateBucketOutput, error) {
	return &s3.CreateBucketOutput{}, nil
}

func (b *fakeBucket) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	return &s3.HeadBucketOutput{}, nil
}

func (b *fakeBucket) ListObjectsV2(_ context.Context, input *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var keys []string
	for key := range b.objects {
		if strings.HasPrefix(key, aws.ToString(input.Prefix)) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)

	start := 0
	if token := aws.ToString(input.ContinuationToken); token != "" {
		start = sort.SearchStrings(keys, token)
	}
	end := min(start+2, len(keys))

	output := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(end < len(keys))}
	for _, key := range keys[start:end] {
		output.Contents = append(output.Contents, s3Types.Object{
			Key: aws.String(key), LastModified: aws.Time(b.objects[key].modified),
		})
	}
	if end < len(keys) {
		output.NextContinuationToken = aws.String(keys[end])
	}
	return output, nil
}

func (b *fakeBucket) GetObject(_ context.Context, input *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	object := b.objects[aws.ToString(input.Key)]
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(object.body))}, nil
}

func backupInfo(status, end string) string {
	return "backup_id=x\nbegin_time=2026-12-20 01:59:00.000000+00:00\nend_time=" + end + "\nstatus=" + status + "\n"
}

func mustUTC(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return parsed
}

// useRecoveryConfig sets up a VPN cluster with managed Keycloak and database backups, with
// Keycloak's backups in revision-2.
func useRecoveryConfig(t *testing.T, kubeAidVersion string) {
	t.Helper()
	useDisasterRecoveryConfig(t, constants.CloudProviderHetzner, vpnClusterWithManagedKeycloak(),
		&config.DisasterRecoveryConfig{
			SealedSecretsBackupsBucketName: "demo-sealed-secrets",
			DatabaseBackups: &config.DatabaseBackupsConfig{
				BucketName: testBackupsBucket,
				Revisions:  map[string]int{constants.PostgresInstanceKeycloak: 2},
			},
		},
		databaseBackupKeys())
	config.ParsedGeneralConfig.Forks.KubeaidFork.Version = kubeAidVersion
	config.ParsedGeneralConfig.Forks.KubeaidConfigFork.Directory = "demo-cluster"
}

func TestParseBackupInfo(t *testing.T) {
	end, done, err := parseBackupInfo(strings.NewReader(backupInfo("DONE", "2026-12-20 02:00:05.123456+01:00")))
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, mustUTC(t, "2026-12-20T01:00:05.123456Z"), end)

	_, done, err = parseBackupInfo(strings.NewReader(backupInfo("FAILED", "")))
	require.NoError(t, err)
	assert.False(t, done, "a failed backup can't be restored")
}

func TestTakeDatabaseInventory(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	modified := func(value string) time.Time { return mustUTC(t, value) }
	bucket := &fakeBucket{objects: map[string]fakeObject{
		"cnpg/keycloak/revision-2/base/20261220T020000/backup.info": {body: backupInfo("DONE", "2026-12-20 02:00:30+00:00")},
		"cnpg/keycloak/revision-2/base/20261221T020000/backup.info": {body: backupInfo("DONE", "2026-12-21 02:00:30+00:00")},
		"cnpg/keycloak/revision-2/base/20261222T020000/backup.info": {body: backupInfo("FAILED", "2026-12-22 02:00:30+00:00")},
		"cnpg/keycloak/revision-2/base/20261221T020000/data.tar":    {},
		"cnpg/keycloak/revision-2/wals/0000000100000000/01.gz":      {modified: modified("2026-12-21T09:00:00Z")},
		"cnpg/keycloak/revision-2/wals/0000000100000000/02.gz":      {modified: modified("2026-12-23T10:41:07Z")},
		"cnpg/keycloak/revision-1/wals/0000000100000000/99.gz":      {modified: modified("2026-12-24T00:00:00Z")},
		"cnpg/keycloak/logical_backups/1766455200.sql.gz":           {modified: modified("2026-12-24T00:00:00Z")},
	}}

	inventories, err := takeDatabaseInventory(context.Background(), bucket)
	require.NoError(t, err)
	require.Len(t, inventories, 2)

	keycloak := inventories[0]
	assert.Equal(t, constants.PostgresInstanceKeycloak, keycloak.instance)
	assert.Equal(t, 2, keycloak.Revision)
	assert.Equal(t, 2, keycloak.BaseBackups, "the failed backup doesn't count")
	assert.Equal(t, mustUTC(t, "2026-12-20T02:00:30Z"), keycloak.Earliest)
	assert.Equal(t, mustUTC(t, "2026-12-23T10:41:07Z"), keycloak.Latest, "the newest WAL in its own folder")

	netbird := inventories[1]
	assert.Equal(t, 1, netbird.Revision)
	assert.False(t, netbird.Restorable())
}

func restorableInventory(t *testing.T) databaseInventory {
	t.Helper()
	return databaseInventory{
		backedUpDatabase: backedUpDatabase{constants.PostgresInstanceKeycloak, constants.NamespaceKeycloak},
		Revision:         2,
		BaseBackups:      2,
		Earliest:         mustUTC(t, "2026-12-20T02:00:30Z"),
		Latest:           mustUTC(t, "2026-12-23T10:41:07Z"),
	}
}

func TestParseTargetTime(t *testing.T) {
	inventory := restorableInventory(t)

	target, err := parseTargetTime(" 2026-12-23 09:00:00 ", inventory)
	require.NoError(t, err)
	assert.Equal(t, mustUTC(t, "2026-12-23T09:00:00Z"), target)

	_, err = parseTargetTime("2026-12-23 11:00:00", inventory)
	require.ErrorContains(t, err, "the backups reach from 2026-12-20 02:00:30 UTC to 2026-12-23 10:41:07 UTC")

	_, err = parseTargetTime("23/12/2026", inventory)
	require.ErrorContains(t, err, "YYYY-MM-DD HH:MM:SS")
}

func TestNewRecoveryPlanWithYes(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	empty := databaseInventory{
		backedUpDatabase: backedUpDatabase{constants.PostgresInstanceNetBird, constants.NamespaceNetBird},
		Revision:         1,
	}

	plan, err := newRecoveryPlan([]databaseInventory{restorableInventory(t), empty}, true)
	require.NoError(t, err)

	require.Len(t, plan.Databases, 2)
	assert.Equal(t, restoreLatest, plan.Databases[0].Restore)
	assert.Equal(t, 2, plan.Databases[0].FromRevision)
	assert.Equal(t, 3, plan.Databases[0].NewRevision)
	assert.Equal(t, restoreEmpty, plan.Databases[1].Restore, "nothing to restore from")
	assert.Zero(t, plan.Databases[1].FromRevision)
	assert.Equal(t, 2, plan.Databases[1].NewRevision, "an empty database needs an empty folder too")
}

func TestNewRecoveryPlanAsks(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	saved := askDatabaseRestore
	t.Cleanup(func() { askDatabaseRestore = saved })
	target := mustUTC(t, "2026-12-23T09:00:00Z")
	askDatabaseRestore = func(inventory databaseInventory) (databaseRestore, error) {
		restore := newDatabaseRestore(inventory, restoreAtTime)
		restore.TargetTime = &target
		return restore, nil
	}

	plan, err := newRecoveryPlan([]databaseInventory{restorableInventory(t)}, false)
	require.NoError(t, err)
	assert.Equal(t, &target, plan.Databases[0].TargetTime)
	assert.Contains(t, strings.Join(planBoxLines(plan), "\n"), "point in time, as of 2026-12-23 09:00:00 UTC · new backups: revision 3")
}

func TestDatabaseRecoveryRefusal(t *testing.T) {
	latest := recoveryPlan{Databases: []databaseRestore{{Restore: restoreLatest}}}
	empty := recoveryPlan{Databases: []databaseRestore{{Restore: restoreEmpty}}}

	useRecoveryConfig(t, "42.0.0")
	assert.Contains(t, databaseRecoveryRefusal(latest), "KubeAid "+constants.OldestDatabaseRecoveryKubeAidVersion+" or newer")
	assert.Empty(t, databaseRecoveryRefusal(empty), "starting empty needs no recovery support")

	config.ParsedGeneralConfig.Forks.KubeaidFork.Version = constants.OldestDatabaseRecoveryKubeAidVersion
	assert.Empty(t, databaseRecoveryRefusal(latest))
}

func readYAML(t *testing.T, file string) map[string]any {
	t.Helper()
	contents, err := os.ReadFile(file)
	require.NoError(t, err)
	var parsed map[string]any
	require.NoError(t, yaml.Unmarshal(contents, &parsed))
	return parsed
}

// initClusterFolder makes a git repo holding the cluster's folder as bootstrap leaves it.
func initClusterFolder(t *testing.T) (repoDir, clusterDir string, workTree *goGit.Worktree) {
	t.Helper()
	repoDir = t.TempDir()
	clusterDir = filepath.Join(repoDir, "k8s", "demo-cluster")
	require.NoError(t, os.MkdirAll(filepath.Join(clusterDir, "argocd-apps"), 0o750))

	files := map[string]string{
		"argocd-apps/values-keycloakx.yaml": "keycloakx:\n  replicas: 1\nglobal:\n  postgresql:\n    revision: 2\n",
		"argocd-apps/values-netbird.yaml":   "global:\n  postgresql:\n    revision: 1\n",
		generalConfigCopyFile:               "cluster:\n  name: demo-cluster\ncloud:\n  disasterRecovery:\n    databaseBackups:\n      bucketName: demo-backups\n",
	}
	for name, contents := range files {
		require.NoError(t, os.WriteFile(filepath.Join(clusterDir, name), []byte(contents), 0o600))
	}

	repo, err := goGit.PlainInit(repoDir, false)
	require.NoError(t, err)
	workTree, err = repo.Worktree()
	require.NoError(t, err)
	return repoDir, clusterDir, workTree
}

func TestRecoveryCommits(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	_, clusterDir, workTree := initClusterFolder(t)

	target := mustUTC(t, "2026-12-23T09:00:00Z")
	keycloak := newDatabaseRestore(restorableInventory(t), restoreAtTime)
	keycloak.TargetTime = &target
	netbird := newDatabaseRestore(databaseInventory{
		backedUpDatabase: backedUpDatabase{constants.PostgresInstanceNetBird, constants.NamespaceNetBird},
		Revision:         1,
	}, restoreEmpty)
	plan := recoveryPlan{Cluster: "demo-cluster", Kind: "disaster-recovery", Databases: []databaseRestore{keycloak, netbird}}

	ctx := context.Background()
	require.NoError(t, recoverySettings(plan)(ctx, clusterDir, "k8s/demo-cluster", workTree))

	keycloakValues := readYAML(t, filepath.Join(clusterDir, "argocd-apps/values-keycloakx.yaml"))
	postgresql := subMap(t, subMap(t, keycloakValues, "global"), "postgresql")
	assert.Equal(t, 3, postgresql["revision"])
	assert.Equal(t, map[string]any{"enabled": true, "revision": 2, "targetTime": "2026-12-23T09:00:00Z"}, postgresql["recover"])
	assert.Equal(t, map[string]any{"replicas": 1}, keycloakValues["keycloakx"], "the rest of the file stays")

	netbirdValues := subMap(t, subMap(t, readYAML(t, filepath.Join(clusterDir, "argocd-apps/values-netbird.yaml")), "global"), "postgresql")
	assert.Equal(t, map[string]any{"revision": 2}, netbirdValues, "starting empty sets only the new folder")

	general := readYAML(t, filepath.Join(clusterDir, generalConfigCopyFile))
	databaseBackups := subMap(t, subMap(t, subMap(t, general, "cloud"), "disasterRecovery"), "databaseBackups")
	assert.Equal(t, map[string]any{"keycloak": 3, "netbird": 2}, databaseBackups["revisions"])

	planFile := readYAML(t, filepath.Join(clusterDir, recoveryPlanFile))
	assert.Equal(t, "demo-cluster", planFile["cluster"])

	// Commit 1 as bootstrap would push it, so commit 2 has a plan file to remove.
	_, err := workTree.Add(".")
	require.NoError(t, err)
	_, err = workTree.Commit("recovery settings", &goGit.CommitOptions{
		Author: &gitObject.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	require.NoError(t, backToNormal(plan)(ctx, clusterDir, "k8s/demo-cluster", workTree))

	postgresql = subMap(t, subMap(t, readYAML(t, filepath.Join(clusterDir, "argocd-apps/values-keycloakx.yaml")), "global"), "postgresql")
	assert.Equal(t, map[string]any{"revision": 3}, postgresql, "the recover settings go; the new folder stays")
	assert.NoFileExists(t, filepath.Join(clusterDir, recoveryPlanFile))

	status, err := workTree.Status()
	require.NoError(t, err)
	assert.Equal(t, goGit.Deleted, status.File("k8s/demo-cluster/"+recoveryPlanFile).Staging,
		"the plan file's removal is staged, since committing stages only files still on disk")
}

func TestRaiseLocalRevisions(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	savedDir, savedContents := globals.ConfigsDirectory, config.GeneralConfigFileContents
	t.Cleanup(func() { globals.ConfigsDirectory, config.GeneralConfigFileContents = savedDir, savedContents })
	globals.ConfigsDirectory = t.TempDir()
	require.NoError(t, os.WriteFile(globals.GeneralConfigFilePath(),
		[]byte("# kept\ncloud:\n  disasterRecovery:\n    databaseBackups:\n      bucketName: demo-backups\n"), 0o600))

	plan := recoveryPlan{Databases: []databaseRestore{{Instance: constants.PostgresInstanceKeycloak, NewRevision: 3}}}
	require.NoError(t, raiseLocalRevisions(context.Background(), plan))

	assert.Equal(t, 3, config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions[constants.PostgresInstanceKeycloak])
	assert.Contains(t, string(config.GeneralConfigFileContents), "keycloak: 3")
	assert.Contains(t, string(config.GeneralConfigFileContents), "# kept", "the operator's comments stay")
}
