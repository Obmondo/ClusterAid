// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

//go:build e2e_local

package local

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes/k0s"
)

// TestLocalK0s installs k0s on this machine, reinstalls it after a reset, upgrades it one minor
// version and deletes it. It also checks a kernel whose modules are gone stops an install.
func TestLocalK0s(t *testing.T) {
	older, newer := k8sVersions(t, true)
	c := newCluster(t, "e2e-k0s", "k0s", older)
	t.Cleanup(func() {
		// Leave the machine without k0s, whatever happened.
		_, _ = c.run(10*time.Minute, "cluster", "delete", "main", "--yes")
	})

	step(t, "kernel modules gone stops the install", func(t *testing.T) {
		running := strings.TrimSpace(sudo(t, "uname", "-r"))
		modules := "/lib/modules/" + running
		// The check needs another kernel's modules, as after a kernel update.
		sudo(t, "mkdir", "-p", "/lib/modules/0.0.0-e2e")
		sudo(t, "touch", "/lib/modules/0.0.0-e2e/modules.dep")
		sudo(t, "mv", modules, modules+".e2e")
		defer func() {
			sudo(t, "mv", modules+".e2e", modules)
			sudo(t, "rm", "-rf", "/lib/modules/0.0.0-e2e")
		}()

		t.Logf("expected failure: %s is hidden on purpose, so the bootstrap below must stop with \"its modules are gone\"", modules)
		output, err := c.run(5*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		require.Error(t, err)
		assert.Contains(t, output, "its modules are gone")
		_, statErr := os.Stat("/etc/systemd/system/k0scontroller.service")
		assert.True(t, os.IsNotExist(statErr), "k0s wasn't installed")
	})

	step(t, "bootstrap", func(t *testing.T) {
		c.mustRun(45*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
		requireK0sOutputs(t, c)
	})

	step(t, "bootstrap again converges", func(t *testing.T) {
		c.mustRun(30*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
	})

	step(t, "bootstrap after k0s reset installs again", func(t *testing.T) {
		caBefore, err := os.ReadFile(filepath.Join(c.dir, "k0s-ca.crt"))
		require.NoError(t, err)
		// What an operator runs by hand: it leaves the binary and this config's files. k0s refuses
		// to reset while it runs.
		sudo(t, "k0s", "stop")
		sudo(t, "k0s", "reset")

		c.mustRun(45*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
		caAfter, err := os.ReadFile(filepath.Join(c.dir, "k0s-ca.crt"))
		require.NoError(t, err)
		assert.NotEqual(t, string(caBefore), string(caAfter), "the new cluster's CA is kept")
	})

	step(t, "upgrade one minor version", func(t *testing.T) {
		c.setK8sVersion(newer)
		c.mustRun(45*time.Minute, "cluster", "upgrade", "--skip-pr-workflow")
		c.requireHealthy()
		versions := c.kubectl("get", "nodes", "-o", "jsonpath={.items[*].status.nodeInfo.kubeletVersion}")
		assert.True(t, strings.HasPrefix(versions, newer+"+k0s"), "kubelet %s runs %s", versions, newer)
	})

	step(t, "delete", func(t *testing.T) {
		c.mustRun(15*time.Minute, "cluster", "delete", "main", "--yes")
		for _, path := range []string{"/etc/systemd/system/k0scontroller.service", "/var/lib/k0s"} {
			_, err := os.Stat(path)
			assert.True(t, os.IsNotExist(err), "%s is gone", path)
		}
	})
}

// requireK0sOutputs checks the files a k0s install leaves: the k0sctl config, the CA it keeps, and
// a kubeconfig for k0s on this machine.
func requireK0sOutputs(t *testing.T, c *cluster) {
	t.Helper()
	for _, name := range []string{"k0sctl.yaml", "k0s-ca.crt"} {
		assert.FileExists(t, filepath.Join(c.dir, name))
	}
	server, err := exec.Command("kubectl", "--kubeconfig", c.kubeconfig(),
		"config", "view", "-o", "jsonpath={.clusters[0].cluster.server}").Output()
	require.NoError(t, err)
	assert.Equal(t, k0s.APIAddress, string(server))
}
