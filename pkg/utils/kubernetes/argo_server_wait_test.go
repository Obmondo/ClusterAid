// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

func TestWaitForArgoCDServer(t *testing.T) {
	orig := argoCDServerPollInterval
	argoCDServerPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { argoCDServerPollInterval = orig })

	scheme := runtime.NewScheme()
	require.NoError(t, coreV1.AddToScheme(scheme))
	pod := func(phase coreV1.PodPhase, ready coreV1.ConditionStatus) *coreV1.Pod {
		return &coreV1.Pod{
			ObjectMeta: metaV1.ObjectMeta{
				Namespace: constants.NamespaceArgoCD, Name: "argocd-server-abc",
				Labels: map[string]string{"app.kubernetes.io/name": "argocd-server"},
			},
			Status: coreV1.PodStatus{Phase: phase, Conditions: []coreV1.PodCondition{{Type: coreV1.PodReady, Status: ready}}},
		}
	}

	up := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod(coreV1.PodRunning, coreV1.ConditionTrue)).Build()
	require.NoError(t, WaitForArgoCDServer(context.Background(), up, time.Second))

	// Right after its node restarted: the Pod is there, but not Ready yet.
	starting := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod(coreV1.PodRunning, coreV1.ConditionFalse)).Build()
	require.Error(t, WaitForArgoCDServer(context.Background(), starting, 50*time.Millisecond))

	// The old pod, left Completed by the node's restart, can't take the port-forward.
	completed := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod(coreV1.PodSucceeded, coreV1.ConditionTrue)).Build()
	require.Error(t, WaitForArgoCDServer(context.Background(), completed, 50*time.Millisecond))

	missing := fake.NewClientBuilder().WithScheme(scheme).Build()
	require.Error(t, WaitForArgoCDServer(context.Background(), missing, 50*time.Millisecond))
}

// BYOH's argocd-server can wait for its node's host to be reinstalled.
func TestArgoCDServerTimeout(t *testing.T) {
	orig := globals.CloudProviderName
	t.Cleanup(func() { globals.CloudProviderName = orig })

	globals.CloudProviderName = constants.CloudProviderHetzner
	require.Equal(t, argoCDServerReconnectTimeout, argoCDServerTimeout())
	globals.CloudProviderName = constants.CloudProviderBYOH
	require.Equal(t, byohArgoCDServerReconnectTimeout, argoCDServerTimeout())
}
