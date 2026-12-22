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

// StaleWarning is the warning for a machine whose Kubernetes node is Ready, where StaleCheck printed
// running. Its node goes on with the modules it has loaded, so it isn't stopped.
func StaleWarning(running string) string {
	return fmt.Sprintf("runs kernel %s, but its modules are gone from /lib/modules, most likely a kernel update "+
		"replaced them. Its node keeps the modules it has loaded, but can't load another : reboot it when you can", running)
}

// StaleUpgradeProblem is the error for an upgrade where no Ready node runs a kernel with its modules,
// as on a single node: the upgrade restarts the network, which may need a module the node hasn't
// loaded, and the cluster would go down until a reboot.
func StaleUpgradeProblem(running string) string {
	return fmt.Sprintf("runs kernel %s, but its modules are gone from /lib/modules, and no other Ready node "+
		"has a kernel with its modules. An upgrade restarts the network, which may need a module it can't load, "+
		"and the cluster would go down : reboot, then run this again", running)
}

// KubeletConf is there once the host joined a cluster as a node.
const KubeletConf = "/etc/kubernetes/kubelet.conf"

// NodeReadyFunc defines the shell function node_ready, which succeeds when this host's Kubernetes
// node is Ready. It asks the API server in KubeletConf with the kubelet's own credentials, which
// may read the kubelet's own Node, named in its certificate as system:node:<name>. It fails without
// KubeletConf, curl or an answer, so a node it can't see counts as not Ready. It needs root, to
// read the kubelet's key.
const NodeReadyFunc = `node_ready() {
  conf=` + KubeletConf + `
  [ -r "${conf}" ] && command -v curl >/dev/null 2>&1 || return 1
  field() { sed -n "s/^ *$1: *//p" "${conf}" | head -n 1; }
  cert=$(field client-certificate)
  name=$(openssl x509 -noout -subject -in "${cert}" 2>/dev/null | sed -n 's/.*system:node:\([^ ,/]*\).*/\1/p')
  [ -n "${name}" ] || name=$(hostname | tr '[:upper:]' '[:lower:]')
  ca=$(field certificate-authority)
  ca_file=""
  if [ -z "${ca}" ]; then
    ca_file=$(mktemp)
    field certificate-authority-data | base64 -d >"${ca_file}"
    ca=${ca_file}
  fi
  node=$(curl -s -m 10 --cacert "${ca}" --cert "${cert}" --key "$(field client-key)" "$(field server)/api/v1/nodes/${name}")
  [ -z "${ca_file}" ] || rm -f "${ca_file}"
  printf '%s' "${node}" | tr -d ' \n' | grep -q '"type":"Ready","status":"True"'
}`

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
