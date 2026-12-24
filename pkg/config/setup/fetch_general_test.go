// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

	origOpen, origTerminal, origAsk := openConfigRepoFn, stdinIsTerminal, askSourceFn
	origDirectory, origName := globals.ConfigsDirectory, globals.ClusterName
	t.Cleanup(func() {
		openConfigRepoFn, stdinIsTerminal, askSourceFn = origOpen, origTerminal, origAsk
		globals.ConfigsDirectory, globals.ClusterName = origDirectory, origName
	})

	directory := filepath.Join(t.TempDir(), "configs")
	globals.ConfigsDirectory = directory
	globals.ClusterName = "demo"

	openConfigRepoFn = func(_ context.Context, url string) (configRepo, error) {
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

func writeSecrets(t *testing.T, directory string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(directory, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "secrets.yaml"), nil, 0o600))
}

func TestFetchMissingGeneralConfig(t *testing.T) {
	source := KubeAidConfigSource{RepoURL: "git@example.com:org/kubeaid-config.git"}

	t.Run("fetches clusteraid.general.yaml from the cluster's folder", func(t *testing.T) {
		directory := useFetchSeams(t, mapRepo{
			"k8s/demo/clusteraid.general.yaml":  "cluster:\n  name: demo\n",
			"k8s/demo/kubeaid-cli.general.yaml": "older\n",
		}, false, nil)
		writeSecrets(t, directory)

		require.NoError(t, FetchMissingGeneralConfig(context.Background(), source))

		content, err := os.ReadFile(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "cluster:\n  name: demo\n", string(content))
		info, err := os.Stat(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("falls back to kubeaid-cli.general.yaml", func(t *testing.T) {
		directory := useFetchSeams(t, mapRepo{"k8s/demo/kubeaid-cli.general.yaml": "older\n"}, false, nil)
		writeSecrets(t, directory)

		require.NoError(t, FetchMissingGeneralConfig(context.Background(), source))

		content, err := os.ReadFile(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "older\n", string(content))
	})

	t.Run("leaves an existing general.yaml alone", func(t *testing.T) {
		directory := useFetchSeams(t, mapRepo{}, false, nil)
		openConfigRepoFn = func(context.Context, string) (configRepo, error) {
			t.Fatal("fetched although general.yaml exists")
			return nil, nil
		}
		require.NoError(t, os.MkdirAll(directory, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(directory, "general.yaml"), []byte("mine\n"), 0o600))

		require.NoError(t, FetchMissingGeneralConfig(context.Background(), KubeAidConfigSource{}))
	})

	t.Run("without a terminal or the repo flag, says which flag to pass", func(t *testing.T) {
		useFetchSeams(t, mapRepo{}, false, nil)

		err := FetchMissingGeneralConfig(context.Background(), KubeAidConfigSource{})
		require.ErrorContains(t, err, "--kubeaid-config-url")
	})

	t.Run("without a terminal, a folder that isn't there names the ones that are", func(t *testing.T) {
		useFetchSeams(t, mapRepo{"k8s/other/clusteraid.general.yaml": "x\n"}, false, nil)

		err := FetchMissingGeneralConfig(context.Background(), source)
		require.ErrorContains(t, err, "no k8s/demo/clusteraid.general.yaml")
		require.ErrorContains(t, err, "Folders that have one: other")
	})

	t.Run("on a terminal, asks again for the folder when it isn't there", func(t *testing.T) {
		asked := []string{}
		directory := useFetchSeams(t, mapRepo{"k8s/other/clusteraid.general.yaml": "other\n"}, true,
			func(s KubeAidConfigSource, problem string) (KubeAidConfigSource, error) {
				asked = append(asked, problem)
				if problem != "" {
					s.Folder = "other"
				}
				return s, nil
			})
		writeSecrets(t, directory)

		require.NoError(t, FetchMissingGeneralConfig(context.Background(), source))

		require.Len(t, asked, 2)
		assert.Empty(t, asked[0])
		assert.Contains(t, asked[1], "Folders that have one: other")
		content, err := os.ReadFile(filepath.Join(directory, "general.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "other\n", string(content))
	})

	t.Run("stops when secrets.yaml is missing, after fetching general.yaml", func(t *testing.T) {
		directory := useFetchSeams(t, mapRepo{"k8s/demo/clusteraid.general.yaml": "x\n"}, false, nil)

		err := FetchMissingGeneralConfig(context.Background(), source)
		require.ErrorContains(t, err, "secrets.yaml is missing")
		assert.FileExists(t, filepath.Join(directory, "general.yaml"))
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

	configRepo, err := openConfigRepo(context.Background(), directory)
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

	for _, url := range []string{"https://example.com/org/kubeaid-config.git", "/srv/kubeaid-config"} {
		auth, err := configRepoAuth(url)
		require.NoError(t, err, url)
		assert.Nil(t, auth, url)
	}

	for _, url := range []string{"git@example.com:org/kubeaid-config.git", "ssh://git@example.com:2222/org/kubeaid-config.git"} {
		_, err := configRepoAuth(url)
		require.ErrorContains(t, err, "SSH agent", url)
	}
}
