// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	coreV1 "k8s.io/api/core/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	crFake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testSealedSecret = `apiVersion: bitnami.com/v1alpha1
kind: SealedSecret
metadata:
  name: admin
spec:
  encryptedData: {}
`

func TestEnsureSealedSecretNamespaces(t *testing.T) {
	clusterDir := t.TempDir()
	for _, namespace := range []string{"home-assistant", "monitoring"} {
		folder := filepath.Join(clusterDir, "sealed-secrets", namespace)
		require.NoError(t, os.MkdirAll(folder, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(folder, "admin.yaml"), []byte(testSealedSecret), 0o600))
	}

	scheme := runtime.NewScheme()
	require.NoError(t, coreV1.AddToScheme(scheme))
	clusterClient := crFake.NewClientBuilder().WithScheme(scheme).Build()

	require.NoError(t, EnsureSealedSecretNamespaces(t.Context(),
		clusterDir, clusterClient, []string{"monitoring", "sealed-secrets"}))

	var namespace coreV1.Namespace
	require.NoError(t, clusterClient.Get(t.Context(), types.NamespacedName{Name: "home-assistant"}, &namespace))
	err := clusterClient.Get(t.Context(), types.NamespacedName{Name: "monitoring"}, &namespace)
	require.True(t, k8sAPIErrors.IsNotFound(err), "already created namespace must not be created again")
}
