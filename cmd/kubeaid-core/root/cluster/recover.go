// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Obmondo/clusteraid/pkg/config"
	configSetup "github.com/Obmondo/clusteraid/pkg/config/setup"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/core"
	"github.com/Obmondo/clusteraid/pkg/utils/assert"
)

var RecoverCmd = &cobra.Command{
	Use: "recover",

	Short: "Recover a KubeAid managed K8s cluster (from a disaster recovery backup)",

	Run: func(cmd *cobra.Command, args []string) {
		// EKS / AKS recovery isn't wired yet — recover re-runs the bootstrap
		// and the Velero restore, and neither has been exercised against a
		// managed control plane. Fail loudly instead of half-recovering.
		assert.Assert(cmd.Context(), !config.EKSEnabled(),
			"`cluster recover` doesn't support EKS clusters yet — re-bootstrap and restore from the Velero backup manually",
		)
		assert.Assert(cmd.Context(), !config.AKSEnabled(),
			"`cluster recover` doesn't support AKS clusters yet — re-bootstrap and restore manually",
		)

		core.RecoverCluster(cmd.Context(), core.RecoverClusterArgs{
			ManagementClusterName: managementClusterName,
			SkipPRWorkflow:        skipPRWorkflow,
			Yes:                   recoverYes,
		})
	},
}

var (
	skipPRWorkflow bool
	recoverYes     bool

	recoverConfigSource configSetup.KubeAidConfigSource
)

// prepareRecoverCommand is prepareClusterCommand for recover, which also starts on a machine
// without the cluster's general.yaml: it fetches the copy bootstrap committed to kubeaid-config.
func prepareRecoverCommand(ctx context.Context) error {
	if err := configSetup.FetchMissingGeneralConfig(ctx, recoverConfigSource); err != nil {
		return fmt.Errorf("fetching general.yaml from kubeaid-config: %w", err)
	}
	return prepareClusterCommand(ctx)
}

func init() {
	// Flags

	RecoverCmd.PersistentFlags().
		BoolVar(&skipPRWorkflow, constants.FlagNameSkipPRWorkflow, false,
			"Skip the PR workflow and let KubeAid Bootstrap Script push changes directly to the default branch",
		)

	RecoverCmd.PersistentFlags().
		BoolVarP(&recoverYes, constants.FlagNameYes, "y", false,
			"Delete what the run leaves on this machine (the k3d management cluster and the temp folder) without asking",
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
