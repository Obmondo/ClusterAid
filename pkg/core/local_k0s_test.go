// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// The terminal shows each phase k0sctl starts, the k0s download, and its warnings, not the
// commands it runs.
func TestParseK0sctlLogLine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		line, wantLevel, wantMessage string
		wantOK                       bool
	}{
		{"INFO ==> Running phase: Install k0s binaries on hosts", "INFO", "Install k0s binaries on hosts", true},
		{"INFO localhost: detected amd64 architecture", "", "", false},
		{"INFO downloading k0s v1.36.8+k0s.0 binary for linux-amd64", "INFO", "Downloading k0s v1.36.8+k0s.0 for linux-amd64, about 250 MB", true},
		{"WARN localhost: k0s will be upgraded", "WARN", "localhost: k0s will be upgraded", true},
		{"ERRO failed to connect", "ERRO", "failed to connect", true},
		{"DEBU localhost: running sudo k0s status", "", "", false},
		{"WARN localhost: k0s reported failure: exit status 127 (/bin/bash: line 1: /usr/local/bin/k0s: No such file or directory)", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range tests {
		level, message, ok := parseK0sctlLogLine(tc.line)
		assert.Equal(t, tc.wantOK, ok, tc.line)
		if ok {
			assert.Equal(t, tc.wantLevel, level, tc.line)
			assert.Equal(t, tc.wantMessage, message, tc.line)
		}
	}
}

func TestK0sctlLogFormatter(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		level log.Level
		want  string
	}{
		{log.InfoLevel, "INFO ==> Running phase: Configure k0s\n"},
		{log.WarnLevel, "WARN ==> Running phase: Configure k0s\n"},
		{log.ErrorLevel, "ERRO ==> Running phase: Configure k0s\n"},
	} {
		line, err := k0sctlLogFormatter{}.Format(&log.Entry{Level: tc.level, Message: "==> Running phase: Configure k0s"})
		require.NoError(t, err)
		assert.Equal(t, tc.want, string(line))
	}
}

// A Local k0s cluster has no k3d to look for: delete removes k0s, then offers its files.
func TestDeleteClusterRemovesLocalK0s(t *testing.T) {
	// Mutates package seams, globals and constants — sequential only.
	messages := setUpPivotTest(t)
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{Distribution: constants.LocalDistributionK0s}
	thisConfigsK0sIsInstalled(t)
	paths := useTempOutputs(t)
	origK0sctlConfig, origReset := constants.OutputPathLocalK0sctlConfig, resetLocalK0sFn
	t.Cleanup(func() { constants.OutputPathLocalK0sctlConfig, resetLocalK0sFn = origK0sctlConfig, origReset })
	constants.OutputPathLocalK0sctlConfig = filepath.Join(filepath.Dir(paths.host), "k0sctl.yaml")
	writeFile(t, paths.host, "apiVersion: v1\n")
	writeFile(t, constants.OutputPathLocalK0sctlConfig, testK0sctlConfig)

	resets := 0
	resetLocalK0sFn = func(context.Context) error { resets++; return nil }
	k3d := stubK3D(t, true, nil, nil, nil, nil)
	c, recorded := testConsent(false, true, true)

	assert.Empty(t, runStopping(t, messages, func() {
		deleteCluster(context.Background(), DeleteClusterArgs{ManagementClusterName: "", Yes: false}, c)
	}))

	assert.Equal(t, 1, resets)
	assert.Empty(t, k3d.deleted)
	require.Len(t, recorded.asked, 2, "the cluster, then its files")
	assert.Equal(t, "Delete acme?", recorded.asked[0].question)
	assert.NoFileExists(t, paths.host)
	assert.NoFileExists(t, constants.OutputPathLocalK0sctlConfig)
}

func TestDeleteClusterKeepsLocalK0sWhenTheOperatorSaysNo(t *testing.T) {
	// Mutates package seams, globals and constants — sequential only.
	messages := setUpPivotTest(t)
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{Distribution: constants.LocalDistributionK0s}
	thisConfigsK0sIsInstalled(t)
	origReset := resetLocalK0sFn
	t.Cleanup(func() { resetLocalK0sFn = origReset })
	resetLocalK0sFn = func(context.Context) error { t.Fatal("k0s was reset"); return nil }
	c, _ := testConsent(false, true, false)

	report := runStopping(t, messages, func() {
		deleteCluster(context.Background(), DeleteClusterArgs{ManagementClusterName: "", Yes: false}, c)
	})

	assert.Equal(t, "Didn't delete acme. Nothing was deleted.", report)
}

// A Local cluster is its own management cluster, as with K3D: 'delete management' deletes k0s,
// and touches no K3D cluster.
func TestDeleteManagementClusterDeletesLocalK0s(t *testing.T) {
	// Mutates package seams, globals and constants — sequential only.
	messages := setUpPivotTest(t)
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{Distribution: constants.LocalDistributionK0s}
	thisConfigsK0sIsInstalled(t)
	k3d := stubK3D(t, true, nil, nil, nil, nil)
	origReset := resetLocalK0sFn
	t.Cleanup(func() { resetLocalK0sFn = origReset })
	reset := false
	resetLocalK0sFn = func(context.Context) error { reset = true; return nil }
	c, _ := testConsent(false, true, false)

	report := runStopping(t, messages, func() {
		deleteManagementCluster(context.Background(), DeleteClusterArgs{ManagementClusterName: "", Yes: false}, c)
	})

	assert.Equal(t, "Didn't delete acme. Nothing was deleted.", report, "asks first, like 'delete main'")
	assert.False(t, reset)
	assert.Empty(t, k3d.deleted)
}

// thisConfigsK0sIsInstalled is k0s installed by this config, which wrote its k0sctl config.
func thisConfigsK0sIsInstalled(t *testing.T) {
	t.Helper()
	k0sIsInstalled(t, true)
	orig := constants.OutputPathLocalK0sctlConfig
	t.Cleanup(func() { constants.OutputPathLocalK0sctlConfig = orig })
	constants.OutputPathLocalK0sctlConfig = filepath.Join(t.TempDir(), "k0sctl.yaml")
	writeFile(t, constants.OutputPathLocalK0sctlConfig, testK0sctlConfig)
}

func k0sIsInstalled(t *testing.T, installed bool) {
	t.Helper()
	orig := k0sInstalledFn
	t.Cleanup(func() { k0sInstalledFn = orig })
	k0sInstalledFn = func() bool { return installed }
}

// Without k0s there's nothing to delete, and nothing to ask.
func TestDeleteClusterWithoutK0sDeletesNothing(t *testing.T) {
	// Mutates package seams, globals and constants — sequential only.
	messages := setUpPivotTest(t)
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{Distribution: constants.LocalDistributionK0s}
	k0sIsInstalled(t, false)
	origReset := resetLocalK0sFn
	t.Cleanup(func() { resetLocalK0sFn = origReset })
	resetLocalK0sFn = func(context.Context) error { t.Fatal("k0s was reset"); return nil }
	c, recorded := testConsent(true, true, true)

	report := runStopping(t, messages, func() {
		deleteCluster(context.Background(), DeleteClusterArgs{ManagementClusterName: "", Yes: true}, c)
	})

	assert.Equal(t, "k0s isn't installed on this machine, so there's no acme to delete. Nothing was deleted.", report)
	assert.Empty(t, recorded.asked)
}

// logrus is global: after k0sctl, the rest of the run logs as before.
func TestRunK0sctlRestoresLogrus(t *testing.T) {
	// Mutates globals — sequential only.
	origDebug := globals.IsDebugModeEnabled
	t.Cleanup(func() { globals.IsDebugModeEnabled = origDebug })
	globals.IsDebugModeEnabled = true
	formatter, level := log.StandardLogger().Formatter, log.GetLevel()

	require.NoError(t, runK0sctl(context.Background(), "apply", func(context.Context) error {
		assert.IsType(t, k0sctlLogFormatter{}, log.StandardLogger().Formatter)
		return nil
	}))

	assert.Equal(t, formatter, log.StandardLogger().Formatter)
	assert.Equal(t, level, log.GetLevel())
}

// A k0s this config didn't install, another config's cluster or one installed by hand, is left
// alone: installing, upgrading or deleting would take it over.
func TestCheckK0sIsOurs(t *testing.T) {
	// Mutates package seams, globals and constants — sequential only.
	origConfig, origK0sctlConfig := config.ParsedGeneralConfig, constants.OutputPathLocalK0sctlConfig
	t.Cleanup(func() {
		config.ParsedGeneralConfig, constants.OutputPathLocalK0sctlConfig = origConfig, origK0sctlConfig
	})
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Cluster.Name = "home"
	constants.OutputPathLocalK0sctlConfig = filepath.Join(t.TempDir(), "k0sctl.yaml")

	origIsInstalled := isInstalledK0sClusterFn
	t.Cleanup(func() { isInstalledK0sClusterFn = origIsInstalled })
	var same, known bool
	isInstalledK0sClusterFn = func(context.Context) (bool, bool, error) { return same, known, nil }
	ctx := context.Background()

	k0sIsInstalled(t, false)
	require.NoError(t, checkK0sIsOurs(ctx), "no k0s yet")

	k0sIsInstalled(t, true)
	require.ErrorContains(t, checkK0sIsOurs(ctx), "k0s on this machine wasn't installed by this config")

	writeFile(t, constants.OutputPathLocalK0sctlConfig, testK0sctlConfig)
	require.NoError(t, checkK0sIsOurs(ctx), "installed before its CA was kept")

	same, known = true, true
	require.NoError(t, checkK0sIsOurs(ctx), "this config installed it")

	// This config's cluster was reset, and another config installed k0s: its k0sctl config is left.
	same = false
	require.ErrorContains(t, checkK0sIsOurs(ctx), "isn't the cluster this config installed")
}

// 'k0s reset' leaves the binary : k0s counts as installed only with its service.
func TestK0sServiceInstalled(t *testing.T) {
	// Mutates package vars — sequential only.
	orig := k0sServicePaths
	t.Cleanup(func() { k0sServicePaths = orig })
	dir := t.TempDir()
	openRC := filepath.Join(dir, "init.d-k0scontroller")
	k0sServicePaths = []string{filepath.Join(dir, "k0scontroller.service"), openRC}

	assert.False(t, k0sServiceInstalled())
	writeFile(t, openRC, "#!/sbin/openrc-run\n")
	assert.True(t, k0sServiceInstalled())
}

// The one minor version at a time check uses the binary's version when the cluster doesn't
// answer, and nothing before k0s is installed, also when a K3D cluster answers.
func TestRunningK0sVersion(t *testing.T) {
	// Mutates package seams — sequential only.
	origLive, origInstalled := liveLocalK0sVersionFn, installedK0sVersionFn
	t.Cleanup(func() { liveLocalK0sVersionFn, installedK0sVersionFn = origLive, origInstalled })
	live := ""
	liveLocalK0sVersionFn = func(context.Context) (string, bool) { return live, live != "" }
	installedK0sVersionFn = func(context.Context) string { return "v1.34.3+k0s.0" }
	ctx := context.Background()

	k0sIsInstalled(t, false)
	live = "v1.37.1+k3s1"
	current, _ := runningK0sVersion(ctx)
	assert.Empty(t, current, "not installed")

	k0sIsInstalled(t, true)
	live = "v1.34.3+k0s"
	current, isLive := runningK0sVersion(ctx)
	assert.Equal(t, "v1.34.3+k0s", current)
	assert.True(t, isLive)

	live = ""
	current, isLive = runningK0sVersion(ctx)
	assert.Equal(t, "v1.34.3+k0s.0", current, "the cluster doesn't answer")
	assert.False(t, isLive)
	require.ErrorContains(t, validateK8sVersionHop(current, "v1.36.3+k0s.0"), "skip")
}

// After a switch from K3D, the kubeconfig is K3D's until k0sctl writes k0s's : it isn't used.
func TestLocalK0sClientRefusesAnotherCluster(t *testing.T) {
	// Mutates constants — sequential only.
	orig := constants.OutputPathManagementClusterHostKubeconfig
	t.Cleanup(func() { constants.OutputPathManagementClusterHostKubeconfig = orig })
	constants.OutputPathManagementClusterHostKubeconfig = filepath.Join(t.TempDir(), "host.yaml")
	writeFile(t, constants.OutputPathManagementClusterHostKubeconfig, `apiVersion: v1
kind: Config
clusters:
  - name: k3d-management
    cluster:
      server: https://127.0.0.1:41027
`)
	_, err := localK0sClient(context.Background())
	require.ErrorContains(t, err, "not k0s on this machine")
}

// testK0sctlConfig is the k0sctl config a bootstrap of this config wrote.
const testK0sctlConfig = `apiVersion: k0sctl.k0sproject.io/v1beta1
kind: Cluster
metadata:
  name: home
spec:
  hosts:
    - localhost: true
      role: controller+worker
  k0s:
    version: v1.36.8+k0s.0
`

// k0sctl installs k0s in /opt/bin on Flatcar: clusteraid finds its install there too, and reads its
// version from the binary.
func TestInstalledK0sBinaryAndVersion(t *testing.T) {
	// Mutates package vars — sequential only.
	orig := k0sBinaryPaths
	t.Cleanup(func() { k0sBinaryPaths = orig })
	dir := t.TempDir()
	flatcar := filepath.Join(dir, "opt-bin-k0s")
	k0sBinaryPaths = []string{filepath.Join(dir, "usr-local-bin-k0s"), flatcar}

	assert.Empty(t, installedK0sBinary())
	assert.Empty(t, installedK0sVersion(context.Background()))

	//nolint:gosec // a fake k0s binary must be executable
	require.NoError(t, os.WriteFile(flatcar, []byte("#!/bin/sh\necho v1.36.8+k0s.1\n"), 0o700))
	assert.Equal(t, flatcar, installedK0sBinary())
	assert.Equal(t, "v1.36.8+k0s.1", installedK0sVersion(context.Background()))
}

const (
	runningKernel    = "6.18.40"
	noOtherReadyNode = "no other Ready node"
)

// A kernel update without a reboot stops a new install, whose node would never get Ready. A node
// that runs already keeps its loaded modules, so a rerun goes on.
func TestCheckLocalKernel(t *testing.T) {
	origStale, origReady, origVersion := staleLocalKernelFn, localNodeReadyFn, installedK0sVersionFn
	t.Cleanup(func() {
		staleLocalKernelFn, localNodeReadyFn, installedK0sVersionFn = origStale, origReady, origVersion
	})
	const installedVersion = "v1.36.8+k0s.0"

	const gone = "this machine runs kernel " + runningKernel + ", but its modules are gone"
	tests := []struct {
		name      string
		running   string
		installed bool
		ready     bool
		target    string
		wantErr   string
	}{
		{name: "modules there", target: installedVersion},
		{name: "new install, modules gone", running: runningKernel, target: installedVersion, wantErr: gone},
		// The first run failed on the stale kernel: a rerun would fail the same way.
		{name: "k0s installed, node never Ready", running: runningKernel, installed: true, target: installedVersion, wantErr: gone},
		{name: "k0s runs, node Ready", running: runningKernel, installed: true, ready: true, target: installedVersion},
		{name: "upgrade of the only node", running: runningKernel, installed: true, ready: true, target: "v1.37.2+k0s.0", wantErr: noOtherReadyNode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k0sIsInstalled(t, tt.installed)
			staleLocalKernelFn = func(context.Context) (string, error) { return tt.running, nil }
			localNodeReadyFn = func(context.Context) bool { return tt.ready }
			installedK0sVersionFn = func(context.Context) string { return installedVersion }

			err := checkLocalKernel(t.Context(), tt.target)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
