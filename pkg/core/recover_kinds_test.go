// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// screenWidth is what the recover screens must fit.
const screenWidth = 68

func assertFitsScreen(t *testing.T, view string) {
	t.Helper()
	for _, line := range strings.Split(view, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), screenWidth, line)
	}
}

func TestRecoverKindQuestion(t *testing.T) {
	view := func(clusterAnswers bool, offered []recoverKindChoice) string {
		var picked recoverKind
		return focusedView(recoverKindQuestion(offered, clusterAnswers, &picked))
	}
	restore := "Databases only      on the running cluster"
	rebuild := "The whole cluster   it's gone: rebuild it from backups"
	controlPlane := "  The control plane   etcd has no quorum, the workers are fine"
	drill := "  Nothing, just test  try the backups on a throwaway copy"

	for _, test := range []struct {
		clusterAnswers bool
		want           []string
	}{
		{true, []string{"What do you want to recover?   (the cluster answers)", "> " + restore, "  " + rebuild, controlPlane, drill}},
		{false, []string{"What do you want to recover?   (the cluster doesn't answer)", "> " + rebuild, controlPlane, "  " + restore, drill}},
	} {
		got := view(test.clusterAnswers, recoverKindChoices())
		t.Log("\n" + got)
		for _, want := range test.want {
			assert.Contains(t, got, want)
		}
		assertFitsScreen(t, got)
	}
	for _, choice := range recoverKindChoices() {
		assert.NotEmpty(t, choice.kind, "an empty kind is the list's zero value, which would scroll the options above it away")
	}

	t.Run("says when disaster recovery isn't offered", func(t *testing.T) {
		got := view(true, recoverKindChoices()[1:])
		assert.Contains(t, got, "--kind disaster-recovery says why")
		assertFitsScreen(t, got)
	})
}

func TestChooseRecoverKind(t *testing.T) {
	setUp := func(t *testing.T) *[][]recoverKindChoice {
		t.Helper()
		setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		config.ParsedGeneralConfig.Cloud.Hetzner = &config.HetznerConfig{
			Mode: constants.HetznerModeHCloud, ControlPlane: config.HetznerControlPlane{HCloud: &config.HCloudControlPlane{}},
		}
		savedAnswers, savedAsk := mainClusterAnswersFn, askRecoverKindFn
		t.Cleanup(func() { mainClusterAnswersFn, askRecoverKindFn = savedAnswers, savedAsk })
		mainClusterAnswersFn = func(context.Context) bool { return true }
		asked := &[][]recoverKindChoice{}
		askRecoverKindFn = func(offered []recoverKindChoice, _ bool) (recoverKind, error) {
			*asked = append(*asked, offered)
			return recoverKindRestoreInPlace, nil
		}
		return asked
	}

	t.Run("asks", func(t *testing.T) {
		asked := setUp(t)
		kind, refusal := chooseRecoverKind(context.Background(), RecoverClusterArgs{})
		assert.Empty(t, refusal)
		assert.Equal(t, recoverKindRestoreInPlace, kind)
		assert.Len(t, (*asked)[0], 4)
	})

	t.Run("--yes stays disaster recovery", func(t *testing.T) {
		asked := setUp(t)
		kind, refusal := chooseRecoverKind(context.Background(), RecoverClusterArgs{Yes: true})
		assert.Empty(t, refusal)
		assert.Equal(t, recoverKindDisasterRecovery, kind)
		assert.Empty(t, *asked)
	})

	t.Run("an app may have database backups when ClusterAid's own don't", func(t *testing.T) {
		asked := setUp(t)
		config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups = nil
		kind, _ := chooseRecoverKind(context.Background(), RecoverClusterArgs{})
		assert.Equal(t, recoverKindRestoreInPlace, kind)
		assert.Len(t, *asked, 1)
	})

	t.Run("offers only what works on the provider", func(t *testing.T) {
		asked := setUp(t)
		globals.CloudProviderName = constants.CloudProviderBYOH
		_, refusal := chooseRecoverKind(context.Background(), RecoverClusterArgs{})
		assert.Empty(t, refusal)
		assert.Len(t, (*asked)[0], 1)
		assert.Equal(t, recoverKindRestoreInPlace, (*asked)[0][0].kind)
	})

	t.Run("--kind picks without asking", func(t *testing.T) {
		asked := setUp(t)
		for _, choice := range recoverKindChoices() {
			kind, refusal := chooseRecoverKind(context.Background(), RecoverClusterArgs{Kind: string(choice.kind), Yes: true})
			assert.Empty(t, refusal)
			assert.Equal(t, choice.kind, kind)
		}
		assert.Empty(t, *asked)
	})

	t.Run("refuses an unknown --kind", func(t *testing.T) {
		setUp(t)
		_, refusal := chooseRecoverKind(context.Background(), RecoverClusterArgs{Kind: "rebuild"})
		assert.Contains(t, refusal, "disaster-recovery, control-plane, restore-in-place or drill")
	})

	t.Run("refuses a restore in place on Local", func(t *testing.T) {
		setUp(t)
		globals.CloudProviderName = constants.CloudProviderLocal
		_, refusal := chooseRecoverKind(context.Background(), RecoverClusterArgs{Kind: string(recoverKindRestoreInPlace)})
		assert.Contains(t, refusal, "doesn't support local clusters")
	})

	t.Run("cancelling changes nothing", func(t *testing.T) {
		setUp(t)
		cancelled := stubCancel(t)
		askRecoverKindFn = func([]recoverKindChoice, bool) (recoverKind, error) { return "", huh.ErrUserAborted }
		_, refusal := chooseRecoverKind(context.Background(), RecoverClusterArgs{})
		assert.Contains(t, refusal, "Nothing was changed")
		assert.Equal(t, 1, *cancelled)
	})
}

// Both can restore databases in place. EKS can be rebuilt too, but AKS has no backups to rebuild from.
func TestRecoverKindsOnManagedControlPlanes(t *testing.T) {
	setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	globals.CloudProviderName = constants.CloudProviderAWS
	config.ParsedGeneralConfig.Cloud.AWS = &config.AWSConfig{EKS: true}

	assert.Empty(t, recoverRefusal())
	assert.Empty(t, restoreInPlaceRefusal())

	globals.CloudProviderName = constants.CloudProviderAzure
	config.ParsedGeneralConfig.Cloud.AWS = nil
	config.ParsedGeneralConfig.Cloud.Azure = &config.AzureConfig{AKS: true}
	assert.Contains(t, recoverRefusal(), "can't set them up on AKS yet")
	assert.Contains(t, recoverRefusal(), "Nothing was changed")
	assert.Empty(t, restoreInPlaceRefusal())
}

// stubCancel counts cancellations instead of ending the test process.
func stubCancel(t *testing.T) *int {
	t.Helper()
	saved := exitCancelledFn
	t.Cleanup(func() { exitCancelledFn = saved })
	count := new(int)
	exitCancelledFn = func() { *count++ }
	return count
}

// A local cluster is the k3d cluster itself. Only the e2e tests restore databases in place on it,
// through the k3d cluster's kubeconfig.
func TestRestoreInPlaceOnALocalCluster(t *testing.T) {
	setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	globals.CloudProviderName = constants.CloudProviderLocal

	t.Setenv(constants.EnvNameTestAllowLocalRecover, "")
	assert.Contains(t, restoreInPlaceRefusal(), "doesn't support local clusters")

	t.Setenv(constants.EnvNameTestAllowLocalRecover, "true")
	assert.Empty(t, restoreInPlaceRefusal())
	assert.Equal(t, constants.OutputPathManagementClusterHostKubeconfig, runningClusterKubeconfig())

	globals.CloudProviderName = constants.CloudProviderHetzner
	assert.Equal(t, constants.OutputPathMainClusterKubeconfig, runningClusterKubeconfig())
}
