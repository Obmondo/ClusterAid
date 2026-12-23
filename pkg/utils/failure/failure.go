// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package failure ends a failed run the same way everywhere.
package failure

import (
	"fmt"
	"os"
	"runtime"
	"sync"

	"github.com/Obmondo/clusteraid/pkg/globals"
)

var (
	beforeExitMu sync.Mutex
	beforeExit   []func()

	// exitFn ends the process. Tests swap it.
	exitFn = os.Exit
)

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

// Exit runs the BeforeExit functions, prints what a bug report needs, then exits with code 1.
// Commands should return their error to main, which calls this. Code that can't return errors
// yet, like the assert helpers, calls it directly. Cancelling isn't a failure, so it exits with
// 130 and doesn't use this.
func Exit() {
	runBeforeExit()

	fmt.Fprintf(os.Stderr, "\nclusteraid %s, %s/%s\n", globals.KubeaidCLIVersion, runtime.GOOS, runtime.GOARCH)
	if globals.LogFilePath != "" {
		fmt.Fprintf(os.Stderr, "Log file: %s\n", globals.LogFilePath)
	}
	exitFn(1)
}
