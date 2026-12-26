// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// useClusterChoice saves a config for each cluster, name → general.yaml, and answers the questions.
// Mutates package state and globals — sequential only.
func useClusterChoice(t *testing.T, saved map[string]string, pick, typed string) (asked *[]string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for name, general := range saved {
		directory, err := clusterdir.For(name)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(directory, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(directory, "general.yaml"), []byte(general), 0o600))
	}

	origTerminal, origAsk, origAskName := stdinIsTerminal, askClusterFn, askClusterNameFn
	origDirectory, origName := globals.ConfigsDirectory, globals.ClusterName
	t.Cleanup(func() {
		stdinIsTerminal, askClusterFn, askClusterNameFn = origTerminal, origAsk, origAskName
		globals.ConfigsDirectory, globals.ClusterName = origDirectory, origName
	})
	globals.ConfigsDirectory, globals.ClusterName = constants.FlagNameConfigsDirectoryDefaultValue, ""
	stdinIsTerminal = func() bool { return true }

	asked = &[]string{}
	askClusterFn = func(_ context.Context, names []string) (string, error) {
		*asked = append(*asked, names...)
		return pick, nil
	}
	askClusterNameFn = func(context.Context) (string, error) {
		*asked = append(*asked, "name")
		return typed, nil
	}
	return asked
}

func TestAskWhichCluster(t *testing.T) {
	saved := map[string]string{"demo": "cloud:\n  hetzner: {}\n", "staging": "cloud:\n  aws: {}\n"}

	t.Run("a saved one", func(t *testing.T) {
		asked := useClusterChoice(t, saved, "staging", "")
		require.NoError(t, AskWhichCluster(context.Background()))
		assert.Equal(t, "staging", globals.ClusterName)
		assert.Equal(t, []string{"demo", "staging"}, *asked)
	})

	t.Run("another one", func(t *testing.T) {
		useClusterChoice(t, saved, anotherCluster, " prod ")
		require.NoError(t, AskWhichCluster(context.Background()))
		assert.Equal(t, "prod", globals.ClusterName)
	})

	t.Run("none saved asks for the name only", func(t *testing.T) {
		asked := useClusterChoice(t, nil, "", "prod")
		require.NoError(t, AskWhichCluster(context.Background()))
		assert.Equal(t, "prod", globals.ClusterName)
		assert.Equal(t, []string{"name"}, *asked)
	})

	t.Run("cancelled", func(t *testing.T) {
		useClusterChoice(t, saved, "", "")
		askClusterFn = func(context.Context, []string) (string, error) { return "", huh.ErrUserAborted }
		require.ErrorIs(t, AskWhichCluster(context.Background()), huh.ErrUserAborted)
		assert.Empty(t, globals.ClusterName)
	})

	for name, set := range map[string]func(){
		"--cluster-name":      func() { globals.ClusterName = "demo" },
		"--configs-directory": func() { globals.ConfigsDirectory = "/elsewhere" },
		"no terminal":         func() { stdinIsTerminal = func() bool { return false } },
	} {
		t.Run(name+" doesn't ask", func(t *testing.T) {
			asked := useClusterChoice(t, saved, "staging", "")
			set()
			require.NoError(t, AskWhichCluster(context.Background()))
			assert.Empty(t, *asked)
		})
	}
}

func TestClusterQuestion(t *testing.T) {
	useClusterChoice(t, map[string]string{"demo": "cloud:\n  hetzner: {}\n", "broken": "cloud: ["}, "", "")
	require.Error(t, clusterdir.ValidateName(anotherCluster), "no cluster can have this name")

	var picked string
	question := clusterQuestion(clusterdir.List(), &picked)
	question.Focus()
	view := question.View()
	t.Log("\n" + view)
	assert.Contains(t, view, "> broken")
	assert.Contains(t, view, "demo          Hetzner")
	assert.Contains(t, view, "Another one…  fetch its general.yaml from kubeaid-config")
}
