// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// The keys come first, in the list, and the steps before bootstrap only show when they apply.
func TestNextSteps(t *testing.T) {
	keys := &ui.Step{Text: "Add the deploy keys to acme/kubeaid-config. Skip any you've already added."}
	out := closingScreen(PromptResult{ConfigsDirectory: "/tmp/kubeaid-demo", DeployKeysStep: keys, DeployKeysToAdd: 2})
	lines := strings.Split(out, "\n")
	assert.Contains(t, out, "/tmp/kubeaid-demo/general.yaml")
	assert.Contains(t, out, "/tmp/kubeaid-demo/secrets.yaml")
	assert.Less(t, strings.Index(out, "Config written"), strings.Index(out, "Next steps"), "what happened, then what to do")
	assert.Contains(t, out, "1. Add the deploy keys to acme/kubeaid-config")
	assert.Contains(t, out, "2. Check the keys work, without creating anything:")
	assert.Contains(t, lines, "       clusteraid config check --configs-directory /tmp/kubeaid-demo")
	assert.Contains(t, out, "3. Bootstrap the cluster:")
	assert.Contains(t, lines, "       clusteraid cluster bootstrap --configs-directory /tmp/kubeaid-demo")
	assert.Contains(t, out, "4. Once it's up")
	assert.Contains(t, lines, "       clusteraid cluster status --configs-directory /tmp/kubeaid-demo")
	assert.NotContains(t, out, "above", "nothing to scroll back for")
	assert.NotContains(t, out, "NetBird")

	out = closingScreen(PromptResult{ConfigsDirectory: "/tmp/kubeaid-demo", DeployKeysStep: keys, DeployKeysToAdd: 1})
	assert.Contains(t, out, "2. Check the key works")

	// No keys left to add: straight to bootstrap. NetBird needs a policy.
	netbird := netBirdPolicyStep(&PromptedConfig{
		ClusterType: "workload", ClusterName: "acme", NetBirdDNS: "netbird.acme.com", Lockdown: boolPointer(true),
	})
	out = closingScreen(PromptResult{ConfigsDirectory: "/tmp/kubeaid-demo", NetBirdStep: netbird})
	assert.NotContains(t, out, "deploy key")
	assert.Contains(t, out, "2. Check the config, without creating anything:")
	assert.Contains(t, out, "1. Let your laptop reach the cluster through NetBird:")
	assert.Contains(t, out, `usually the group "k8s-acme", on TCP 6443`)
	assert.Contains(t, out, "3. Bootstrap the cluster:")
	assert.Contains(t, out, "open the pull request there and merge it, then press ENTER here.")
	assert.NotContains(t, out, "GitHub")

	// With the GitHub App, the keys are on the repo already, and bootstrap merges its own pull request.
	out = closingScreen(PromptResult{
		ConfigsDirectory: "/tmp/kubeaid-demo", GitHubApp: true, RepoName: "acme/kubeaid-config",
		KeysOnRepo: []string{"kubeaid-demo-argocd", "kubeaid-demo-push"},
	})
	assert.Contains(t, out, "Deploy keys on acme/kubeaid-config:")
	assert.Contains(t, out, "    kubeaid-demo-argocd")
	assert.Less(t, strings.Index(out, "kubeaid-demo-push"), strings.Index(out, "Next steps"), "in the done box")
	assert.Contains(t, out, "1. Check the config, without creating anything:")
	assert.Contains(t, strings.Split(out, "\n"), "       clusteraid config check --configs-directory /tmp/kubeaid-demo")
	assert.Contains(t, out, "2. Bootstrap the cluster:")
	assert.Contains(t, out, "It opens and merges its own pull request on GitHub, so keep the clusteraid app until then.")
	assert.Contains(t, out, "clusteraid keeps no login between runs")
	assert.Contains(t, out, "when the branch needs a review")

	// The SSH agent's key on the account isn't a deploy key: it gets its own line.
	out = closingScreen(PromptResult{
		ConfigsDirectory: "/tmp/kubeaid-demo", GitHubApp: true, RepoName: "acme/kubeaid-config",
		KeysOnRepo: []string{"kubeaid-demo-argocd"},
		AgentNote:  "Pushes with your SSH agent's key cardno:1, which can push already.",
	})
	assert.Contains(t, out, "    kubeaid-demo-argocd")
	assert.Contains(t, out, "  Pushes with your SSH agent's key cardno:1, which can push already.")
}

// closingScreen is what config generate prints when it doesn't bootstrap now.
func closingScreen(written PromptResult) string {
	return ConfigWritten(written) + "\n\n" + NextSteps(written)
}

// Only offered when bootstrap is the next step: deploy keys and NetBird come first.
func TestBootstrapNow(t *testing.T) {
	asked := 0
	confirmBootstrapNow = func(PromptResult) bool { asked++; return true }
	t.Cleanup(func() { confirmBootstrapNow = promptBootstrapNow })

	assert.False(t, BootstrapNow(PromptResult{DeployKeysStep: &ui.Step{}}))
	assert.False(t, BootstrapNow(PromptResult{NetBirdStep: &ui.Step{}}))
	assert.Equal(t, 0, asked, "not asked when there's a step before bootstrap")

	assert.True(t, BootstrapNow(PromptResult{GitHubApp: true}))
	assert.Equal(t, 1, asked)

	// No terminal to ask on, like in CI: later, without opening a form.
	origTerminal := stdinIsTerminal
	t.Cleanup(func() { stdinIsTerminal = origTerminal })
	stdinIsTerminal = func() bool { return false }
	confirmBootstrapNow = promptBootstrapNow
	assert.False(t, BootstrapNow(PromptResult{ConfigsDirectory: "/tmp/kubeaid-demo", LocalK3d: true}))
}

func boolPointer(b bool) *bool { return &b }
