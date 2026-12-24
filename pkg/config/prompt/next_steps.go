// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"

	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/utils/githubapp"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// ConfigWritten is the box config generate ends with: the files written, and the deploy keys on the repo.
func ConfigWritten(written PromptResult) string {
	lines := []string{
		"  " + filepath.Join(written.ConfigsDirectory, "general.yaml"),
		"  " + filepath.Join(written.ConfigsDirectory, "secrets.yaml") + "  " +
			lipgloss.NewStyle().Faint(true).Render("holds secrets: keep it private"),
	}
	if len(written.KeysOnRepo) > 0 {
		lines = append(lines, "", "  Deploy keys on "+written.RepoName+":")
		for _, key := range written.KeysOnRepo {
			lines = append(lines, "    "+key)
		}
	}
	if written.AgentNote != "" {
		lines = append(lines, "  "+written.AgentNote)
	}
	return ui.RenderDoneBox("Config written", lines...)
}

// NextSteps is what to do before, for and after bootstrap, for when config generate doesn't go
// straight on to it.
func NextSteps(written PromptResult) string {
	command := func(name string) string {
		return clusterdir.Command(name, written.ConfigsDirectory, written.ClusterName)
	}

	var steps []ui.Step
	// A check before the long run: config check needs no GitHub login, and creates nothing.
	check := "Check the config, without creating anything:"
	if written.DeployKeysStep != nil {
		steps = append(steps, *written.DeployKeysStep)
		check = "Check the keys work, without creating anything:"
		if written.DeployKeysToAdd == 1 {
			check = "Check the key works, without creating anything:"
		}
	}
	if written.NetBirdStep != nil {
		steps = append(steps, *written.NetBirdStep)
	}
	steps = append(steps, ui.Step{Text: check, Commands: []string{command("config check")}})
	bootstrapNotes := []string{"It shows a link: open the pull request there and merge it, then press ENTER here."}
	if written.GitHubApp {
		bootstrapNotes = []string{
			"It opens and merges its own pull request on GitHub, so keep the " + githubapp.AppSlug + " app until then.",
			"It asks you to log in to GitHub again: clusteraid keeps no login between runs.",
			"If GitHub won't merge it, for example when the branch needs a review, merge it at the link, then press ENTER here.",
		}
	}
	steps = append(steps,
		ui.Step{
			Text:     "Bootstrap the cluster:",
			Commands: []string{command("cluster bootstrap")},
			Notes:    bootstrapNotes,
		},
		ui.Step{Text: "Once it's up, see how it's doing:", Commands: []string{command("cluster status")}},
	)

	return ui.RenderSteps(steps)
}

// Finish is config generate's closing screen: the files written, then either the question whether to
// bootstrap now, or the next steps. It returns whether to bootstrap now.
func Finish(written PromptResult) bool {
	fmt.Fprint(os.Stderr, ConfigWritten(written)+"\n\n")
	if BootstrapNow(written) {
		return true
	}
	fmt.Fprint(os.Stderr, NextSteps(written))
	return false
}

// Indirected so BootstrapNow is testable: huh needs a TTY.
var confirmBootstrapNow = promptBootstrapNow

// stdinIsTerminal is false in CI and when input is piped: there's nobody to ask. Tests replace it.
var stdinIsTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) } //nolint:gosec // fd fits an int

// BootstrapNow asks whether to bootstrap the cluster now, when that's the next step: not when deploy
// keys or NetBird need setting up first. Bootstrapping in this run reuses its GitHub login.
func BootstrapNow(written PromptResult) bool {
	if written.DeployKeysStep != nil || written.NetBirdStep != nil {
		return false
	}
	return confirmBootstrapNow(written)
}

// promptBootstrapNow is false on Ctrl+C, or without a terminal to ask on.
func promptBootstrapNow(written PromptResult) bool {
	if !stdinIsTerminal() {
		return false
	}
	command := func(name string) string {
		return "  " + clusterdir.Command(name, written.ConfigsDirectory, written.ClusterName)
	}
	description := "Or later: check the config without creating anything, then bootstrap:\n" +
		command("config check") + "\n" + command("cluster bootstrap")
	if written.GitHubApp {
		description = "Now reuses your GitHub login, later asks for it again.\n" + description
	}
	// Only a cluster in Docker costs nothing and leaves this machine alone. Elsewhere bootstrap
	// creates paid servers, or installs k0s as root here, so Enter alone doesn't start it.
	now := written.LocalK3d
	err := ui.NewForm(
		huh.NewGroup(
			ui.NewConfirm().
				Title("Bootstrap the cluster now?").
				Description(description).
				Affirmative("Bootstrap now").
				Negative("Later").
				Value(&now),
		),
	).Run()
	return err == nil && now
}
