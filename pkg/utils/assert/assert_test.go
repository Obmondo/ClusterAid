// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package assert

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

// Ctrl+C at a question ends the run with 130 and no failure report, however deep the question was
// asked. Any other error is a failure, with a report. The run is a process of its own, since it exits.
func TestAssertErrNil_CancelIsNotAFailure(t *testing.T) {
	errs := map[string]error{
		"cancelled": fmt.Errorf("reading the token: %w", huh.ErrUserAborted),
		"failed":    errors.New("reading the token: no such file"),
	}
	const runEnv, logEnv = "TEST_ASSERT_RUN", "TEST_ASSERT_LOG"
	if run := os.Getenv(runEnv); run != "" {
		logger.CreateLogger(false, []io.Writer{io.Discard, io.Discard})
		globals.LogFilePath = os.Getenv(logEnv)
		AssertErrNil(context.Background(), errs[run], "Failed handling the token")
		return
	}

	for run, want := range map[string]struct {
		code   int
		report bool
	}{
		"cancelled": {code: 130, report: false},
		"failed":    {code: 1, report: true},
	} {
		t.Run(run, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestAssertErrNil_CancelIsNotAFailure$") //nolint:gosec // This test's own binary.
			cmd.Env = append(os.Environ(), runEnv+"="+run, logEnv+"="+filepath.Join(dir, "run.log"))
			output, err := cmd.CombinedOutput()

			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", output)
			assert.Equal(t, want.code, exitErr.ExitCode(), "%s", output)
			_, statErr := os.Stat(filepath.Join(dir, "run-failure-report.txt"))
			assert.Equal(t, want.report, statErr == nil, "%s", output)
		})
	}
}
