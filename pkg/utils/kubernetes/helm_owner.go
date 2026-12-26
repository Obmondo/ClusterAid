// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"helm.sh/helm/v3/pkg/release"
)

// The labels on each Helm release clusteraid installs or upgrades, naming the run doing it : a
// release left pending can then be told apart from one another run is still working on.
const (
	helmRunHostLabel = "clusteraid.obmondo.com/host"
	helmRunPIDLabel  = "clusteraid.obmondo.com/pid"
)

// helmTimeout is how long clusteraid gives a Helm install or upgrade.
const helmTimeout = 10 * time.Minute

// Tests replace these.
var (
	hostnameFn     = os.Hostname
	processAliveFn = processAlive
	helmNowFn      = time.Now
)

// helmRunLabels are this run's labels for the releases it installs or upgrades.
func helmRunLabels() map[string]string {
	host, _ := hostnameFn()
	return map[string]string{
		helmRunHostLabel: labelValue(host),
		helmRunPIDLabel:  strconv.Itoa(os.Getpid()),
	}
}

// takeOverPending decides whether a release left pending-install, pending-upgrade or
// pending-rollback can be taken over, or why not.
//   - The clusteraid run that started it was on this machine : only once it has stopped, as after
//     Ctrl+C. While it runs, never, however long : Helm's timeout counts each hook and the wait
//     apart, so an install can take longer.
//   - Another machine's run, or a hand-run helm, whose process can't be checked : once it started
//     longer ago than Helm's timeout.
func takeOverPending(rel *release.Release) error {
	host, _ := hostnameFn()
	pid, err := strconv.Atoi(rel.Labels[helmRunPIDLabel])
	if err == nil && rel.Labels[helmRunHostLabel] == labelValue(host) {
		if !processAliveFn(pid) {
			return nil
		}
		return fmt.Errorf("helm release %q is %s, and clusteraid (process %d on this machine) is still working on it : "+
			"let it finish, or stop it, then run this again", rel.Name, rel.Info.Status, pid)
	}

	// Helm stores it in UTC : shown in the user's time.
	started := rel.Info.LastDeployed.Time.Local()
	if helmNowFn().Sub(started) >= helmTimeout {
		return nil
	}

	who := "another run, or helm by hand,"
	if err == nil {
		who = "clusteraid (process " + strconv.Itoa(pid) + " on " + rel.Labels[helmRunHostLabel] + ")"
	}
	return fmt.Errorf("helm release %q is %s since %s, and %s may still be working on it : "+
		"run this again after %s, once Helm's timeout has passed",
		rel.Name, rel.Info.Status, started.Format(time.TimeOnly), who,
		started.Add(helmTimeout).Format(time.TimeOnly))
}

// processAlive reports whether a process with pid runs on this machine. EPERM means it does, as
// another user's.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// labelValue makes s a valid Kubernetes label value : at most 63 characters, letters, digits, '-',
// '_' and '.', starting and ending with a letter or digit.
func labelValue(s string) string {
	value := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '-'
	}, s)
	if len(value) > 63 {
		value = value[:63]
	}
	return strings.Trim(value, "-_.")
}
