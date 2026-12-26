// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	gitUtils "github.com/Obmondo/clusteraid/pkg/utils/git"
)

// Tests replace these.
var (
	argoCDDeployKeyReadAccessFn = argoCDDeployKeyReadAccess
	checkCanPushFn              = gitUtils.CheckCanPush
	deployKeyAuthFn             = gitUtils.DeployKeyAuth
)

// useScratchWorkspace has git write to a temporary folder until leave is called, so a drill that's
// refused or cancelled leaves nothing in the live cluster's workspace.
func useScratchWorkspace() (leave func(), err error) {
	workspace := constants.TempDirectory
	scratch, err := os.MkdirTemp("", "clusteraid-drill-")
	if err != nil {
		return nil, err
	}
	constants.UseTemporaryDirectory(scratch)
	return func() {
		constants.UseTemporaryDirectory(workspace)
		_ = os.RemoveAll(scratch)
	}, nil
}

// checkArgoCDKeyReadOnly says why it refuses a deploy key that can push, or that might: the copy gets
// ArgoCD's keys, and could write to the live cluster's repos with them. It changes nothing on the git host.
func checkArgoCDKeyReadOnly(ctx context.Context) string {
	// The git checks write a known hosts file.
	leaveScratch, err := useScratchWorkspace()
	if err != nil {
		return "Couldn't make a temporary folder to check ArgoCD's deploy key: " + err.Error() + "."
	}
	defer leaveScratch()

	// It writes the known hosts file the deploy key's check reads.
	if _, err := gitAuthMethodFn(ctx); err != nil {
		return "Couldn't set up git: " + err.Error() + "."
	}
	auth, err := argoCDDeployKeyReadAccessFn(ctx)
	if err != nil {
		return err.Error()
	}
	deployKeys := &config.ParsedGeneralConfig.Cluster.ArgoCD.DeployKeys
	repoURL := config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL
	if refusal := argoCDKeyRefusal(&deployKeys.KubeaidConfig, repoURL, checkCanPushFn(ctx, repoURL, auth)); refusal != "" {
		return refusal
	}
	if deployKeys.Kubeaid == nil {
		return ""
	}

	// A private KubeAid fork has a key of its own, which the copy gets too.
	repoURL = config.ParsedGeneralConfig.Forks.KubeaidFork.URL
	if auth, err = deployKeyAuthFn(deployKeys.Kubeaid); err != nil {
		return "Couldn't read ArgoCD's deploy key for " + repoURL + ": " + err.Error() + "."
	}
	return argoCDKeyRefusal(deployKeys.Kubeaid, repoURL, checkCanPushFn(ctx, repoURL, auth))
}

// argoCDKeyRefusal reads the answer to a push with ArgoCD's key: only a key the server refused is
// read-only. A server that couldn't be asked doesn't show that.
func argoCDKeyRefusal(deployKey *config.SSHKeyPairConfig, repoURL string, pushErr error) string {
	if pushErr != nil {
		if keyRefused(pushErr) && !errors.Is(pushErr, context.Canceled) {
			return ""
		}
		return fmt.Sprintf("Couldn't tell whether ArgoCD's deploy key can push to %s, and a drill needs it read-only: %v.",
			repoURL, pushErr)
	}

	advice := "Turn its write access off in the repo's deploy key settings. On GitHub, delete the key there and add it again " +
		"without write access. If the key is on your Git account, take it off there and add it to the repo."
	if argoCDKeyIsPushKey(deployKey) {
		advice = "clusteraid pushes with the same key: make a separate push key first, and set git.privateKeyFilePath to it. " + advice
	}
	return fmt.Sprintf("ArgoCD's deploy key %s can push to %s. A drill puts that key in the copy, "+
		"which could then write to the live cluster's repo. %s Then run this again.", deployKey.PrivateKeyFilePath, repoURL, advice)
}
