// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/internal/sshagenttest"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/config/prompt"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// elsewhere is a general.yaml from another computer, with that computer's key files.
const elsewhere = `# our cluster
git:
  privateKeyFilePath: /elsewhere/operator
  useSSHAgent: false
  caBundlePath: /elsewhere/ca.pem
forkURLs:
  kubeaidConfig:
    url: git@example.com:org/kubeaid-config.git
cluster:
  name: demo
  argoCD:
    deployKeys:
      kubeaidConfig:
        privateKeyFilePath: /elsewhere/argocd # read-only
cloud:
  hetzner:
    mode: hcloud
    sshKeyPair:
      privateKeyFilePath: /elsewhere/operator
`

// findFiles runs the check on general, and returns the files asked about, what it showed, and the error.
func findFiles(
	t *testing.T, recovery Recovery, configs, general string, answer func(prompt.MissingFile) (prompt.FoundFile, error),
) (asked []prompt.MissingFile, shown string, err error) {
	t.Helper()
	origAsk, origNew, origContents := askMissingFileFn, newArgoCDKeyFn, config.GeneralConfigFileContents
	t.Cleanup(func() {
		askMissingFileFn, newArgoCDKeyFn, config.GeneralConfigFileContents = origAsk, origNew, origContents
	})
	globals.ConfigsDirectory, globals.GeneralConfigFileName = configs, generalConfigName
	put(t, general, configs, "general.yaml")
	parser.UseGeneralConfig(context.Background(), []byte(general))
	askMissingFileFn = func(_ context.Context, file prompt.MissingFile) (prompt.FoundFile, error) {
		asked = append(asked, file)
		return answer(file)
	}
	newArgoCDKeyFn = func(_ context.Context, clusterName, repoURL string) (string, error) {
		assert.Equal(t, "demo git@example.com:org/kubeaid-config.git", clusterName+" "+repoURL)
		return "/here/new-argocd", nil
	}
	shown = sshagenttest.CaptureStderr(t, func() { err = recovery.findMissingFiles(context.Background()) })
	return asked, shown, err
}

func noQuestion(t *testing.T) func(prompt.MissingFile) (prompt.FoundFile, error) {
	t.Helper()
	return func(file prompt.MissingFile) (prompt.FoundFile, error) {
		t.Fatal("asked for " + file.Path)
		return prompt.FoundFile{}, nil
	}
}

func TestFilesFromAnotherComputerAreAskedForOnce(t *testing.T) {
	configs := filepath.Join(useMachine(t), "configs")

	asked, _, err := findFiles(t, Recovery{}, configs, elsewhere, func(file prompt.MissingFile) (prompt.FoundFile, error) {
		switch file.Path {
		case "/elsewhere/operator":
			return prompt.FoundFile{Agent: true}, nil
		case "/elsewhere/argocd":
			return prompt.FoundFile{MakeNew: true}, nil
		}
		return prompt.FoundFile{Path: "/here/ca.pem"}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, []prompt.MissingFile{
		{What: "The key for git and the servers", Path: "/elsewhere/operator", Key: true, CanAgent: true},
		{What: "The CA certificate for git", Path: "/elsewhere/ca.pem"},
		{What: "Argo CD's key for kubeaid-config", Path: "/elsewhere/argocd", Key: true, CanNew: true},
	}, asked)

	saved, err := os.ReadFile(filepath.Join(configs, "general.yaml"))
	require.NoError(t, err)
	assert.Equal(t, `# our cluster
git:
  useSSHAgent: true
  caBundlePath: /here/ca.pem
forkURLs:
  kubeaidConfig:
    url: git@example.com:org/kubeaid-config.git
cluster:
  name: demo
  argoCD:
    deployKeys:
      kubeaidConfig:
        privateKeyFilePath: /here/new-argocd # read-only
cloud:
  hetzner:
    mode: hcloud
    sshKeyPair:
      useSSHAgent: true
`, string(saved))
	assert.Equal(t, string(saved), string(config.GeneralConfigFileContents))

	parsed := config.ParsedGeneralConfig
	assert.True(t, parsed.Git.UseSSHAgent)
	assert.True(t, parsed.Cloud.Hetzner.SSHKeyPair.UseSSHAgent)
	assert.Empty(t, parsed.Cloud.Hetzner.SSHKeyPair.PrivateKeyFilePath)
	assert.Equal(t, "/here/new-argocd", parsed.Cluster.ArgoCD.DeployKeys.KubeaidConfig.PrivateKeyFilePath)
}

func TestAnswersKeepTheFilesIndent(t *testing.T) {
	const general = `cluster:
    name: demo
git:
    privateKeyFilePath: /elsewhere/operator
    knownHosts:
        - one
cloud:
    hetzner:
        mode: hcloud
`
	configs := filepath.Join(useMachine(t), "configs")
	_, _, err := findFiles(t, Recovery{}, configs, general, func(prompt.MissingFile) (prompt.FoundFile, error) {
		return prompt.FoundFile{Path: "/here/operator"}, nil
	})
	require.NoError(t, err)

	saved, err := os.ReadFile(filepath.Join(configs, "general.yaml"))
	require.NoError(t, err)
	assert.Equal(t, strings.Replace(general, "/elsewhere/", "/here/", 1), string(saved))
}

func TestFilesThatAreHereArentAskedFor(t *testing.T) {
	home := useMachine(t)
	put(t, "key", home, "key")
	general := strings.NewReplacer("/elsewhere/operator", "~/key", "/elsewhere/argocd", filepath.Join(home, "key"),
		"/elsewhere/ca.pem", filepath.Join(home, "key")).Replace(elsewhere)

	_, _, err := findFiles(t, Recovery{}, filepath.Join(home, "configs"), general, noQuestion(t))
	require.NoError(t, err)

	saved, err := os.ReadFile(filepath.Join(home, "configs", "general.yaml"))
	require.NoError(t, err)
	assert.Equal(t, general, string(saved))
}

func TestAgentKeysNeedNoFile(t *testing.T) {
	configs := filepath.Join(useMachine(t), "configs")
	_, _, err := findFiles(t, Recovery{}, configs,
		"git:\n  privateKeyFilePath: /elsewhere/operator\n  useSSHAgent: true\n", noQuestion(t))
	require.NoError(t, err)
}

func TestMissingFilesWithoutAsking(t *testing.T) {
	for name, yes := range map[string]bool{"no terminal": false, "--yes": true} {
		t.Run(name, func(t *testing.T) {
			configs := filepath.Join(useMachine(t), "configs")
			stdinIsTerminal = func() bool { return yes }

			_, _, err := findFiles(t, Recovery{Yes: yes}, configs, elsewhere, noQuestion(t))
			require.Error(t, err)
			for _, want := range []string{
				"/elsewhere/operator", "git and the servers", "/elsewhere/argocd", "/elsewhere/ca.pem",
				filepath.Join(configs, "general.yaml"), "Nothing was changed",
			} {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestStoppingAtAMissingFileChangesNothing(t *testing.T) {
	configs := filepath.Join(useMachine(t), "configs")
	_, _, err := findFiles(t, Recovery{}, configs, elsewhere, func(file prompt.MissingFile) (prompt.FoundFile, error) {
		if file.CanAgent {
			return prompt.FoundFile{Agent: true}, nil
		}
		return prompt.FoundFile{}, huh.ErrUserAborted
	})
	require.ErrorIs(t, err, huh.ErrUserAborted)

	saved, err := os.ReadFile(filepath.Join(configs, "general.yaml"))
	require.NoError(t, err)
	assert.Equal(t, elsewhere, string(saved))
}

// A git checkout's files are never changed: the answers hold for this run.
func TestAnswersArentSavedInACheckout(t *testing.T) {
	checkout := filepath.Join(useMachine(t), "kubeaid-config")
	put(t, "", checkout, ".git", "HEAD")
	configs := filepath.Join(checkout, "k8s", "demo")

	_, shown, err := findFiles(t, Recovery{}, configs, elsewhere, func(prompt.MissingFile) (prompt.FoundFile, error) {
		return prompt.FoundFile{Path: "/here/file"}, nil
	})
	require.NoError(t, err)
	assert.Contains(t, shown, "git checkout")
	assert.Equal(t, "/here/file", config.ParsedGeneralConfig.Git.PrivateKeyFilePath)

	saved, err := os.ReadFile(filepath.Join(configs, "general.yaml"))
	require.NoError(t, err)
	assert.Equal(t, elsewhere, string(saved))
}

// Recover checks the backups before it asks for files, and the files before it reads them.
func TestPrepareRecoverChecksInOrder(t *testing.T) {
	configs := filepath.Join(useMachine(t), "configs")
	stdinIsTerminal = func() bool { return false }
	origContents, origNever := config.GeneralConfigFileContents, parser.NeverMakeUpSecrets
	t.Cleanup(func() { config.GeneralConfigFileContents, parser.NeverMakeUpSecrets = origContents, origNever })
	globals.ConfigsDirectory, globals.GeneralConfigFileName = configs, generalConfigName
	put(t, elsewhere, configs, "general.yaml")

	refusal := ""
	recovery := Recovery{Check: func() (string, string) { return refusal, "" }}
	require.ErrorContains(t, PrepareRecover(context.Background(), recovery), "/elsewhere/operator")
	refusal = "no backups"
	require.EqualError(t, PrepareRecover(context.Background(), recovery), "no backups")
}

// The key file that fetched general.yaml is git's key, so it isn't asked for again.
func TestTheFetchKeyIsntAskedForAgain(t *testing.T) {
	configs := filepath.Join(useMachine(t), "configs")
	t.Cleanup(func() { fetchKeyFile = "" })
	fetchKeyFile = "/here/operator"
	general := strings.Replace(elsewhere, "    sshKeyPair:\n      privateKeyFilePath: /elsewhere/operator\n",
		"    sshKeyPair:\n      privateKeyFilePath: /elsewhere/servers\n", 1)

	asked, _, err := findFiles(t, Recovery{}, configs, general, func(file prompt.MissingFile) (prompt.FoundFile, error) {
		return prompt.FoundFile{Path: "/here/" + filepath.Base(file.Path)}, nil
	})
	require.NoError(t, err)
	var paths []string
	for _, file := range asked {
		paths = append(paths, file.Path)
	}
	assert.Equal(t, []string{"/elsewhere/ca.pem", "/elsewhere/argocd", "/elsewhere/servers"}, paths)
	assert.Equal(t, "/here/operator", config.ParsedGeneralConfig.Git.PrivateKeyFilePath)
}

// A general.yaml that reads git through the SSH agent, fetched with a key file on a machine with
// no agent, reads git with that key file.
func TestTheFetchKeyReplacesAMissingAgent(t *testing.T) {
	configs := filepath.Join(useMachine(t), "configs")
	t.Cleanup(func() { fetchKeyFile = "" })
	fetchKeyFile = "/here/operator"
	const general = `git:
  useSSHAgent: true
cluster:
  name: demo
cloud:
  hetzner:
    mode: hcloud
    sshKeyPair:
      useSSHAgent: true
`
	_, _, err := findFiles(t, Recovery{}, configs, general, noQuestion(t))
	require.NoError(t, err)
	assert.False(t, config.ParsedGeneralConfig.Git.UseSSHAgent)
	assert.Equal(t, "/here/operator", config.ParsedGeneralConfig.Git.PrivateKeyFilePath)

	fetchKeyFile = ""
	_, _, err = findFiles(t, Recovery{}, configs, general, noQuestion(t))
	require.NoError(t, err)
	assert.True(t, config.ParsedGeneralConfig.Git.UseSSHAgent, "with the agent, it stays as it is")
}
