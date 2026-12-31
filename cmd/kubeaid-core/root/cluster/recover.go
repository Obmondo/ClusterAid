// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	configSetup "github.com/Obmondo/clusteraid/pkg/config/setup"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/core"
	"github.com/Obmondo/clusteraid/pkg/utils"
)

var RecoverCmd = &cobra.Command{
	Use: "recover",

	Short: "Recover a KubeAid managed K8s cluster, or databases in it, from its backups",

	Run: func(cmd *cobra.Command, args []string) {
		core.RecoverCluster(cmd.Context(), core.RecoverClusterArgs{
			ManagementClusterName: managementClusterName,
			Kind:                  recoverKind,
			SkipPRWorkflow:        skipPRWorkflow,
			Yes:                   recoverYes,
		})
	},
}

var (
	skipPRWorkflow bool
	recoverYes     bool
	recoverKind    string

	recoverConfigSource configSetup.KubeAidConfigSource
)

// prepareRecoverCommand is prepareClusterCommand for recover, which also starts on a machine
// without the cluster's config files. Unless a flag says which cluster, it asks.
func prepareRecoverCommand(ctx context.Context) error {
	if !recoverYes {
		if err := configSetup.AskWhichCluster(ctx); err != nil {
			return fmt.Errorf("choosing the cluster: %w", err)
		}
	}
	if err := configSetup.PrepareRecover(ctx, configSetup.Recovery{
		Source:         recoverConfigSource,
		Yes:            recoverYes,
		Check:          func() (refusal, warning string) { return core.CheckBeforeAsking(recoverKind, recoverYes) },
		ReadKeyBackups: core.ReadSealedSecretsKeyBackups,
		KeyBackupsHint: core.KeyBackupFolderHint,
	}); err != nil {
		return fmt.Errorf("preparing config files: %w", err)
	}
	if err := utils.InitTempDir(ctx); err != nil {
		return fmt.Errorf("initializing temp dir: %w", err)
	}
	return nil
}

func init() {
	// Flags

	RecoverCmd.PersistentFlags().
		BoolVar(&skipPRWorkflow, constants.FlagNameSkipPRWorkflow, false,
			"Skip the PR workflow and let KubeAid Bootstrap Script push changes directly to the default branch",
		)

	RecoverCmd.PersistentFlags().
		StringVar(&recoverKind, constants.FlagNameKind, "",
			"What to recover: "+core.RecoverKindNames()+" (asked when omitted; disaster-recovery with --yes)",
		)

	RecoverCmd.PersistentFlags().
		BoolVarP(&recoverYes, constants.FlagNameYes, "y", false,
			"Rebuild from the latest backups, and delete what the run leaves on this machine (the k3d management cluster and the temp folder), without asking. You still confirm the recovery by typing the cluster's name",
		)

	RecoverCmd.PersistentFlags().
		StringVar(&recoverConfigSource.RepoURL, constants.FlagNameKubeAidConfigURL, "",
			"kubeaid-config repository to fetch general.yaml from, when this machine has none",
		)

	RecoverCmd.PersistentFlags().
		StringVar(&recoverConfigSource.Folder, constants.FlagNameKubeAidConfigFolder, "",
			"The cluster's folder under k8s/ in kubeaid-config, when it isn't the cluster's name",
		)
}
