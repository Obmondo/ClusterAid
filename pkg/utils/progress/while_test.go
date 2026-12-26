// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package progress

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWhile(t *testing.T) {
	var screen strings.Builder
	While(&screen, "Reading the backups", func() {
		assert.Equal(t, "↻ Reading the backups", screen.String())
	})
	assert.Equal(t, "↻ Reading the backups\033[2K\r", screen.String(), "its line is erased")
}

func TestNote(t *testing.T) {
	var screen strings.Builder
	While(&screen, "Reading git", func() {
		Note(context.Background(), "first")
		Note(context.Background(), "second")
	})
	assert.Equal(t, "↻ Reading git\n  first\033[2K\r  second\033[2K\r\033[F\033[2K\r", screen.String(),
		"a note replaces the one before, and both lines are erased")

	screen.Reset()
	While(&screen, "Reading more", func() {})
	assert.Equal(t, "↻ Reading more\033[2K\r", screen.String(), "an earlier note is forgotten")
}
