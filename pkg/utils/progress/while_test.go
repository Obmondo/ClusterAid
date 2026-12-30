// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package progress

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/internal/sshagenttest"
)

// onScreen is what a terminal shows after output, for the codes a run without a bar writes.
func onScreen(t *testing.T, output string) string {
	t.Helper()

	rows, at, column := []string{""}, 0, 0
	for output != "" {
		switch {
		case strings.HasPrefix(output, rowUp):
			require.Positive(t, at, "went above the first row")
			at, column = at-1, 0
			output = strings.TrimPrefix(output, rowUp)
		case strings.HasPrefix(output, clearRow):
			rows[at], column = "", 0
			output = strings.TrimPrefix(output, clearRow)
		case output[0] == '\n':
			at, column = at+1, 0
			if at == len(rows) {
				rows = append(rows, "")
			}
			output = output[1:]
		default:
			require.Len(t, rows[at], column, "wrote over text in row %q", rows[at])
			rows[at] += output[:1]
			column++
			output = output[1:]
		}
	}
	return strings.TrimRight(strings.Join(rows, "\n"), "\n")
}

func TestWhile(t *testing.T) {
	var screen strings.Builder
	While(&screen, "Reading the backups", func() {
		assert.Equal(t, "↻ Reading the backups", screen.String())
	})
	assert.Equal(t, "↻ Reading the backups\033[2K\r", screen.String(), "its line is erased")
}

func TestStopActiveErasesWhilesLine(t *testing.T) {
	var screen strings.Builder
	While(&screen, "Reading the key backups", func() {
		StopActive()
		screen.WriteString("To carry on, run it again.")
	})
	assert.Equal(t, "To carry on, run it again.", onScreen(t, screen.String()))
}

func TestNote(t *testing.T) {
	var screen strings.Builder
	While(&screen, "Reading git", func() {
		Note(context.Background(), "first")
		Note(context.Background(), "second")
	})
	assert.Equal(t, "↻ Reading git\n  first\033[2K\r\033[F\n  second\033[2K\r\033[F\033[2K\r", screen.String(),
		"a note replaces the one before, and both lines are erased")

	screen.Reset()
	While(&screen, "Reading more", func() {})
	assert.Equal(t, "↻ Reading more\033[2K\r", screen.String(), "an earlier note is forgotten")
}

func TestTouchWithoutBar(t *testing.T) {
	const (
		step  = "↻ Reading git"
		touch = "\n  👉 Touch your YubiKey if it blinks, to "
	)
	sshagenttest.Start(t, sshagenttest.YubiKeyComment)
	ctx := context.Background()
	request := func(reason string) func() { return FromCtx(ctx).RequestYubiKeyTouch(reason) }

	tests := map[string]func(t *testing.T, shows func(want string)){
		"touch then done": func(_ *testing.T, shows func(string)) {
			release := request("fetch acme/config")
			shows(step + touch + "fetch acme/config")
			release()
			shows(step)
			release()
			shows(step)
		},
		"touch then note": func(_ *testing.T, shows func(string)) {
			release := request("fetch acme/config")
			Note(ctx, "Trying again")
			Note(ctx, "Trying once more")
			shows(step + touch + "fetch acme/config\n  Trying once more")
			release()
			shows(step + "\n  Trying once more")
		},
		"note then touch": func(_ *testing.T, shows func(string)) {
			Note(ctx, "Trying again")
			release := request("fetch acme/config")
			shows(step + "\n  Trying again" + touch + "fetch acme/config")
			release()
			shows(step + "\n  Trying again")
		},
		"two touches, one after the other": func(_ *testing.T, shows func(string)) {
			request("clone acme/config")()
			release := request("fetch acme/config")
			shows(step + touch + "fetch acme/config")
			release()
			shows(step)
		},
		"two touches at once": func(_ *testing.T, shows func(string)) {
			releaseFirst := request("reach server 1")
			releaseSecond := request("reach server 2")
			shows(step + touch + "reach server 1" + touch + "reach server 2")
			releaseFirst()
			shows(step + touch + "reach server 2")
			releaseSecond()
			shows(step)
		},
		"work that leaves its touch": func(_ *testing.T, _ func(string)) {
			Note(ctx, "Trying again")
			request("fetch acme/config")
		},
		"concurrent": func(_ *testing.T, shows func(string)) {
			var all sync.WaitGroup
			for range 8 {
				all.Go(func() { request("reach a server")() })
				all.Go(func() { Note(ctx, "Waiting") })
			}
			all.Wait()
			shows(step + "\n  Waiting")
		},
	}
	for name, work := range tests {
		t.Run(name, func(t *testing.T) {
			var screen strings.Builder
			While(&screen, "Reading git", func() {
				work(t, func(want string) {
					t.Helper()
					assert.Equal(t, want, onScreen(t, screen.String()))
				})
			})
			assert.Empty(t, onScreen(t, screen.String()), "nothing is left when the step is done")
		})
	}

	t.Run("released after the step", func(t *testing.T) {
		var screen, next strings.Builder
		var release func()
		While(&screen, "Reading git", func() { release = request("fetch acme/config") })
		While(&next, "Reading more", func() {
			release()
			assert.Equal(t, "↻ Reading more", next.String())
		})
		assert.Empty(t, onScreen(t, screen.String()))
	})

	t.Run("without a step", func(t *testing.T) {
		written := sshagenttest.CaptureStderr(t, func() {
			release := request("fetch acme/config")
			Note(ctx, "Trying again")
			release()
		})
		assert.Contains(t, written, touch[1:]+"fetch acme/config")
		assert.Equal(t, "  Trying again", onScreen(t, written), "the note stays, on a line of its own")
	})

	t.Run("under a bar that ctx doesn't carry", func(t *testing.T) {
		bar := New("header")
		defer bar.Finish()
		assert.NotContains(t, sshagenttest.CaptureStderr(t, func() { request("fetch acme/config")() }), "YubiKey")
	})
}

func TestTouchWithoutBarNeedsAHardwareKey(t *testing.T) {
	touch := func() { FromCtx(context.Background()).RequestYubiKeyTouch("fetch acme/config")() }

	t.Setenv("SSH_AUTH_SOCK", "")
	assert.Empty(t, sshagenttest.CaptureStderr(t, touch), "no agent")

	sshagenttest.Start(t, "you@laptop")
	assert.Empty(t, sshagenttest.CaptureStderr(t, touch), "a software key")
}

// The bar's own line keeps its wording.
func TestTouchWithBar(t *testing.T) {
	sshagenttest.Start(t, sshagenttest.YubiKeyComment)
	bar := New("header")
	defer bar.Finish()
	var out strings.Builder
	bar.writer.inner = &out

	bar.RequestYubiKeyTouch("clone acme/config")()
	assert.Contains(t, out.String(), "\033[2K\r  👉 Tap YubiKey to clone acme/config\n\033[2K\r\033[F\033[2K\r")
}
