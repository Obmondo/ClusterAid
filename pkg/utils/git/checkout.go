// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	goGit "github.com/go-git/go-git/v5"
	gitConfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/assert"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

// Removes any unstaged changes in the current branch. Then checks out to the default branch and
// fetches updates for that branch.
//
// Used by CloneRepo's re-run path for repos where clusteraid walks
// history on the default branch (kubeaid-config — WaitUntilPRMerged's
// isCommitPresentInBranch needs the default branch's commit graph).
// Repos that are read-only-at-a-pinned-ref (kubeaid-fork) take the
// refreshPinnedRef path instead.
//
// The fetch is scoped to '+refs/heads/<defaultBranch>:refs/heads/<defaultBranch>'
// — narrow refspec, no tags. The previous '+refs/*:refs/*' + AllTags
// pulled every ref + every tag from the operator's kubeaid-config on
// every re-run, which is wasteful (we only check commit presence on
// the default branch) and turns out to be brittle: when the operator
// merges a PR with auto-delete-on-merge, refs/heads/<feature-branch>
// is gone remotely, and a wildcard refspec then surfaces
// "couldn't find remote ref" / "some refs were not updated" errors
// even though our actual target — the default branch — fetched fine.
//
// CreateAndCheckoutToBranch deliberately does NOT call this — callers
// there go through CloneRepo first, so the fetch has already happened;
// double-fetching back-to-back would just burn a YubiKey touch.
func CheckoutToDefaultBranchAndFetchUpdates(ctx context.Context,
	repo *goGit.Repository,
	workTree *goGit.Worktree,
	authMethod transport.AuthMethod,
) {
	checkoutDefaultBranch(ctx, repo, workTree, authMethod)

	defaultBranchName := GetDefaultBranchName(ctx, authMethod, repo)
	defaultBranchRefSpec := gitConfig.RefSpec(
		"+refs/heads/" + defaultBranchName + ":refs/heads/" + defaultBranchName,
	)

	releaseFetchTouch := requestTouchIfAuth(ctx,
		"fetch updates from "+originShortName(repo), authMethod,
	)
	err := retryGitOperation(ctx, "fetch latest changes", func() error {
		return repo.FetchContext(ctx, &goGit.FetchOptions{
			Auth:     authMethod,
			CABundle: config.ParsedGeneralConfig.Git.CABundle,
			RefSpecs: []gitConfig.RefSpec{defaultBranchRefSpec},
		})
	})
	releaseFetchTouch()
	if err != nil && !errors.Is(err, goGit.NoErrAlreadyUpToDate) {
		assert.AssertErrNil(ctx, err, "Failed fetching latest changes")
	}

	// The fetch moves only the branch: without this, a commit made straight on it would undo what was
	// fetched.
	removeUnstagedChanges(ctx, repo, workTree)
	slog.InfoContext(ctx, "Fetched latest changes")
}

// checkoutDefaultBranch removes unstaged changes and checks out the
// default branch. NO network — relies on local refs being current. Use
// when the caller knows the repo was just fetched (e.g., immediately
// after CloneRepo's re-run path) so a second fetch would be redundant
// and would burn a YubiKey touch for nothing.
func checkoutDefaultBranch(ctx context.Context,
	repo *goGit.Repository,
	workTree *goGit.Worktree,
	authMethod transport.AuthMethod,
) {
	removeUnstagedChanges(ctx, repo, workTree)

	defaultBranchName := GetDefaultBranchName(ctx, authMethod, repo)
	err := workTree.Checkout(&goGit.CheckoutOptions{
		Branch: plumbing.ReferenceName("refs/heads/" + defaultBranchName),
		Keep:   false,
	})
	assert.AssertErrNil(ctx, err, "Failed checking out to default branch first")
	slog.InfoContext(ctx, "Checked out to the default branch")
}

// PRBranch is the branch a command's pull request comes from, the same every run: a rerun after a
// stopped run updates that run's pull request rather than opening a second one. directory is the
// cluster's folder in the config repo (forks.kubeaidConfig.directory), unique in that repo where the
// cluster name may not be. purpose keeps the commands of one cluster apart, so an upgrade can't
// overwrite an open bootstrap pull request.
func PRBranch(directory, purpose string) string {
	return "kubeaid-" + RefSafe(directory) + "-" + purpose
}

// RefSafe turns s, like a folder name, into something git takes inside a branch name : any rune but
// a letter, digit, '.', '_' or '-' becomes '-', and so does "..", which git refuses. When s had to
// change, a short hash of it is added, so "prod eu" and "prod-eu" don't share a branch.
func RefSafe(s string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		}
		return '-'
	}, s)
	for strings.Contains(safe, "..") {
		safe = strings.ReplaceAll(safe, "..", "-")
	}
	safe = strings.Trim(safe, ".-")
	if safe != s {
		safe += "-" + fmt.Sprintf("%x", sha256.Sum256([]byte(s)))[:8]
	}
	return safe
}

// CreateAndCheckoutToBranch checks out a new branch with the given name, from the default branch, and
// fetches the one an earlier run may have pushed to origin : the commit goes on top of it (see
// prBranchParents), so the push needs no force.
func CreateAndCheckoutToBranch(ctx context.Context,
	repo *goGit.Repository,
	branch string,
	workTree *goGit.Worktree,
	authMethod transport.AuthMethod,
) {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("branch", branch),
	})

	// Checkout to default branch (no fetch — CloneRepo's re-run path
	// already fetched). All changes in the current branch get discarded.
	checkoutDefaultBranch(ctx, repo, workTree, authMethod)

	assert.AssertErrNil(ctx, fetchPRBranch(ctx, repo, branch, authMethod), "Failed fetching the pull request branch")

	branchRef := plumbing.NewBranchReferenceName(branch)
	if _, err := repo.Reference(branchRef, false); err == nil {
		slog.InfoContext(ctx, "Starting over the branch an earlier run left")
		assert.AssertErrNil(ctx, repo.Storer.RemoveReference(branchRef), "Failed removing the earlier run's branch")
	}

	err := workTree.Checkout(&goGit.CheckoutOptions{
		Branch: branchRef,
		Keep:   false,
		Create: true,
	})
	assert.AssertErrNil(ctx, err, "Failed creating and checking out to branch")

	slog.InfoContext(ctx, "Created and checked out to new branch")
}

// Removes any unstaged changes in the current branch, by hard resetting to the latest commit in
// that branch.
// Otherwise, we'll get error when checking out to a new branch.
func removeUnstagedChanges(ctx context.Context, repo *goGit.Repository, workTree *goGit.Worktree) {
	headRef, err := repo.Head()
	assert.AssertErrNil(ctx, err, "Failed getting head ref")

	err = workTree.Reset(&goGit.ResetOptions{
		Commit: headRef.Hash(),
		Mode:   goGit.HardReset,
	})
	assert.AssertErrNil(ctx, err, "Failed hard resetting to latest commit")
}
