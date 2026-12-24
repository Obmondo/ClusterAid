// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

//go:build e2e_local

package local

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestLocalK3D creates a K3D cluster in this machine's Docker, bootstraps it again, and deletes it.
func TestLocalK3D(t *testing.T) {
	_, newer := k8sVersions(t, false)
	c := newCluster(t, "e2e-k3d", "k3d", newer)
	t.Cleanup(func() {
		_, _ = c.run(10*time.Minute, "cluster", "delete", "management", "--yes")
	})

	step(t, "bootstrap", func(t *testing.T) {
		c.mustRun(45*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
	})

	step(t, "bootstrap again converges", func(t *testing.T) {
		c.mustRun(30*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
	})

	step(t, "delete", func(t *testing.T) {
		c.mustRun(15*time.Minute, "cluster", "delete", "management", "--yes")
		clusters, err := exec.Command("k3d", "cluster", "list", "--no-headers").CombinedOutput()
		if err == nil {
			assert.NotContains(t, string(clusters), c.name, "the K3D cluster is gone")
		}
		assert.NoFileExists(t, c.kubeconfig())
		assert.False(t, strings.Contains(c.kubectlMaybe(), "Ready"), "nothing answers on the old kubeconfig")
	})
}

// kubectlMaybe runs kubectl get nodes, and returns its output even when it fails.
func (c *cluster) kubectlMaybe() string {
	output, _ := exec.Command("kubectl", "--kubeconfig", c.kubeconfig(), "--request-timeout", "10s",
		"get", "nodes").CombinedOutput()
	return string(output)
}
