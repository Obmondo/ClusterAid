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
// so the open pull request gets the new commit. Not once someone else pushed to it. The default
// branch is left as it is.
func TestPRBranchRerunReplacesTheBranch(t *testing.T) {
	// No global git config : commits get clusteraid's own identity (see OperatorAttribution).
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

	// One run, as AddCommitAndPushChanges does it : a plain push, and on a rerun the branch is
	// replaced only when it holds clusteraid's commits alone.
	run := func(values string) (plumbing.Hash, []string) {
		CreateAndCheckoutToBranch(ctx, repo, branch, workTree, nil)
		path := filepath.Join(clone, "k8s", "test", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(values), 0o600))
		require.NoError(t, workTree.AddGlob("."))
		author, message := OperatorAttribution("(cluster/test) : created / updated KubeAid config files")
		hash, err := workTree.Commit(message, &goGit.CommitOptions{Author: author})
		require.NoError(t, err)

		err = pushBranch(ctx, repo, branch, nil, false)
		if !nonFastForward(err) {
			require.NoError(t, err)
			return hash, nil
		}
		others, err := commitsNotByClusteraid(ctx, repo, branch, "master", nil)
		require.NoError(t, err)
		if len(others) == 0 {
			require.NoError(t, pushBranch(ctx, repo, branch, nil, true))
		}
		return hash, others
	}

	originRepo, err := goGit.PlainOpen(origin)
	require.NoError(t, err)
	remoteTip := func() plumbing.Hash {
		ref, err := originRepo.Reference(plumbing.NewBranchReferenceName(branch), true)
		require.NoError(t, err)
		return ref.Hash()
	}

	first, _ := run("one\n")
	rerun, others := run("two\n")
	assert.Empty(t, others)
	assert.Equal(t, rerun, remoteTip(), "the rerun's commit replaced the branch")
	commit, err := originRepo.CommitObject(rerun)
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{master}, commit.ParentHashes, "started over from the default branch, not on top of the first run")
	assert.NotEqual(t, first, rerun)

	// A reviewer pushes a fixup to the open pull request : the next rerun leaves the branch alone.
	reviewer := t.TempDir()
	reviewerRepo, err := goGit.PlainClone(reviewer, false, &goGit.CloneOptions{
		URL: "file://" + origin, ReferenceName: plumbing.NewBranchReferenceName(branch),
	})
	require.NoError(t, err)
	reviewerTree, err := reviewerRepo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(reviewer, "fixup"), []byte("x\n"), 0o600))
	fixup := commitAll(t, reviewerTree)
	require.NoError(t, reviewerRepo.Push(&goGit.PushOptions{RemoteName: "origin"}))

	_, others = run("three\n")
	assert.Equal(t, []string{fixup.String()[:8]}, others)
	assert.Equal(t, fixup, remoteTip(), "the reviewer's commit is still there")

	defaultBranch, err := originRepo.Reference(plumbing.Master, true)
	require.NoError(t, err)
	assert.Equal(t, master, defaultBranch.Hash(), "the default branch isn't touched")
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
