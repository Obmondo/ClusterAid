// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/release"
	helmTime "helm.sh/helm/v3/pkg/time"
)

// A pending release is taken over when the run that started it has stopped, or Helm's timeout has
// passed. Never while a run may still be working on it.
func TestTakeOverPending(t *testing.T) {
	origHost, origAlive, origNow := hostnameFn, processAliveFn, helmNowFn
	t.Cleanup(func() { hostnameFn, processAliveFn, helmNowFn = origHost, origAlive, origNow })
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	hostnameFn = func() (string, error) { return "laptop", nil }
	helmNowFn = func() time.Time { return now }
	alive := map[int]bool{4242: true}
	processAliveFn = func(pid int) bool { return alive[pid] }

	pending := func(labels map[string]string, startedAgo time.Duration) *release.Release {
		return &release.Release{
			Name:   "sealed-secrets",
			Labels: labels,
			Info:   &release.Info{Status: release.StatusPendingInstall, LastDeployed: helmTime.Time{Time: now.Add(-startedAgo)}},
		}
	}
	ours := func(pid string) map[string]string {
		return map[string]string{helmRunHostLabel: "laptop", helmRunPIDLabel: pid}
	}

	require.NoError(t, takeOverPending(pending(ours("999"), time.Minute)), "our run here has stopped, as after Ctrl+C")
	require.NoError(t, takeOverPending(pending(nil, 11*time.Minute)), "Helm's timeout has passed")

	err := takeOverPending(pending(ours("4242"), time.Minute))
	require.Error(t, err, "that run is still going")
	assert.Contains(t, err.Error(), "clusteraid (process 4242 on this machine) is still working on it")
	require.Error(t, takeOverPending(pending(ours("4242"), time.Hour)),
		"still going, however long : Helm's timeout counts each hook and the wait apart")

	other := map[string]string{helmRunHostLabel: "ci-runner", helmRunPIDLabel: "999"}
	err = takeOverPending(pending(other, time.Minute))
	require.Error(t, err, "another machine's run : its process can't be checked")
	assert.Contains(t, err.Error(), "clusteraid (process 999 on ci-runner) may still be working on it")
	assert.Contains(t, err.Error(), "run this again after "+now.Add(9*time.Minute).Local().Format(time.TimeOnly))
	require.NoError(t, takeOverPending(pending(other, 11*time.Minute)), "past Helm's timeout")
	err = takeOverPending(pending(nil, time.Minute))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another run, or helm by hand,")
}

func TestHelmRunLabels(t *testing.T) {
	origHost := hostnameFn
	t.Cleanup(func() { hostnameFn = origHost })
	hostnameFn = func() (string, error) { return "My Laptop (work).local", nil }

	labels := helmRunLabels()
	assert.Equal(t, "My-Laptop--work-.local", labels[helmRunHostLabel])
	assert.NotEmpty(t, labels[helmRunPIDLabel])
	assert.Empty(t, labelValue("..."), "nothing valid left")
	assert.Len(t, labelValue(strings.Repeat("a", 100)), 63)
}
