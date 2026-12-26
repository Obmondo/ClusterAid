// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package failure

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

// fakeExit records the exit codes instead of exiting, and puts the package back as it was after
// the test. Mutates package state — sequential only.
func fakeExit(t *testing.T) *[]int {
	t.Helper()
	origExit, origInteractive := exitFn, isInteractive
	t.Cleanup(func() {
		exitFn, isInteractive, beforeExit = origExit, origInteractive, nil
		exitState.Store(running)
		notAFailure.Store(false)
		cancelled.Store(false)
		configMistake.Store(false)
		globals.LogFilePath = ""
	})
	isInteractive = func() bool { return false }
	codes := []int{}
	exitFn = func(code int) { codes = append(codes, code) }
	return &codes
}

func TestExit_RunsBeforeExitOnceLastFirst(t *testing.T) {
	codes := fakeExit(t)

	order := []string{}
	BeforeExit(func() { order = append(order, "first") })
	BeforeExit(func() {
		order = append(order, "second")
		// A cleanup that fails exits again; the hooks mustn't run a second time.
		Exit()
	})

	done := make(chan struct{})
	go func() {
		Exit()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("an Exit from a cleanup step waited instead of exiting")
	}

	assert.Equal(t, []string{"second", "first"}, order)
	assert.Equal(t, []int{1, 1}, *codes)
}

// The report is saved before the cleanup, so an error a cleanup step logs isn't taken as the cause.
func TestExit_ReportsTheErrorBeforeTheCleanup(t *testing.T) {
	codes := fakeExit(t)
	logger.CreateLogger(false, []io.Writer{io.Discard, io.Discard})
	globals.LogFilePath = t.TempDir() + "/run.log"

	slog.Error("Failed installing ArgoCD")
	BeforeExit(func() { slog.Error("Failed restoring the PodDisruptionBudgets") })
	Exit()

	saved, err := os.ReadFile(strings.TrimSuffix(globals.LogFilePath, ".log") + "-failure-report.txt")
	require.NoError(t, err)
	_, after, found := strings.Cut(string(saved), "Error:\n")
	require.True(t, found)
	cause, _, _ := strings.Cut(after, "\n")
	assert.Equal(t, "  Failed installing ArgoCD", cause)
	assert.Equal(t, []int{1}, *codes)
}

// A run the user chose to end isn't a failure: the cleanup runs, and there's no report.
func TestExit_DeclinedRunHasNoReport(t *testing.T) {
	codes := fakeExit(t)
	logger.CreateLogger(false, []io.Writer{io.Discard, io.Discard})
	globals.LogFilePath = t.TempDir() + "/run.log"

	cleaned := false
	BeforeExit(func() { cleaned = true })
	slog.Error("Didn't delete main. Nothing was deleted.")
	MarkNotAFailure()
	Exit()

	assert.True(t, cleaned)
	assert.NoFileExists(t, strings.TrimSuffix(globals.LogFilePath, ".log")+"-failure-report.txt")
	assert.Equal(t, []int{1}, *codes)
}

// Ctrl+C at a question ends the run with 130, after the cleanup, and without a report.
func TestExitWith_CancelIsNotAFailure(t *testing.T) {
	codes := fakeExit(t)
	logger.CreateLogger(false, []io.Writer{io.Discard, io.Discard})
	globals.LogFilePath = t.TempDir() + "/run.log"

	cleaned := false
	BeforeExit(func() { cleaned = true })
	ExitWith(fmt.Errorf("picking the cluster: %w", huh.ErrUserAborted))

	assert.True(t, cleaned)
	assert.NoFileExists(t, strings.TrimSuffix(globals.LogFilePath, ".log")+"-failure-report.txt")
	assert.Equal(t, []int{130}, *codes)
}

// A cleanup step that fails during a cancelled run doesn't turn it into a failure.
func TestExitWith_CancelledRunStays130(t *testing.T) {
	codes := fakeExit(t)
	BeforeExit(func() { Exit() })
	ExitWith(huh.ErrUserAborted)
	assert.Equal(t, []int{130, 130}, *codes)
}
