// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"time"

	goGit "github.com/go-git/go-git/v5"
	yqCmdLib "github.com/mikefarah/yq/v4/cmd"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// generalConfigCopyFile is the copy of general.yaml bootstrap keeps in the cluster's folder.
const generalConfigCopyFile = "clusteraid.general.yaml"

// clusterFolderChange edits the cluster's folder in the kubeaid-config clone. relativeDir is
// that folder from the repo's root, for staging a deletion.
type clusterFolderChange func(ctx context.Context, clusterDir, relativeDir string, workTree *goGit.Worktree) error

// commitToKubeAidConfigFn makes one change to the cluster's folder, commits and pushes it,
// and waits until it's merged, or pushes it straight to the default branch with
// --skip-pr-workflow. Tests replace it.
var commitToKubeAidConfigFn = commitToKubeAidConfig

func commitToKubeAidConfig(ctx context.Context, skipPRWorkflow bool, message string, change clusterFolderChange) error {
	gitAuthMethod := git.GetGitAuthMethod(ctx)
	repo := git.CloneRepo(ctx, config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL, gitAuthMethod)

	workTree, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("getting the kubeaid-config worktree: %w", err)
	}
	defaultBranchName := git.GetDefaultBranchName(ctx, gitAuthMethod, repo)

	targetBranchName := defaultBranchName
	if !skipPRWorkflow {
		targetBranchName = fmt.Sprintf("kubeaid-%s-%d", config.ParsedGeneralConfig.Cluster.Name, time.Now().UnixNano())
		git.CreateAndCheckoutToBranch(ctx, repo, targetBranchName, workTree, gitAuthMethod)
	}

	relativeDir := path.Join("k8s", config.ParsedGeneralConfig.Forks.KubeaidConfigFork.Directory)
	if err := change(ctx, utils.GetClusterDir(), relativeDir, workTree); err != nil {
		return err
	}

	clusterName := config.ParsedGeneralConfig.Cluster.Name
	commitHash, err := git.TryAddCommitAndPushChanges(ctx, repo, workTree, targetBranchName, gitAuthMethod,
		clusterName, fmt.Sprintf("(cluster/%s) : %s", clusterName, message), defaultBranchName)
	if err != nil {
		return err
	}
	if commitHash.IsZero() {
		progress.FromCtx(ctx).Substep("kubeaid-config already up to date")
		return nil
	}
	if !skipPRWorkflow {
		git.WaitUntilPRMerged(ctx, repo, defaultBranchName, commitHash, gitAuthMethod, targetBranchName)
	}
	return nil
}

// yqEdit applies a yq expression to a YAML file in place.
func yqEdit(ctx context.Context, file, expression string) error {
	yqCmd := yqCmdLib.New()
	yqCmd.SetArgs([]string{"eval", expression, file, "--inplace"})
	yqCmd.SilenceErrors, yqCmd.SilenceUsage = true, true
	if err := yqCmd.ExecuteContext(ctx); err != nil {
		return fmt.Errorf("editing %s: %w", path.Base(file), err)
	}
	return nil
}

// recoverySettings is commit 1: each database's recover settings and new backup folder, the
// raised revisions in the general.yaml copy, and the plan file.
func recoverySettings(plan recoveryPlan) clusterFolderChange {
	return func(ctx context.Context, clusterDir, _ string, _ *goGit.Worktree) error {
		for _, restore := range plan.Databases {
			if err := setRecoverySettings(ctx, path.Join(clusterDir, appValuesFile(restore.database)), restore); err != nil {
				return err
			}
		}

		if err := raiseRevisions(ctx, path.Join(clusterDir, generalConfigCopyFile), plan); err != nil {
			return err
		}

		return writePlan(clusterDir, plan)
	}
}

func setRecoverySettings(ctx context.Context, valuesFile string, restore databaseRestore) error {
	expression := fmt.Sprintf(".global.postgresql.revision = %d", restore.NewRevision)
	// An earlier recovery that never got back to normal may have left its settings.
	expression += ` | del(.global.postgresql.recover)`
	if restore.pointInTime() {
		expression += fmt.Sprintf(` | .global.postgresql.recover = {"enabled": true, "revision": %d}`, restore.FromRevision)
	}
	if restore.TargetTime != nil {
		expression += fmt.Sprintf(` | .global.postgresql.recover.targetTime = %q`, restore.TargetTime.UTC().Format(time.RFC3339))
	}
	return yqEdit(ctx, valuesFile, expression)
}

// raiseRevisions writes each database's new revision into a general.yaml, so a later bootstrap
// renders the folder the database backs up to now. A missing file is left alone.
func raiseRevisions(ctx context.Context, generalConfigFile string, plan recoveryPlan) error {
	if _, err := os.Stat(generalConfigFile); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, restore := range plan.Databases {
		// Only ClusterAid's own databases have their revision there. An app's is in its values file.
		if restore.database.App != "" {
			continue
		}
		expression := fmt.Sprintf(".cloud.disasterRecovery.databaseBackups.revisions.%s = %d",
			restore.Instance, restore.NewRevision)
		if err := yqEdit(ctx, generalConfigFile, expression); err != nil {
			return err
		}
	}
	return nil
}

// raiseLocalRevisions does the same to the general.yaml this run read, and to the config in
// memory, so the rest of the run and the next bootstrap agree with commit 1.
func raiseLocalRevisions(ctx context.Context, plan recoveryPlan) error {
	if err := raiseRevisions(ctx, globals.GeneralConfigFilePath(), plan); err != nil {
		return err
	}

	for _, restore := range plan.Databases {
		if restore.database.App != "" {
			continue
		}
		backups := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups
		if backups.Revisions == nil {
			backups.Revisions = map[string]int{}
		}
		backups.Revisions[restore.Instance] = restore.NewRevision
	}

	contents, err := os.ReadFile(globals.GeneralConfigFilePath())
	if err != nil {
		return fmt.Errorf("reading %s: %w", globals.GeneralConfigFilePath(), err)
	}
	var check config.GeneralConfig
	//nolint:musttag // GeneralConfig is the YAML schema type.
	if err := yaml.Unmarshal(contents, &check); err != nil {
		return fmt.Errorf("parsing %s after raising the revisions: %w", globals.GeneralConfigFilePath(), err)
	}
	config.GeneralConfigFileContents = contents
	return nil
}

// backToNormal is commit 2: the recover settings and the plan file go; the new backup folders stay.
func backToNormal(plan recoveryPlan) clusterFolderChange {
	return func(ctx context.Context, clusterDir, relativeDir string, workTree *goGit.Worktree) error {
		if err := removeRecoverSettings(ctx, clusterDir, plan); err != nil {
			return err
		}

		return removePlan(clusterDir, relativeDir, workTree)
	}
}

func removePlan(clusterDir, relativeDir string, workTree *goGit.Worktree) error {
	if _, err := os.Stat(path.Join(clusterDir, recoveryPlanFile)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	// Staged here, since committing stages only files that are still on disk.
	if _, err := workTree.Remove(path.Join(relativeDir, recoveryPlanFile)); err != nil {
		return fmt.Errorf("removing %s: %w", recoveryPlanFile, err)
	}
	return nil
}

func removeRecoverSettings(ctx context.Context, clusterDir string, plan recoveryPlan) error {
	for _, restore := range plan.Databases {
		if !restore.pointInTime() {
			continue
		}
		if err := yqEdit(ctx, path.Join(clusterDir, appValuesFile(restore.database)), "del(.global.postgresql.recover)"); err != nil {
			return err
		}
	}
	return nil
}
