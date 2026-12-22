// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaleCheck(t *testing.T) {
	modules := t.TempDir()
	uname, err := exec.Command("uname", "-r").Output()
	require.NoError(t, err)
	running := strings.TrimSpace(string(uname))

	check := func() string {
		output, err := exec.Command("sh", "-c", strings.ReplaceAll(StaleCheck, "/lib/modules", modules)).Output() //nolint:gosec // the check, on a temp dir
		require.NoError(t, err)
		return strings.TrimSpace(string(output))
	}
	addModules := func(kernel string) {
		require.NoError(t, os.MkdirAll(filepath.Join(modules, kernel), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(modules, kernel, "modules.dep"), nil, 0o600))
	}

	// No modules at all, as on NixOS or a kernel with everything built in : nothing to check.
	assert.Empty(t, check())

	// Only the new kernel's modules are left, as after the update klavs' Orange Pi got.
	addModules("9.9.9-new")
	assert.Equal(t, running, check())

	addModules(running)
	assert.Empty(t, check())
}

func TestPendingUpdates(t *testing.T) {
	orig := rebootRequiredPkgs
	t.Cleanup(func() { rebootRequiredPkgs = orig })
	rebootRequiredPkgs = filepath.Join(t.TempDir(), "reboot-required.pkgs")

	assert.Empty(t, PendingUpdates())

	// Only kernel packages count : a libc update waiting for a reboot doesn't affect Kubernetes.
	require.NoError(t, os.WriteFile(rebootRequiredPkgs, []byte("libc6\nlinux-image-6.18.50-current-rockchip64\nlinux-base\n"), 0o600))
	assert.Equal(t, []string{"linux-image-6.18.50-current-rockchip64"}, PendingUpdates())
}
