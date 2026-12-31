// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gossh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/Obmondo/clusteraid/internal/sshagenttest"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// mapRepo is a kubeaid-config held as path → content.
type mapRepo map[string]string

func (r mapRepo) File(filePath string) ([]byte, error) {
	content, ok := r[filePath]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(content), nil
}

func (r mapRepo) Folders() []string {
	folders := []string{}
	for _, folder := range []string{"demo", "other"} {
		if _, _, err := committedGeneralConfig(r, folder); err == nil {
			folders = append(folders, folder)
		}
	}
	return folders
}

// useFetchSeams points the configs directory at a temp dir and swaps the repo, terminal and
// prompt. Mutates package state and globals — sequential only.
func useFetchSeams(t *testing.T, repo configRepo, terminal bool, ask func(KubeAidConfigSource, string) (KubeAidConfigSource, error)) string {
	t.Helper()

	origOpen, origAuth, origTerminal, origAsk := openConfigRepoFn, configRepoAuthFn, stdinIsTerminal, askSourceFn
	origDirectory, origName := globals.ConfigsDirectory, globals.ClusterName
	origFile, origSecrets := globals.GeneralConfigFileName, globals.SecretsDirectory
	t.Cleanup(func() {
		openConfigRepoFn, configRepoAuthFn, stdinIsTerminal, askSourceFn = origOpen, origAuth, origTerminal, origAsk
		globals.ConfigsDirectory, globals.ClusterName = origDirectory, origName
		globals.GeneralConfigFileName, globals.SecretsDirectory = origFile, origSecrets
	})

	directory := filepath.Join(t.TempDir(), "configs")
	globals.ConfigsDirectory = directory
	globals.ClusterName = "demo"

	configRepoAuthFn = func(string) (transport.AuthMethod, error) { return nil, nil }
	openConfigRepoFn = func(_ context.Context, url string, _ transport.AuthMethod) (configRepo, error) {
		if url != "git@example.com:org/kubeaid-config.git" {
			return nil, errors.New("unexpected repo " + url)
		}
		return repo, nil
	}
	stdinIsTerminal = func() bool { return terminal }
	askSourceFn = ask
	if ask == nil {
		askSourceFn = func(KubeAidConfigSource, string) (KubeAidConfigSource, error) {
			t.Fatal("asked without a terminal")
			return KubeAidConfigSource{}, nil
		}
	}
	return directory
}

func getGeneral(source KubeAidConfigSource) error {
	recovery := Recovery{Source: source}
	return recovery.getGeneral(context.Background())
}

func writeSecrets(t *testing.T, directory string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(directory, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "secrets.yaml"), nil, 0o600))
}

func TestGetGeneral(t *testing.T) {
	source := KubeAidConfigSource{RepoURL: "git@example.com:org/kubeaid-config.git"}

	t.Run("fetches clusteraid.general.yaml from the cluster's folder", func(t *testing.T) {
		directory := useFetchSeams(t, mapRepo{
			"k8s/demo/clusteraid.general.yaml":  "cluster:\n  name: demo\n",
			"k8s/demo/kubeaid-cli.general.yaml": "# older\n",
		}, false, nil)
		writeSecrets(t, directory)

		require.NoError(t, getGeneral(source))

		content, err := os.ReadFile(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "cluster:\n  name: demo\n", string(content))
		info, err := os.Stat(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("falls back to kubeaid-cli.general.yaml", func(t *testing.T) {
		directory := useFetchSeams(t, mapRepo{"k8s/demo/kubeaid-cli.general.yaml": "# older\n"}, false, nil)
		writeSecrets(t, directory)

		require.NoError(t, getGeneral(source))

		content, err := os.ReadFile(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "# older\n", string(content))
	})

	t.Run("leaves an existing general.yaml alone", func(t *testing.T) {
		directory := useFetchSeams(t, mapRepo{}, false, nil)
		openConfigRepoFn = func(context.Context, string, transport.AuthMethod) (configRepo, error) {
			t.Fatal("fetched although general.yaml exists")
			return nil, nil
		}
		require.NoError(t, os.MkdirAll(directory, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(directory, "general.yaml"), []byte("mine\n"), 0o600))

		require.NoError(t, getGeneral(KubeAidConfigSource{}))
	})

	t.Run("without a terminal or the repo flag, says which flag to pass", func(t *testing.T) {
		useFetchSeams(t, mapRepo{}, false, nil)

		err := getGeneral(KubeAidConfigSource{})
		require.ErrorContains(t, err, "--kubeaid-config-url")
	})

	t.Run("without a terminal, a folder that isn't there names the ones that are", func(t *testing.T) {
		useFetchSeams(t, mapRepo{"k8s/other/clusteraid.general.yaml": "x\n"}, false, nil)

		err := getGeneral(source)
		require.ErrorContains(t, err, "no k8s/demo/clusteraid.general.yaml")
		require.ErrorContains(t, err, "Folders that have one: other")
	})

	t.Run("on a terminal, asks again for the folder when it isn't there", func(t *testing.T) {
		asked := []string{}
		directory := useFetchSeams(t, mapRepo{"k8s/other/clusteraid.general.yaml": "# other\n"}, true,
			func(s KubeAidConfigSource, problem string) (KubeAidConfigSource, error) {
				asked = append(asked, problem)
				if problem != "" {
					s.Folder = "other"
				}
				return s, nil
			})
		writeSecrets(t, directory)

		require.NoError(t, getGeneral(source))

		require.Len(t, asked, 2)
		assert.Empty(t, asked[0])
		assert.Contains(t, asked[1], "Folders that have one: other")
		content, err := os.ReadFile(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "# other\n", string(content))
	})
}

// TestOpenConfigRepo reads a real repository's newest commit, here a local one.
func TestOpenConfigRepo(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	repo, err := goGit.PlainInit(directory, false)
	require.NoError(t, err)
	for name, content := range map[string]string{
		"k8s/demo/clusteraid.general.yaml":    "demo\n",
		"k8s/legacy/kubeaid-cli.general.yaml": "legacy\n",
		"k8s/empty/argocd-apps/Chart.yaml":    "x\n",
	} {
		filePath := filepath.Join(directory, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(filePath), 0o750))
		require.NoError(t, os.WriteFile(filePath, []byte(content), 0o600))
	}
	worktree, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, worktree.AddGlob("."))
	_, err = worktree.Commit("config", &goGit.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	configRepo, err := openConfigRepo(context.Background(), directory, nil)
	require.NoError(t, err)

	content, found, err := committedGeneralConfig(configRepo, "legacy")
	require.NoError(t, err)
	assert.Equal(t, "legacy\n", string(content))
	assert.Equal(t, "k8s/legacy/kubeaid-cli.general.yaml", found)

	_, _, err = committedGeneralConfig(configRepo, "empty")
	require.ErrorIs(t, err, fs.ErrNotExist)

	assert.Equal(t, []string{"demo", "legacy"}, configRepo.Folders())
}

// Mutates SSH_AUTH_SOCK — sequential only.
func TestConfigRepoAuth(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Cleanup(func() { fetchKeyFile = "" })

	for _, url := range []string{"https://example.com/org/kubeaid-config.git", "/srv/kubeaid-config"} {
		auth, err := configRepoAuth(url)
		require.NoError(t, err, url)
		assert.Nil(t, auth, url)
	}

	origTerminal, origAsk := stdinIsTerminal, askKeyFileFn
	t.Cleanup(func() { stdinIsTerminal, askKeyFileFn = origTerminal, origAsk })

	// Without a terminal it says how to load a key.
	stdinIsTerminal = func() bool { return false }
	for _, url := range []string{"git@example.com:org/kubeaid-config.git", "ssh://git@example.com:2222/org/kubeaid-config.git"} {
		_, err := configRepoAuth(url)
		require.ErrorContains(t, err, "ssh-add", url)
	}

	// On a terminal it asks for a key file instead.
	stdinIsTerminal = func() bool { return true }
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(private, "")
	require.NoError(t, err)
	keyFile := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(block), 0o600))
	askedFor := ""
	askKeyFileFn = func(repo string) (string, error) { askedFor = repo; return keyFile, nil }

	auth, err := configRepoAuth("ssh://git@example.com:2222/org/kubeaid-config.git")
	require.NoError(t, err)
	assert.Equal(t, "org/kubeaid-config", askedFor)
	assert.IsType(t, &gossh.PublicKeys{}, auth)
	assert.Equal(t, keyFile, fetchKeyFile, "general.yaml's key for git won't be asked for again")

	askKeyFileFn = func(string) (string, error) { return filepath.Join(t.TempDir(), "missing"), nil }
	_, err = configRepoAuth("git@example.com:org/kubeaid-config.git")
	require.ErrorContains(t, err, "reading the key")
}

// Mutates SSH_AUTH_SOCK and os.Stderr — sequential only.
func TestFetchAsksForATouch(t *testing.T) {
	useFetchSeams(t, nil, false, nil)
	openConfigRepoFn, configRepoAuthFn = openConfigRepo, configRepoAuth
	sshagenttest.Start(t, sshagenttest.YubiKeyComment)
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(knownHosts, nil, 0o600))
	t.Setenv("SSH_KNOWN_HOSTS", knownHosts)

	const (
		step  = "↻ Fetching general.yaml from kubeaid-config"
		touch = "\n  👉 Touch your YubiKey if it blinks, to read acme/kubeaid-config"
	)
	fetch := func(url string) string {
		return sshagenttest.CaptureStderr(t, func() {
			require.Error(t, getGeneral(KubeAidConfigSource{RepoURL: url}))
		})
	}

	// Nothing listens on port 1.
	assert.Contains(t, fetch("ssh://git@127.0.0.1:1/acme/kubeaid-config.git"), step+touch)
	overHTTPS := fetch("https://127.0.0.1:1/acme/kubeaid-config.git")
	assert.Contains(t, overHTTPS, step)
	assert.NotContains(t, overHTTPS, "YubiKey")
}

// Mutates globals — sequential only.
func TestSourceDescription(t *testing.T) {
	directory := useFetchSeams(t, nil, true, nil)

	const hint = "\nYou also need your copy of secrets.yaml, or its values. Recover asks for them next."
	assert.Equal(t, "Recover fetches the copy bootstrap committed to kubeaid-config."+hint, sourceDescription(""))
	assert.Equal(t, "no such folder"+hint, sourceDescription("no such folder"), "also when it asks again")

	writeSecrets(t, directory)
	assert.Equal(t, "no such folder", sourceDescription("no such folder"))
}
