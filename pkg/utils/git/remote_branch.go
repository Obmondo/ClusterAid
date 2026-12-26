// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"
	"fmt"

	goGit "github.com/go-git/go-git/v5"
	goGitConfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/Obmondo/clusteraid/pkg/config"
)

// RemoteBranchExists reports whether the repo at repoURL has the branch. It needs no clone.
func RemoteBranchExists(ctx context.Context, repoURL, branch string, auth transport.AuthMethod) (bool, error) {
	_, exists, _, err := findRemoteBranch(ctx, repoURL, branch, auth)
	return exists, err
}

// DeleteRemoteBranch deletes a branch from the repo at repoURL, without a clone. It refuses the
// default branch, and does nothing when the branch is gone already.
func DeleteRemoteBranch(ctx context.Context, repoURL, branch string, auth transport.AuthMethod) error {
	remote, exists, defaultBranch, err := findRemoteBranch(ctx, repoURL, branch, auth)
	if err != nil {
		return err
	}
	if defaultBranch == "" {
		return fmt.Errorf("can't tell which branch of %s is the default one, so %s wasn't deleted", repoURL, branch)
	}
	if branch == defaultBranch {
		return fmt.Errorf("%s is the default branch of %s: it wasn't deleted", branch, repoURL)
	}
	if !exists {
		return nil
	}

	err = retryGitOperation(ctx, "delete branch "+branch, func() error {
		return remote.PushContext(ctx, &goGit.PushOptions{
			RemoteName: goGit.DefaultRemoteName,
			Auth:       auth,
			CABundle:   config.ParsedGeneralConfig.Git.CABundle,
			RefSpecs:   []goGitConfig.RefSpec{goGitConfig.RefSpec(":" + plumbing.NewBranchReferenceName(branch).String())},
		})
	})
	if errors.Is(err, goGit.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}

// CommitFolderToNewBranch commits only the folder to the branch that's checked out, and pushes it. The
// branch isn't meant for a pull request. A branch of that name on the remote with other commits
// refuses the push.
func CommitFolderToNewBranch(ctx context.Context, repo *goGit.Repository, folder, branch, message string, auth transport.AuthMethod) error {
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("reading the checked out branch: %w", err)
	}
	if head.Name() != plumbing.NewBranchReferenceName(branch) {
		return fmt.Errorf("%s is checked out, not %s", head.Name().Short(), branch)
	}
	workTree, err := repo.Worktree()
	if err != nil {
		return err
	}
	if err := workTree.AddGlob(folder + "/*"); err != nil {
		return fmt.Errorf("adding %s to git: %w", folder, err)
	}

	author, attributedMessage := OperatorAttribution(message)
	if _, err := commitWithGPGRetry(ctx, workTree, attributedMessage, &goGit.CommitOptions{
		Author: author,
		Signer: CommitSigner(ctx),
	}); err != nil {
		return fmt.Errorf("committing %s: %w", folder, err)
	}
	if err := pushBranch(ctx, repo, branch, auth); err != nil {
		return fmt.Errorf("pushing branch %s: %w", branch, err)
	}
	return nil
}

func findRemoteBranch(ctx context.Context, repoURL, branch string, auth transport.AuthMethod) (
	remote *goGit.Remote, exists bool, defaultBranch string, err error,
) {
	branchRef := plumbing.NewBranchReferenceName(branch)
	if err := branchRef.Validate(); err != nil {
		return nil, false, "", fmt.Errorf("branch name %q: %w", branch, err)
	}

	remote = goGit.NewRemote(memory.NewStorage(), &goGitConfig.RemoteConfig{
		Name: goGit.DefaultRemoteName,
		URLs: []string{repoURL},
	})
	releaseTouch := requestTouchIfAuth(ctx, "list the branches of "+repoURL, auth)
	defer releaseTouch()
	refs, err := retryGitOperationWithResult(ctx, "list the branches",
		func() ([]*plumbing.Reference, error) {
			return remote.ListContext(ctx, &goGit.ListOptions{Auth: auth, CABundle: config.ParsedGeneralConfig.Git.CABundle})
		},
	)
	if err != nil {
		return nil, false, "", fmt.Errorf("listing the branches of %s: %w", repoURL, err)
	}

	for _, ref := range refs {
		if ref.Name() == branchRef {
			exists = true
		}
		if ref.Name() == plumbing.HEAD {
			defaultBranch = ref.Target().Short()
		}
	}
	return remote, exists, defaultBranch, nil
}
