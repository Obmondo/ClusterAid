// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
)

// A clone an earlier run stopped in has no HEAD: it's removed, so the run clones again.
func TestOpenClone(t *testing.T) {
	ctx := context.Background()

	assert.Nil(t, openClone(ctx, filepath.Join(t.TempDir(), "missing")))

	unfinished := t.TempDir()
	_, err := goGit.PlainInit(unfinished, false)
	require.NoError(t, err)
	assert.Nil(t, openClone(ctx, unfinished))
	assert.NoDirExists(t, unfinished)

	repo, _, _ := createTestRepoWithTagAndBranch(t)
	worktree, err := repo.Worktree()
	require.NoError(t, err)
	assert.NotNil(t, openClone(ctx, worktree.Filesystem.Root()), "a finished clone is reused")
}

// The first commit to an empty repo is built beside the clone and moved in once pushed, so a run
// stopped before the push leaves nothing the next one reuses.
func TestInitRepo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	origin := t.TempDir()
	_, err := goGit.PlainInit(origin, true)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "kubeaid-config")
	// What a run stopped before its push left.
	require.NoError(t, os.MkdirAll(filepath.Join(path+".init", ".git"), 0o750))

	repo := initRepo(context.Background(), path, "file://"+origin, nil)
	head, err := repo.Head()
	require.NoError(t, err)
	assert.NoDirExists(t, path+".init")

	originRepo, err := goGit.PlainOpen(origin)
	require.NoError(t, err)
	pushed, err := originRepo.Reference(plumbing.Main, true)
	require.NoError(t, err)
	assert.Equal(t, head.Hash(), pushed.Hash(), "the clone's first commit is on the remote")
}

// A cluster moved to an older KubeAid fetches that tag into the shallow clone of the newer one. Its
// commit must come too, or resetting to it fails with "object not found".
func TestRefreshPinnedRefToAnOlderTag(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	origin, older, _ := createTestRepoWithTagAndBranch(t)
	worktree, err := origin.Worktree()
	require.NoError(t, err)
	newer, err := worktree.Commit("newer release", &goGit.CommitOptions{
		AllowEmptyCommits: true,
		Author:            &object.Signature{Name: "Tester", Email: "tester@example.com", When: time.Now()},
	})
	require.NoError(t, err)
	_, err = origin.CreateTag("42.2.0", newer, nil)
	require.NoError(t, err)

	clone, err := tryShallowClone(ctx, filepath.Join(t.TempDir(), "kubeaid"), "file://"+worktree.Filesystem.Root(),
		plumbing.NewTagReferenceName("42.2.0"), nil)
	require.NoError(t, err)

	cloneTree, err := clone.Worktree()
	require.NoError(t, err)
	refreshPinnedRef(ctx, clone, cloneTree, "v1.2.3", nil)
	hash, err := resolveGitRefToCommitHash(clone, "v1.2.3")
	require.NoError(t, err)
	assert.Equal(t, older, hash)
	_, err = clone.CommitObject(hash)
	require.NoError(t, err, "the older tag's commit was fetched")
	HardResetRepoToRef(ctx, clone, "v1.2.3")
}

// A recovery that gets to its last commit has a report to show, so a failed push is returned to it.
func TestTryAddCommitAndPushChangesReturnsAFailedPush(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	origin := t.TempDir()
	_, err := goGit.PlainInit(origin, true)
	require.NoError(t, err)
	repo := initRepo(ctx, filepath.Join(t.TempDir(), "kubeaid-config"), "file://"+origin, nil)
	workTree, err := repo.Worktree()
	require.NoError(t, err)

	dir := filepath.Join(workTree.Filesystem.Root(), "k8s", config.ParsedGeneralConfig.Forks.KubeaidConfigFork.Directory)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "values.yaml"), []byte("a: 1\n"), 0o600))
	require.NoError(t, os.RemoveAll(origin), "the remote is gone")

	_, err = TryAddCommitAndPushChanges(ctx, repo, workTree, "main", nil, "demo", "back to normal", "main")
	require.ErrorContains(t, err, "pushing the commit")
}
