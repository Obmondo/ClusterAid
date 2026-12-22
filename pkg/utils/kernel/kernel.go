// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package kernel checks that a machine can run Kubernetes on the kernel it booted.
package kernel

import (
	"context"
	"errors"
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

// CheckLocal runs StaleCheck on this machine.
func CheckLocal(ctx context.Context) error {
	output, err := exec.CommandContext(ctx, "sh", "-c", StaleCheck).Output()
	if err != nil {
		return fmt.Errorf("checking the running kernel: %w", err)
	}
	if running := strings.TrimSpace(string(output)); running != "" {
		return errors.New("this machine " + StaleProblem(running))
	}
	return nil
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
