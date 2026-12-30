// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crFake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// writeFileIn writes a file, and the folders it's in.
func writeFileIn(t *testing.T, file, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
	writeFile(t, file, content)
}

func TestSealedSecretNamespaces(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFileIn(t, filepath.Join(dir, "whoami", "whoami-pgsql-backup-creds.yaml"), `
apiVersion: bitnami.com/v1alpha1
kind: SealedSecret
metadata:
  name: whoami-pgsql-backup-creds
  namespace: whoami
spec:
  encryptedData: {ACCESS_KEY_ID: abc}
`)
	// Two in one file, one with no namespace: kubeaid-config keeps them in a folder per namespace.
	writeFileIn(t, filepath.Join(dir, "shop", "both.yml"), `
apiVersion: bitnami.com/v1alpha1
kind: SealedSecret
metadata: {name: a, namespace: orders}
---
apiVersion: bitnami.com/v1alpha1
kind: SealedSecret
metadata: {name: b}
`)
	writeFileIn(t, filepath.Join(dir, "other", "configmap.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c, namespace: not-a-secret}\n")
	writeFileIn(t, filepath.Join(dir, "README.md"), "not yaml: [")
	writeFileIn(t, filepath.Join(dir, "list.yaml"), "- a\n- b\n")

	namespaces, err := sealedSecretNamespaces(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"orders", "shop", "whoami"}, namespaces)

	missing, err := sealedSecretNamespaces(filepath.Join(dir, "none"))
	require.NoError(t, err)
	assert.Empty(t, missing)

	writeFileIn(t, filepath.Join(dir, "broken", "half.yaml"),
		"apiVersion: bitnami.com/v1alpha1\nkind: SealedSecret\nmetadata: {name: d, namespace: broken}\n---\nnot yaml: [\n")
	namespaces, err = sealedSecretNamespaces(dir)
	require.ErrorContains(t, err, filepath.Join("broken", "half.yaml"))
	assert.Equal(t, []string{"orders", "shop", "whoami"}, namespaces, "the other files' namespaces are still made")
}

func TestCreateSealedSecretNamespaces(t *testing.T) {
	t.Parallel()
	clusterDir := t.TempDir()
	writeFileIn(t, filepath.Join(clusterDir, "sealed-secrets", "whoami", "creds.yaml"),
		"apiVersion: bitnami.com/v1alpha1\nkind: SealedSecret\nmetadata: {name: creds, namespace: whoami}\n")

	scheme := runtime.NewScheme()
	require.NoError(t, coreV1.AddToScheme(scheme))
	existing := &coreV1.Namespace{ObjectMeta: metaV1.ObjectMeta{Name: "sealed-secrets"}}
	cl := crFake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()

	require.NoError(t, createSealedSecretNamespaces(context.Background(), clusterDir, cl))
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: "whoami"}, &coreV1.Namespace{}))
	// A file it can't read doesn't stop the run: there's a warning.
	writeFileIn(t, filepath.Join(clusterDir, "sealed-secrets", "broken.yaml"), "kind: SealedSecret\nmetadata: [\n")
	require.NoError(t, createSealedSecretNamespaces(context.Background(), clusterDir, cl))
	// Twice is fine: a rerun finds them there.
	require.NoError(t, createSealedSecretNamespaces(context.Background(), clusterDir, cl))
}
