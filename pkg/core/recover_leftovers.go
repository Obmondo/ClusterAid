// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const leftoversTitle = "Left on this machine"

var (
	removeAllFn   = os.RemoveAll
	onInterruptFn = onInterrupt
)

// leftover is something a recover run leaves on this machine.
type leftover struct {
	// What it is, and its name or path.
	kind, name string

	// Why it matters, or "".
	note string

	// The command that deletes it by hand.
	command string

	remove func(context.Context) error
}

// recoverLeftovers offers, once per run, to delete what recover left on this machine: the k3d
// management cluster, which holds the production sealed-secrets keys once they go in, and the
// temp folder.
type recoverLeftovers struct {
	managementClusterName string
	consent               consent

	// Leave the k3d cluster out: the run didn't make it.
	keepManagementCluster bool

	// Offer nothing: the run cleans up after itself.
	keepAll bool

	// The operator pressed Ctrl+C. The run's work may still be going, so nothing is asked or
	// deleted: the list says how to delete it by hand.
	stopped atomic.Bool

	once sync.Once
}

func newRecoverLeftovers(managementClusterName string, c consent) *recoverLeftovers {
	return &recoverLeftovers{managementClusterName: managementClusterName, consent: c}
}

// offerToDelete lists what's left and asks before deleting it: --yes deletes without asking, and
// without a terminal nothing is deleted. Runs once, however often it's called: at the end of the
// run, from a failure, or on Ctrl+C.
func (l *recoverLeftovers) offerToDelete(ctx context.Context) {
	l.once.Do(func() { l.offer(ctx) })
}

func (l *recoverLeftovers) offer(ctx context.Context) {
	if l.keepAll || anotherRunOnThisMachine() {
		return
	}
	found := l.find(ctx)
	if len(found) == 0 {
		return
	}

	if l.stopped.Load() {
		printLeftoversBox(noteLines([]string{stoppedLeftoversNote(found)}))
		return
	}
	printLeftoversBox(leftoverLines(found))

	agreed, reason := l.consent.confirm(ctx, deletionPrompt{
		question:    "Delete them now?",
		affirmative: "Delete",
		negative:    "Keep (delete them yourself before you leave this machine)",
	})
	if !agreed {
		printLeftoversBox(noteLines([]string{keptLeftoversNote(found, reason)}))
		return
	}

	notes := []string{}
	for _, item := range found {
		if err := item.remove(ctx); err != nil {
			notes = append(notes, fmt.Sprintf("Couldn't delete %s %s: %v. To delete it:%s",
				item.kind, item.name, err, commandLine(item.command)))
			continue
		}
		fmt.Fprintf(os.Stderr, "  Deleted %s %s\n", item.kind, item.name)
	}
	if len(notes) > 0 {
		printLeftoversBox(noteLines(notes))
	}
}

// printLeftoversBox writes to stderr: the offer can run while a tool has stdout pointed elsewhere,
// as k3d's cluster create does, and must still be seen.
func printLeftoversBox(lines []string) {
	fmt.Fprint(os.Stderr, ui.RenderNextStepsBox(leftoversTitle, lines))
}

func noteLines(notes []string) []string {
	lines := []string{""}
	for _, note := range notes {
		for _, line := range strings.Split(note, "\n") {
			lines = append(lines, "  "+line)
		}
		lines = append(lines, "")
	}
	return lines
}

// find returns what's left. For the Local provider the k3d cluster is the recovered cluster
// itself, so it isn't a leftover.
func (l *recoverLeftovers) find(ctx context.Context) []leftover {
	found := []leftover{}

	if globals.CloudProviderName != constants.CloudProviderLocal && !l.keepManagementCluster {
		name := resolveManagementClusterName(l.managementClusterName)
		if exists, err := k3dClusterExistsFn(ctx, name); err == nil && exists {
			found = append(found, leftover{
				kind:    "k3d cluster",
				name:    name,
				note:    "holds the sealed-secrets keys",
				command: "k3d cluster delete " + utils.ShellQuote(name),
				remove:  func(ctx context.Context) error { return deleteK3DClusterFn(ctx, name) },
			})
		}
	}

	folder := constants.TempDirectory
	if info, err := os.Stat(folder); err == nil && info.IsDir() {
		found = append(found, leftover{
			kind:    "folder",
			name:    folder,
			command: "rm -rf " + utils.ShellQuote(folder),
			remove:  func(context.Context) error { return removeAllFn(folder) },
		})
	}

	return found
}

func leftoverLines(found []leftover) []string {
	lines := []string{}
	for _, item := range found {
		line := fmt.Sprintf("  %-12s %s", item.kind, item.name)
		if item.note != "" {
			line += "   " + item.note
		}
		lines = append(lines, line)
	}
	return lines
}

func keptLeftoversNote(found []leftover, reason string) string {
	note := "Kept them" + withReason(reason) + ". Delete them before you leave this machine:"
	for _, item := range found {
		note += commandLine(item.command)
	}
	return note
}

// stoppedLeftoversNote is for a run stopped with Ctrl+C: the run that carries on uses what's here.
func stoppedLeftoversNote(found []leftover) string {
	note := "Kept them: running recover again uses them. Once the recovery is done, delete them:"
	for _, item := range found {
		note += commandLine(item.command)
	}
	return note
}

// onInterrupt runs fn, then ends the run, when the operator presses Ctrl+C outside a question; a
// question handles its own Ctrl+C. The returned function stops listening.
func onInterrupt(fn func()) (stopListening func()) {
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	done := make(chan struct{})

	go func() {
		select {
		case <-interrupts:
			fn()
			exitCancelled()
		case <-done:
		}
	}()

	return func() {
		signal.Stop(interrupts)
		close(done)
	}
}
