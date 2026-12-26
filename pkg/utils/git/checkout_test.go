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

// The files on disk must be the ones just fetched: with --skip-pr-workflow the next commit is made
// from them, so older ones would undo what others pushed.
func TestCheckoutToDefaultBranchUpdatesTheFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	origin, clone := t.TempDir(), t.TempDir()
	_, err := goGit.PlainInit(origin, true)
	require.NoError(t, err)
	seedOrigin(t, origin)
	repo, err := goGit.PlainClone(clone, false, &goGit.CloneOptions{URL: "file://" + origin})
	require.NoError(t, err)
	workTree, err := repo.Worktree()
	require.NoError(t, err)

	const values, added = "k8s/test/values.yaml", "k8s/test/added.yaml"
	pushed := commitOn(t, origin, "master", map[string]string{values: "theirs", added: "theirs"}, plumbing.ZeroHash)

	CheckoutToDefaultBranchAndFetchUpdates(context.Background(), repo, workTree, nil)

	head, err := repo.Head()
	require.NoError(t, err)
	assert.Equal(t, pushed, head.Hash())
	for _, file := range []string{values, added} {
		content, err := os.ReadFile(filepath.Join(clone, file)) //nolint:gosec // A file in the test's own folder.
		if assert.NoError(t, err) {
			assert.Equal(t, "theirs", string(content))
		}
	}
	status, err := workTree.Status()
	require.NoError(t, err)
	assert.True(t, status.IsClean(), "a commit now would undo what others pushed:\n%s", status)
}
