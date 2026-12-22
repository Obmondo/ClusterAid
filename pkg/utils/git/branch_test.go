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
	goGitConfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A rerun after a stopped run starts its pull request branch over and replaces it on the remote,
// so the open pull request gets the new commit. The default branch is left as it is.
func TestPRBranchRerunReplacesTheBranch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()

	origin := t.TempDir()
	_, err := goGit.PlainInit(origin, true)
	require.NoError(t, err)
	master := seedOrigin(t, origin)

	clone := t.TempDir()
	repo, err := goGit.PlainClone(clone, false, &goGit.CloneOptions{URL: "file://" + origin})
	require.NoError(t, err)
	workTree, err := repo.Worktree()
	require.NoError(t, err)

	branch := PRBranch("test", "setup")
	assert.Equal(t, "kubeaid-test-setup", branch)
	assert.NotEqual(t, PRBranch("prod-eu", "setup"), PRBranch("prod-us", "setup"),
		"two clusters named prod in different folders don't share a branch")
	push := func(values string) plumbing.Hash {
		CreateAndCheckoutToBranch(ctx, repo, branch, workTree, nil)
		path := filepath.Join(clone, "k8s", "test", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(values), 0o600))
		hash := commitAll(t, workTree)
		require.NoError(t, repo.Push(&goGit.PushOptions{
			RemoteName: "origin", RefSpecs: []goGitConfig.RefSpec{pushRefSpec(branch, "master")},
		}))
		return hash
	}
	first := push("one\n")
	rerun := push("two\n")

	originRepo, err := goGit.PlainOpen(origin)
	require.NoError(t, err)
	pushed, err := originRepo.Reference(plumbing.NewBranchReferenceName(branch), true)
	require.NoError(t, err)
	assert.Equal(t, rerun, pushed.Hash(), "the rerun's commit replaced the branch")

	commit, err := originRepo.CommitObject(rerun)
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{master}, commit.ParentHashes, "started over from the default branch, not on top of the first run")
	assert.NotEqual(t, first, rerun)

	defaultBranch, err := originRepo.Reference(plumbing.Master, true)
	require.NoError(t, err)
	assert.Equal(t, master, defaultBranch.Hash(), "the default branch isn't touched")
	assert.Equal(t, "refs/heads/master:refs/heads/master", pushRefSpec("master", "master").String(), "never forced")
}

func commitAll(t *testing.T, workTree *goGit.Worktree) plumbing.Hash {
	t.Helper()
	require.NoError(t, workTree.AddGlob("."))
	hash, err := workTree.Commit("change", &goGit.CommitOptions{
		Author: &object.Signature{Name: "Tester", Email: "tester@example.com", When: time.Now()},
	})
	require.NoError(t, err)
	return hash
}

// seedOrigin pushes one commit to the bare repo's master and returns it.
func seedOrigin(t *testing.T, origin string) plumbing.Hash {
	t.Helper()
	dir := t.TempDir()
	repo, err := goGit.PlainInit(dir, false)
	require.NoError(t, err)
	workTree, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("config\n"), 0o600))
	_, err = workTree.Add("README.md")
	require.NoError(t, err)
	hash, err := workTree.Commit("first", &goGit.CommitOptions{
		Author: &object.Signature{Name: "Tester", Email: "tester@example.com", When: time.Now()},
	})
	require.NoError(t, err)
	_, err = repo.CreateRemote(&goGitConfig.RemoteConfig{Name: "origin", URLs: []string{origin}})
	require.NoError(t, err)
	require.NoError(t, repo.Push(&goGit.PushOptions{RemoteName: "origin"}))
	return hash
}
