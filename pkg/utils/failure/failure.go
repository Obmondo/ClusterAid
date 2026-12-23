// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package failure ends a failed run the same way everywhere, and offers to send a failure report.
package failure

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/huh"

	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// How far the first Exit got.
const (
	running int32 = iota
	cleaningUp
	asking
)

var (
	beforeExitMu sync.Mutex
	beforeExit   []func()

	// exitFn ends the process. Tests swap it.
	exitFn = os.Exit

	exitState     atomic.Int32
	configMistake atomic.Bool
	notAFailure   atomic.Bool
	cancelled     atomic.Bool
)

// MarkConfigMistake says the run is failing because of the user's config files, like a missing
// file or a value that fails validation. Its failure report is saved but not offered for sending:
// the error already says what to fix.
func MarkConfigMistake() {
	configMistake.Store(true)
}

// MarkNotAFailure says the run is ending without failing: the user chose not to go on, like
// answering No, there was no terminal to ask on, or there's nothing to do. There's no failure
// report.
func MarkNotAFailure() {
	notAFailure.Store(true)
}

// BeforeExit registers fn to run when a failed run ends through Exit, so a run that fails still
// gets to clean up after itself. Each function runs at most once, the last registered first.
func BeforeExit(fn func()) {
	beforeExitMu.Lock()
	defer beforeExitMu.Unlock()
	beforeExit = append(beforeExit, fn)
}

// runBeforeExit takes the registered functions before running them, so one that fails and calls
// Exit itself doesn't run them again.
func runBeforeExit() {
	beforeExitMu.Lock()
	hooks := beforeExit
	beforeExit = nil
	beforeExitMu.Unlock()

	for i := len(hooks) - 1; i >= 0; i-- {
		hooks[i]()
	}
}

// Exit saves the failure report, runs the BeforeExit functions, prints what a bug report needs,
// offers to send the report, then exits with code 1.
// Commands should return their error to main, which calls this. Code that can't return errors
// yet, like the assert helpers, calls it directly. Cancelling isn't a failure, so it exits with
// 130 and doesn't use this.
func Exit() {
	if !exitState.CompareAndSwap(running, cleaningUp) {
		exitAgain()
		return
	}

	progress.StopActive()
	if notAFailure.Load() {
		runBeforeExit()
		exitFn(1)
		return
	}

	// Built before the cleanup: the report takes the last logged error as the cause, and one a
	// cleanup step logs mustn't replace it.
	report, reportPath := prepareReport()
	runBeforeExit()

	exitState.Store(asking)
	printRunInfo()
	offerReport(report, reportPath)
	exitFn(1)
}

// ExitWith ends a run that main got err from. Ctrl+C at a question isn't a failure: the run ends
// with 130, after the BeforeExit functions, and without a failure report.
func ExitWith(err error) {
	if !errors.Is(err, huh.ErrUserAborted) {
		slog.Error(err.Error())
		Exit()
		return
	}
	cancelled.Store(true)
	if exitState.CompareAndSwap(running, cleaningUp) {
		notAFailure.Store(true)
		runBeforeExit()
	}
	fmt.Fprintln(os.Stderr, "  Cancelled.")
	exitFn(130)
}

// exitAgain ends a second Exit: a BeforeExit function that failed, or another goroutine that failed
// too. While the first Exit asks about the report it waits, but not forever, in case the first one
// never gets to exit. A cancelled run still exits with 130.
func exitAgain() {
	if exitState.Load() == asking {
		time.Sleep(3*promptTimeout + sendTimeout + time.Minute)
	} else if !notAFailure.Load() {
		printRunInfo()
	}
	if cancelled.Load() {
		exitFn(130)
		return
	}
	exitFn(1)
}

func printRunInfo() {
	fmt.Fprintf(os.Stderr, "\nclusteraid %s, %s/%s\n", globals.KubeaidCLIVersion, runtime.GOOS, runtime.GOARCH)
	if globals.LogFilePath != "" {
		fmt.Fprintf(os.Stderr, "Log file: %s\n", globals.LogFilePath)
	}
}

// ReportCrash, deferred first thing in main, logs a panic in the main goroutine with its stack and
// ends the run through Exit, so a crash gets a failure report too. A panic in another goroutine
// can't be recovered here, and still ends the run without one.
func ReportCrash() {
	if r := recover(); r != nil {
		slog.Error("clusteraid crashed", slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
		Exit()
	}
}
