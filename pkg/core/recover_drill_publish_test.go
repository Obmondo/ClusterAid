// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils"
	gitUtils "github.com/Obmondo/clusteraid/pkg/utils/git"
)

// setUpDrillRepos makes a kubeaid-config origin on this disk with the live folder on its default
// branch, and a drill that's ready to publish to it.
func setUpDrillRepos(t *testing.T, liveFiles ...string) (run *drillRun, origin *goGit.Repository, live plumbing.Hash) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	liveConfig := useDrillConfig(t)
	kubeAidDir, liveDir := writeLiveFolder(t)

	originDir := filepath.Join(t.TempDir(), "demo", "kubeaid-config")
	origin, err := goGit.PlainInit(originDir, false)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(originDir, "k8s"), 0o750))
	require.NoError(t, os.CopyFS(filepath.Join(originDir, "k8s", "demo-cluster"), os.DirFS(liveDir)))
	for _, file := range liveFiles {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(originDir, file)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(originDir, file), []byte("a: b\n"), 0o600))
	}
	workTree, err := origin.Worktree()
	require.NoError(t, err)
	_, err = workTree.Add("k8s")
	require.NoError(t, err)
	live, err = workTree.Commit("live", &goGit.CommitOptions{
		Author: &object.Signature{Name: "Tester", Email: "tester@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	liveConfig.Forks.KubeaidConfigFork.ParsedURL, err = gitUtils.ParseURL(liveConfig.Forks.KubeaidConfigFork.URL)
	liveConfig.Forks.KubeaidConfigFork.URL = "file://" + originDir
	require.NoError(t, err)
	liveConfig.Forks.KubeaidFork.ParsedURL, err = gitUtils.ParseURL(liveConfig.Forks.KubeaidFork.URL)
	require.NoError(t, err)

	origTemp, origClone, origSeal := constants.TempDirectory, cloneAndCheckKubeAidFn, sealDrillSecretFn
	origConfigClone := cloneKubeAidConfigFn
	origPushAccess := pushKeyAccessFn
	t.Cleanup(func() {
		constants.TempDirectory, cloneAndCheckKubeAidFn, sealDrillSecretFn = origTemp, origClone, origSeal
		pushKeyAccessFn = origPushAccess
		cloneKubeAidConfigFn = origConfigClone
	})
	pushKeyAccessFn = func(context.Context, transport.AuthMethod) error { return nil }
	cloneAndCheckKubeAidFn = func(context.Context, transport.AuthMethod, bool, bool) {
		require.NoError(t, os.MkdirAll(utils.GetKubeAidDir(), 0o750))
		require.NoError(t, os.CopyFS(utils.GetKubeAidDir(), os.DirFS(kubeAidDir)))
	}
	cloneKubeAidConfigFn = func(context.Context, transport.AuthMethod) {
		_, err := goGit.PlainClone(utils.GetKubeAidConfigDir(), false, &goGit.CloneOptions{URL: "file://" + originDir})
		require.NoError(t, err)
	}
	sealDrillSecretFn = func(_ context.Context, file string, _ []byte) error {
		return os.WriteFile(file, []byte("kind: SealedSecret\nmetadata:\n  name: sealed\n"), 0o600)
	}

	plan := testDrillPlan(t, liveConfig)
	home, err := createDrillHome(t.TempDir(), plan)
	require.NoError(t, err)
	run = &drillRun{plan: plan, home: home, live: liveConfig}
	config.ParsedGeneralConfig = drillConfig(liveConfig, plan)
	constants.TempDirectory = home.workspace()
	return run, origin, live
}

func TestDrillPublishesOnlyItsOwnFolderAndBranch(t *testing.T) {
	run, origin, live := setUpDrillRepos(t)
	require.NoError(t, run.prepareFiles(t.Context(), nil))
	require.NoError(t, run.publish(t.Context(), nil))

	defaultHead, err := origin.Head()
	require.NoError(t, err)
	assert.Equal(t, live, defaultHead.Hash(), "the default branch didn't move")

	branch, err := origin.Reference(plumbing.NewBranchReferenceName(testDrillBranch), true)
	require.NoError(t, err)
	commit, err := origin.CommitObject(branch.Hash())
	require.NoError(t, err)
	stats, err := commit.Stats()
	require.NoError(t, err)
	require.NotEmpty(t, stats)
	for _, stat := range stats {
		assert.True(t, strings.HasPrefix(stat.Name, "k8s/"+testDrill+"/"), stat.Name)
	}

	recorded, err := readDrillHome(run.home.dir)
	require.NoError(t, err)
	assert.Equal(t, testDrillBranch, recorded.record.Branch)

	// The drill cluster shares what the management cluster published.
	require.NoError(t, run.publish(t.Context(), nil))
	after, err := origin.Reference(plumbing.NewBranchReferenceName(testDrillBranch), true)
	require.NoError(t, err)
	assert.Equal(t, branch.Hash(), after.Hash())
}

func TestDrillRefusesABranchOrFolderItDidntMake(t *testing.T) {
	t.Run("the branch", func(t *testing.T) {
		run, origin, live := setUpDrillRepos(t)
		require.NoError(t, origin.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(testDrillBranch), live)))
		require.ErrorContains(t, run.prepareFiles(t.Context(), nil), "already has a branch")
		assert.Empty(t, run.home.record.Branch, "the cleanup deletes only a recorded branch")
	})
	t.Run("the folder", func(t *testing.T) {
		run, _, _ := setUpDrillRepos(t, "k8s/"+testDrill+"/a.yaml")
		require.ErrorContains(t, run.prepareFiles(t.Context(), nil), "already has a folder")
	})
}

func TestDrillFilesThatArentIsolatedArentPushed(t *testing.T) {
	run, origin, _ := setUpDrillRepos(t)
	require.NoError(t, run.prepareFiles(t.Context(), nil))
	table(run.databases[0].values, "global", "postgresql")["backups"] = map[string]any{"enabled": true}

	require.ErrorContains(t, run.publish(t.Context(), nil), "weren't pushed")
	_, err := origin.Reference(plumbing.NewBranchReferenceName(testDrillBranch), true)
	require.ErrorIs(t, err, plumbing.ErrReferenceNotFound)
	assert.Empty(t, run.home.record.Branch)
}
