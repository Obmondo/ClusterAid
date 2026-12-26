// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	coreV1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

var argoCDServerPollInterval = 10 * time.Second

// WaitForArgoCDServer waits until an argocd-server Pod is Ready, which is what the port-forward to it
// looks for. Creating an ArgoCD client while none is exits the process (the ArgoCD client library is
// fatal there), which happens while the nodes running ArgoCD are being replaced or restarted.
func WaitForArgoCDServer(ctx context.Context, clusterClient client.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pods := &coreV1.PodList{}
		err := clusterClient.List(ctx, pods, client.InNamespace(constants.NamespaceArgoCD),
			client.MatchingLabels{"app.kubernetes.io/name": "argocd-server"})
		if err == nil && slices.ContainsFunc(pods.Items, argoCDServerServes) {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("argocd-server not available after %s: %w", timeout, err)
			}
			return fmt.Errorf("argocd-server not available after %s", timeout)
		}
		slog.InfoContext(ctx, "Waiting for argocd-server to be available")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(argoCDServerPollInterval):
		}
	}
}

// argoCDServerServes reports whether pod can take the port-forward : Running and Ready. A pod left
// Completed by a node restart can't.
func argoCDServerServes(pod coreV1.Pod) bool {
	return pod.Status.Phase == coreV1.PodRunning && slices.ContainsFunc(pod.Status.Conditions,
		func(condition coreV1.PodCondition) bool {
			return condition.Type == coreV1.PodReady && condition.Status == coreV1.ConditionTrue
		})
}
