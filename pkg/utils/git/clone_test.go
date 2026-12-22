// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"path/filepath"
	"testing"

	goGit "github.com/go-git/go-git/v5"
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
