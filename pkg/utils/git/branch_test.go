// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"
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

// A rerun puts its commit on top of the pull request branch an earlier run pushed, so the push is a
// plain fast-forward and the open pull request gets the new commit. The commit's first parent is the
// default branch : the pull request shows only the generated files. Someone else's last commit is
// replaced only when the operator says so, a push made while a run works stops it, and the default
// branch is left as it is.
func TestPRBranchRerunUpdatesTheBranch(t *testing.T) {
	// No global git config : commits get clusteraid's own identity (see OperatorAttribution).
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	answer := func(terminal bool, replace bool) {
		stdinIsTerminal = func() bool { return terminal }
		askToReplace = func(_, _ string) (bool, error) { return replace, nil }
	}
	originalTerminal, originalAsk := stdinIsTerminal, askToReplace
	t.Cleanup(func() { stdinIsTerminal, askToReplace = originalTerminal, originalAsk })
	answer(false, false)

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
	const values = "k8s/test/values.yaml"

	// Up to the commit, as a run does it : fetch the default branch, start the branch, write the files.
	// Nothing to commit gives ZeroHash.
	commit := func(content string) (plumbing.Hash, error) {
		err := repo.FetchContext(ctx, &goGit.FetchOptions{
			RefSpecs: []goGitConfig.RefSpec{"+refs/heads/master:refs/heads/master"},
		})
		if !errors.Is(err, goGit.NoErrAlreadyUpToDate) {
			require.NoError(t, err)
		}
		CreateAndCheckoutToBranch(ctx, repo, branch, workTree, nil)
		path := filepath.Join(clone, values)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		require.NoError(t, workTree.AddGlob("."))
		status, err := workTree.Status()
		require.NoError(t, err)
		if status.IsClean() {
			return plumbing.ZeroHash, nil
		}
		author, message := OperatorAttribution("(cluster/test) : created / updated KubeAid config files")
		parents, err := prBranchParents(ctx, repo, branch, author)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		return workTree.Commit(message, &goGit.CommitOptions{Author: author, Parents: parents})
	}
	run := func(content string) (*object.Commit, error) {
		hash, err := commit(content)
		if err != nil || hash.IsZero() {
			return nil, err
		}
		if err := pushPRBranch(ctx, repo, branch, nil); err != nil {
			return nil, err
		}
		return repo.CommitObject(hash)
	}

	originRepo, err := goGit.PlainOpen(origin)
	require.NoError(t, err)
	tipOf := func(name string) plumbing.Hash {
		ref, err := originRepo.Reference(plumbing.NewBranchReferenceName(name), true)
		require.NoError(t, err)
		return ref.Hash()
	}
	// The pull request shows what the commit changed against its first parent.
	changed := func(c *object.Commit) []string {
		parent, err := c.Parent(0)
		require.NoError(t, err)
		patch, err := parent.Patch(c)
		require.NoError(t, err)
		var paths []string
		for _, filePatch := range patch.FilePatches() {
			from, to := filePatch.Files()
			if to != nil {
				paths = append(paths, to.Path())
			} else {
				paths = append(paths, from.Path())
			}
		}
		return paths
	}

	first, err := run("one\n")
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{master}, first.ParentHashes)

	rerun, err := run("two\n")
	require.NoError(t, err)
	assert.Equal(t, rerun.Hash, tipOf(branch), "a plain push updated the branch")
	assert.Equal(t, []plumbing.Hash{master, first.Hash}, rerun.ParentHashes, "the default branch comes first")
	assert.Equal(t, []string{values}, changed(rerun))
	merged, err := isCommitMergedIntoBranch(repo, rerun.Hash, master)
	require.NoError(t, err)
	assert.False(t, merged, "not taken for a squash merge that didn't happen")

	// The default branch moved on : the commit starts from it, and still shows only its own change.
	master = commitOn(t, origin, "master", map[string]string{"NOTES.md": "notes\n"}, plumbing.ZeroHash)
	moved, err := run("three\n")
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{master, rerun.Hash}, moved.ParentHashes)
	assert.Equal(t, []string{values}, changed(moved))

	// The pull request was squash merged, and its branch left : nothing to commit, nothing to warn about.
	master = commitOn(t, origin, "master", map[string]string{values: "three\n"}, plumbing.ZeroHash)
	none, err := run("three\n")
	require.NoError(t, err)
	assert.Nil(t, none)
	assert.False(t, prBranchOutdated(repo, branch))
	afterSquash, err := run("four\n")
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{master, moved.Hash}, afterSquash.ParentHashes)

	// Nothing to commit, but the branch has a change the default branch doesn't : an outdated pull request.
	commitOn(t, origin, "master", map[string]string{values: "five\n"}, plumbing.ZeroHash)
	none, err = run("five\n")
	require.NoError(t, err)
	assert.Nil(t, none)
	assert.True(t, prBranchOutdated(repo, branch))

	// Merged with a merge commit, its branch left : the branch is in the default branch's history.
	master = commitOn(t, origin, "master", map[string]string{values: "four\n"}, afterSquash.Hash)
	afterMerge, err := run("six\n")
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{master}, afterMerge.ParentHashes)

	// A reviewer pushes a fixup to the open pull request.
	fixup := commitOn(t, origin, branch, map[string]string{"fixup": "x\n"}, plumbing.ZeroHash)
	_, err = run("seven\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the last commit on branch "+branch+" is "+fixup.String()[:8]+
		` "change" by Tester <tester@example.com>, and there's no terminal to ask`)
	assert.Equal(t, fixup, tipOf(branch), "the reviewer's commit is still the tip")

	answer(true, false)
	_, err = run("seven\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kept "+fixup.String()[:8])
	assert.Equal(t, fixup, tipOf(branch))

	answer(true, true)
	replaced, err := run("seven\n")
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{master, fixup}, replaced.ParentHashes)
	_, err = replaced.File("fixup")
	require.ErrorIs(t, err, object.ErrFileNotFound, "the reviewer's change left the pull request")
	assert.Equal(t, replaced.Hash, tipOf(branch))

	// Another run pushes while this one works : this one's push is refused, and nothing is lost.
	_, err = commit("eight\n")
	require.NoError(t, err)
	other := commitOn(t, origin, branch, map[string]string{values: "other\n"}, plumbing.ZeroHash)
	err = pushPRBranch(ctx, repo, branch, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed while this run was making its commit")
	assert.Equal(t, other, tipOf(branch))

	assert.Equal(t, master, tipOf("master"), "the runs never pushed to the default branch")
}

// commitOn commits files on top of branch on origin, as someone else would, and returns the commit.
// A non-zero merged is added as a second parent, as when merging a pull request.
func commitOn(t *testing.T, origin, branch string, files map[string]string, merged plumbing.Hash) plumbing.Hash {
	t.Helper()
	dir := t.TempDir()
	repo, err := goGit.PlainClone(dir, false, &goGit.CloneOptions{
		URL: "file://" + origin, ReferenceName: plumbing.NewBranchReferenceName(branch),
	})
	require.NoError(t, err)
	workTree, err := repo.Worktree()
	require.NoError(t, err)
	for path, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(content), 0o600))
	}
	var parents []plumbing.Hash
	if !merged.IsZero() {
		head, err := repo.Head()
		require.NoError(t, err)
		parents = []plumbing.Hash{head.Hash(), merged}
	}
	require.NoError(t, workTree.AddGlob("."))
	hash, err := workTree.Commit("change", &goGit.CommitOptions{
		Author:  &object.Signature{Name: "Tester", Email: "tester@example.com", When: time.Now()},
		Parents: parents,
	})
	require.NoError(t, err)
	require.NoError(t, repo.Push(&goGit.PushOptions{RemoteName: "origin"}))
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

// Folder names git refuses in a branch name still give a valid one, and two folders never share one.
func TestRefSafe(t *testing.T) {
	for _, directory := range []string{"prod", "prod eu", "a..b", "x~y^z:w?*[", "eu/prod", ".hidden", "lock.lock", "ünïcode"} {
		branch := PRBranch(directory, "setup")
		require.NoError(t, plumbing.NewBranchReferenceName(branch).Validate(), "%q gives %q", directory, branch)
	}
	assert.Equal(t, "kubeaid-prod-setup", PRBranch("prod", "setup"), "a plain folder name is kept as it is")
	assert.Regexp(t, `^kubeaid-prod-eu-[0-9a-f]{8}-setup$`, PRBranch("prod eu", "setup"))
	assert.NotEqual(t, PRBranch("prod eu", "setup"), PRBranch("prod-eu", "setup"))
	assert.NotEqual(t, PRBranch("prod-eu", "setup"), PRBranch("prod-us", "setup"))
}
