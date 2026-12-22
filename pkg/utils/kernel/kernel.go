// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package kernel checks that a machine can run Kubernetes on the kernel it booted.
package kernel

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// StaleCheck is a shell command that prints the running kernel when its modules are gone from
// /lib/modules while another kernel's are there, as after a kernel update without a reboot. The
// CNI then can't load the network modules it needs. It prints nothing on a healthy machine, and
// on one without modules at all, like NixOS or a kernel with everything built in.
const StaleCheck = `ls /lib/modules/*/modules.dep >/dev/null 2>&1 && ` +
	`[ ! -e "/lib/modules/$(uname -r)/modules.dep" ] && uname -r || true`

// StaleProblem is the error for a machine where StaleCheck printed running, the kernel it runs.
func StaleProblem(running string) string {
	return fmt.Sprintf("runs kernel %s, but its modules are gone from /lib/modules, most likely a kernel update "+
		"replaced them, and the CNI can't load the network modules it needs : reboot, then run this again", running)
}

// StaleWarning is the warning for a machine that runs a Kubernetes node already, where StaleCheck
// printed running. Its node goes on with the modules it has loaded, so it isn't stopped.
func StaleWarning(running string) string {
	return fmt.Sprintf("runs kernel %s, but its modules are gone from /lib/modules, most likely a kernel update "+
		"replaced them. Its node keeps the modules it has loaded, but can't load another : reboot it when you can", running)
}

// StaleLocal runs StaleCheck on this machine. It returns the running kernel when its modules are
// gone, and "" when they're there.
func StaleLocal(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, "sh", "-c", StaleCheck).Output()
	if err != nil {
		return "", fmt.Errorf("checking the running kernel: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// rebootRequiredPkgs is where Debian and Ubuntu list the updates waiting for a reboot. Tests replace it.
var rebootRequiredPkgs = "/run/reboot-required.pkgs"

// PendingUpdates returns the kernel packages waiting for a reboot on this machine.
func PendingUpdates() (pending []string) {
	pkgs, _ := os.ReadFile(rebootRequiredPkgs)
	for pkg := range strings.FieldsSeq(string(pkgs)) {
		if strings.HasPrefix(pkg, "linux-image") {
			pending = append(pending, pkg)
		}
	}
	return pending
}
