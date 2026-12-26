// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// anotherCluster is the list's value for a cluster without a saved config. No cluster can have this
// name. It isn't empty: huh hides the options above the zero value.
const anotherCluster = "another one"

// Tests replace these.
var (
	askClusterFn     = askCluster
	askClusterNameFn = askClusterName
)

// AskWhichCluster asks which cluster the run is about, when no flag says and there's a terminal, and
// sets it as --cluster-name would. It's only for a command that shows what it will do, and confirms,
// after this: picking from a list makes the wrong cluster easy to hit.
func AskWhichCluster(ctx context.Context) error {
	if globals.ClusterName != "" || !parser.UsingDefaultConfigsDirectory() || !stdinIsTerminal() {
		return nil
	}

	picked := anotherCluster
	if saved := clusterdir.List(); len(saved) > 0 {
		var err error
		if picked, err = askClusterFn(ctx, saved); err != nil {
			return err
		}
	}
	if picked == anotherCluster {
		var err error
		if picked, err = askClusterNameFn(ctx); err != nil {
			return err
		}
	}
	globals.ClusterName = strings.TrimSpace(picked)
	return nil
}

func askCluster(ctx context.Context, saved []string) (string, error) {
	var picked string
	err := ui.NewForm(huh.NewGroup(clusterQuestion(saved, &picked))).RunWithContext(ctx)
	return picked, err
}

// clusterQuestion lists the clusters with a general.yaml on this machine.
func clusterQuestion(saved []string, picked *string) *huh.Select[string] {
	width := utf8.RuneCountInString("Another one…")
	for _, name := range saved {
		width = max(width, len(name))
	}

	var options []huh.Option[string]
	for _, name := range saved {
		options = append(options, huh.NewOption(fmt.Sprintf("%-*s  %s", width, name, savedProvider(name)), name))
	}
	options = append(options,
		huh.NewOption(fmt.Sprintf("%-*s  %s", width, "Another one…", "fetch its general.yaml from kubeaid-config"), anotherCluster))
	return huh.NewSelect[string]().
		Title("Which cluster?").
		Options(options...).
		Value(picked)
}

func askClusterName(ctx context.Context) (string, error) {
	var name string
	err := ui.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("The cluster's name").
			Value(&name).
			Validate(func(value string) error { return clusterdir.ValidateName(strings.TrimSpace(value)) }),
	)).RunWithContext(ctx)
	return name, err
}

// providerNames are the keys under cloud in general.yaml, as the list shows them.
var providerNames = map[string]string{
	constants.CloudProviderAWS:       "AWS",
	constants.CloudProviderAzure:     "Azure",
	constants.CloudProviderHetzner:   "Hetzner",
	constants.CloudProviderBareMetal: "bare metal",
	constants.CloudProviderBYOH:      "your own hosts",
	constants.CloudProviderLocal:     "this machine",
}

// savedProvider is where a saved cluster runs, or "" when its general.yaml doesn't say: the config is
// checked only once it's picked.
func savedProvider(cluster string) string {
	directory, err := clusterdir.For(cluster)
	if err != nil {
		return ""
	}
	contents, err := os.ReadFile(filepath.Join(directory, "general.yaml"))
	if err != nil {
		return ""
	}
	var general struct {
		Cloud map[string]any `yaml:"cloud"`
	}
	if err := yaml.Unmarshal(contents, &general); err != nil {
		return ""
	}

	var found []string
	for key, name := range providerNames {
		if _, set := general.Cloud[key]; set {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return strings.Join(found, ", ")
}
