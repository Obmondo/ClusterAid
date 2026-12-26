// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteRemoteBranch(t *testing.T) {
	origin := t.TempDir()
	repo, err := goGit.PlainInit(origin, true)
	require.NoError(t, err)
	master := seedOrigin(t, origin)
	for _, branch := range []string{"kubeaid-demo-drill", "kubeaid-demo-drill-2"} {
		require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), master)))
	}
	url := "file://" + origin
	exists := func(branch string) bool {
		found, err := RemoteBranchExists(t.Context(), url, branch, nil)
		require.NoError(t, err)
		return found
	}

	require.NoError(t, DeleteRemoteBranch(t.Context(), url, "kubeaid-demo-drill", nil))
	assert.False(t, exists("kubeaid-demo-drill"))
	assert.True(t, exists("kubeaid-demo-drill-2"), "a branch whose name only starts the same stays")

	require.NoError(t, DeleteRemoteBranch(t.Context(), url, "kubeaid-demo-drill", nil), "it's gone already")

	require.ErrorContains(t, DeleteRemoteBranch(t.Context(), url, "master", nil), "is the default branch")
	assert.True(t, exists("master"))
	require.Error(t, DeleteRemoteBranch(t.Context(), url, "", nil))
}
