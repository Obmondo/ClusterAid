// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
