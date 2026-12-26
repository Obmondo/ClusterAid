// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package k3d

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/globals"
	clusteraidAssert "github.com/Obmondo/clusteraid/pkg/utils/assert"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

// Keeping the cluster ends the run, but it isn't a failure, so there's no failure report.
// The run is a process of its own, since it exits.
func TestConfirmRecreate_NoIsNotAFailure(t *testing.T) {
	const runEnv, logEnv = "TEST_DECLINED_RUN", "TEST_DECLINED_LOG"
	if run := os.Getenv(runEnv); run != "" {
		logger.CreateLogger(false, []io.Writer{io.Discard, io.Discard})
		globals.LogFilePath = os.Getenv(logEnv)
		stdinIsTerminal = func() bool { return run == "answered no" }
		askToRecreate = func(string) (bool, error) { return false, nil }
		err := confirmRecreate(context.Background(), "test-cluster")
		clusteraidAssert.AssertErrNil(context.Background(), err, "Failed")
		return
	}

	for _, run := range []string{"answered no", "no terminal"} {
		t.Run(run, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestConfirmRecreate_NoIsNotAFailure$") //nolint:gosec // This test's own binary.
			cmd.Env = append(os.Environ(), runEnv+"="+run, logEnv+"="+filepath.Join(dir, "run.log"))
			output, err := cmd.CombinedOutput()

			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", output)
			assert.Equal(t, 1, exitErr.ExitCode(), "%s", output)
			assert.NoFileExists(t, filepath.Join(dir, "run-failure-report.txt"), "%s", output)
		})
	}
}
