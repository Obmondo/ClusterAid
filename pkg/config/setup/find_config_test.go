// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// useMachine gives the test its own home and per-user config root, and the parsed general.yaml of a
// Hetzner cluster called demo. It returns a folder to work in. Mutates globals — sequential only.
func useMachine(t *testing.T) string {
	t.Helper()
	useFetchSeams(t, nil, true, func(KubeAidConfigSource, string) (KubeAidConfigSource, error) {
		t.Fatal("asked for the repository")
		return KubeAidConfigSource{}, nil
	})
	origGeneral, origSecrets, origProvider := config.ParsedGeneralConfig, config.ParsedSecretsConfig, globals.CloudProviderName
	t.Cleanup(func() {
		config.ParsedGeneralConfig, config.ParsedSecretsConfig, globals.CloudProviderName = origGeneral, origSecrets, origProvider
	})
	config.ParsedGeneralConfig = &config.GeneralConfig{
		Cluster: config.ClusterConfig{Name: "demo"},
		Cloud:   config.CloudConfig{Hetzner: &config.HetznerConfig{Mode: constants.HetznerModeHCloud}},
	}
	config.ParsedSecretsConfig = &config.SecretsConfig{}
	globals.CloudProviderName, globals.ClusterName = constants.CloudProviderHetzner, ""

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	return home
}

func put(t *testing.T, contents string, elements ...string) string {
	t.Helper()
	file := filepath.Join(elements...)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, []byte(contents), 0o600))
	return file
}

func TestFindGeneralConfig(t *testing.T) {
	const older, newer = "kubeaid-cli.general.yaml", "clusteraid.general.yaml"
	pick := func(want ...string) func([]string) (string, error) {
		return func(folders []string) (string, error) {
			assert.Equal(t, want, folders)
			return folders[1], nil
		}
	}

	for name, test := range map[string]struct {
		files       []string
		start       string
		clusterName string
		folder      string
		ask         func([]string) (string, error)
		want        string
		err         string
	}{
		"its own general.yaml first":         {files: []string{"general.yaml", newer}, want: "general.yaml"},
		"the committed copy":                 {files: []string{older}, want: older},
		"the newer committed copy first":     {files: []string{older, newer}, want: newer},
		"a cluster's folder in a checkout":   {files: []string{"k8s/demo/" + older}, start: "k8s/demo", want: "k8s/demo/" + older},
		"a checkout and the cluster's name":  {files: []string{"k8s/demo/" + older, "k8s/other/" + newer}, clusterName: "demo", want: "k8s/demo/" + older},
		"a checkout and the folder's name":   {files: []string{"k8s/demo/" + older, "k8s/other/" + newer}, clusterName: "demo", folder: "other", want: "k8s/other/" + newer},
		"a checkout with one cluster":        {files: []string{"k8s/demo/" + older, "k8s/empty/Chart.yaml"}, want: "k8s/demo/" + older},
		"a checkout with several, asks":      {files: []string{"k8s/demo/" + older, "k8s/other/" + newer}, ask: pick("demo", "other"), want: "k8s/other/" + newer},
		"a checkout with several, can't ask": {files: []string{"k8s/demo/" + older, "k8s/other/" + newer}, err: "--cluster-name <name> to say which one:\n  demo\n  other"},
		"a checkout without the cluster":     {files: []string{"k8s/other/" + newer}, clusterName: "demo"},
		"nothing":                            {files: []string{"README.md"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := useMachine(t)
			for _, file := range test.files {
				put(t, "", root, file)
			}
			globals.ConfigsDirectory, globals.ClusterName = filepath.Join(root, test.start), test.clusterName

			found, err := findGeneralConfig(test.folder, test.ask)
			if test.err != "" {
				require.ErrorContains(t, err, test.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want != "", found)
			if found {
				assert.Equal(t, filepath.Join(root, test.want), globals.GeneralConfigFilePath())
			}
		})
	}
}

const (
	fits   = "hetzner: {apiToken: made-up}\n"
	unfit  = "aws: {profile: other}\n"
	inHome = ".config/clusteraid/demo/configs/secrets.yaml"
)

func TestFindSecretsConfig(t *testing.T) {
	for name, test := range map[string]struct {
		files  map[string]string
		given  string // The checkout, unless set.
		want   string
		looked []string
	}{
		"the configs directory first":   {files: map[string]string{"repo/secrets.yaml": fits, "repo/k8s/demo/secrets.yaml": fits, inHome: fits}, want: "repo/secrets.yaml"},
		"then the cluster's folder":     {files: map[string]string{"repo/k8s/demo/secrets.yaml": fits, inHome: fits}, want: "repo/k8s/demo/secrets.yaml"},
		"then its own directory":        {files: map[string]string{inHome: fits}, want: inHome},
		"from the folder, the checkout": {files: map[string]string{"repo/secrets.yaml": fits}, given: "repo/k8s/demo", want: "repo/secrets.yaml"},
		"past another cluster's":        {files: map[string]string{"repo/secrets.yaml": unfit, inHome: fits}, want: inHome},
		"none that fits": {
			files: map[string]string{inHome: unfit},
			looked: []string{
				"~/repo/secrets.yaml", "~/repo/k8s/demo/secrets.yaml",
				"~/" + inHome + ": it has no hetzner.apiToken, which demo needs. Is it another cluster's?",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := useMachine(t)
			for file, contents := range test.files {
				put(t, contents, home, file)
			}
			globals.ConfigsDirectory = filepath.Join(home, "repo/k8s/demo")
			given := test.given
			if given == "" {
				given = "repo"
			}

			found, looked, err := findSecretsConfig(filepath.Join(home, given))
			require.NoError(t, err)
			assert.Equal(t, test.looked, looked)
			assert.Equal(t, test.want != "", found)
			if found {
				assert.Equal(t, filepath.Join(home, test.want), globals.SecretsConfigFilePath())
			}
		})
	}
}

// The printed commands name the configs directory, so a run with it must find both files again.
func TestPrintedCommandFindsTheFilesAgain(t *testing.T) {
	home := useMachine(t)
	put(t, "", home, "repo/k8s/demo/kubeaid-cli.general.yaml")
	put(t, fits, home, inHome)
	globals.ConfigsDirectory = filepath.Join(home, "repo")

	found, err := findGeneralConfig("", nil)
	require.NoError(t, err)
	require.True(t, found)
	folder := filepath.Join(home, "repo/k8s/demo")
	assert.Contains(t, clusterdir.Command("cluster recover", globals.ConfigsDirectory, "demo"), "--configs-directory "+folder)

	globals.GeneralConfigFileName = "general.yaml"
	found, err = findGeneralConfig("", nil)
	require.NoError(t, err)
	require.True(t, found)
	found, _, err = findSecretsConfig(globals.ConfigsDirectory)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, filepath.Join(home, inHome), globals.SecretsConfigFilePath())
}

func TestDirectoryForSecrets(t *testing.T) {
	home := useMachine(t)
	own := filepath.Join(home, filepath.Dir(inHome))
	put(t, "", home, "repo/.git/HEAD")
	put(t, "gitdir: elsewhere\n", home, "worktree/.git")
	put(t, "", home, "plain/notes")
	require.NoError(t, os.Symlink(filepath.Join(home, "repo"), filepath.Join(home, "link")))

	for directory, want := range map[string]string{
		"repo": own, "repo/k8s/demo": own, "worktree/k8s/demo": own, "link/k8s": own,
		"plain": filepath.Join(home, "plain"), "plain/new": filepath.Join(home, "plain/new"),
	} {
		globals.ConfigsDirectory = filepath.Join(home, directory)
		got, err := directoryForSecrets("demo")
		require.NoError(t, err)
		assert.Equal(t, want, got, directory)
	}
}

func TestFetchedGeneralConfigStaysOutOfACheckout(t *testing.T) {
	home := useMachine(t)
	put(t, "", home, "repo/.git/HEAD")
	source := KubeAidConfigSource{RepoURL: "git@example.com:org/kubeaid-config.git", Folder: "demo"}
	stdinIsTerminal = func() bool { return false }
	savedAuth := configRepoAuthFn
	t.Cleanup(func() { configRepoAuthFn = savedAuth })
	configRepoAuthFn = func(string) (transport.AuthMethod, error) { return nil, nil }
	openConfigRepoFn = func(context.Context, string, transport.AuthMethod) (configRepo, error) {
		return mapRepo{"k8s/demo/clusteraid.general.yaml": "cluster: {name: demo}\n"}, nil
	}
	checkout := filepath.Join(home, "repo")
	own := filepath.Join(home, ".config/clusteraid/demo/configs")

	globals.ConfigsDirectory = checkout
	require.NoError(t, getGeneral(source))
	assert.Equal(t, own, globals.ConfigsDirectory)
	assert.FileExists(t, filepath.Join(own, "general.yaml"))
	assert.NoFileExists(t, filepath.Join(checkout, "general.yaml"))

	globals.ConfigsDirectory = checkout
	put(t, "# mine\n", own, "general.yaml")
	require.ErrorContains(t, getGeneral(source), "--cluster-name demo")
	contents, err := os.ReadFile(filepath.Join(own, "general.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "# mine\n", string(contents))
}

func TestPrepareNamesWhereItLooked(t *testing.T) {
	home := useMachine(t)
	globals.ConfigsDirectory = filepath.Join(home, "configs")

	err := getSecretsConfig(context.Background(), nil, globals.ConfigsDirectory)
	require.EqualError(t, err, "demo has no secrets.yaml. Looked in:\n  ~/configs/secrets.yaml\n  ~/"+inHome)

	_, err = os.Stat(filepath.Join(home, ".config"))
	assert.True(t, errors.Is(err, os.ErrNotExist), "nothing was written")
}
