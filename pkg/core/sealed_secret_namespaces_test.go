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
	// Two in one file, one with its namespace only in the template.
	writeFileIn(t, filepath.Join(dir, "shop", "both.yml"), `
apiVersion: bitnami.com/v1alpha1
kind: SealedSecret
metadata: {name: a, namespace: shop}
---
apiVersion: bitnami.com/v1alpha1
kind: SealedSecret
metadata: {name: b}
spec:
  template:
    metadata: {namespace: orders}
`)
	writeFileIn(t, filepath.Join(dir, "other", "configmap.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c, namespace: not-a-secret}\n")
	writeFileIn(t, filepath.Join(dir, "README.md"), "not yaml: [")
	// Neither stops it: a broken file, and YAML that isn't an object. A broken file's SealedSecrets
	// before the break don't count, as nothing of it may apply.
	writeFileIn(t, filepath.Join(dir, "broken", "half.yaml"),
		"apiVersion: bitnami.com/v1alpha1\nkind: SealedSecret\nmetadata: {name: d, namespace: broken}\n---\nnot yaml: [\n")
	writeFileIn(t, filepath.Join(dir, "list.yaml"), "- a\n- b\n")

	namespaces, unreadable, err := sealedSecretNamespaces(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"orders", "shop", "whoami"}, namespaces)
	require.Len(t, unreadable, 2)
	assert.Contains(t, unreadable[0], filepath.Join("broken", "half.yaml"))
	assert.Contains(t, unreadable[1], "list.yaml")

	missing, unreadable, err := sealedSecretNamespaces(filepath.Join(dir, "none"))
	require.NoError(t, err)
	assert.Empty(t, missing)
	assert.Empty(t, unreadable)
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
	// A file it can't read is skipped, with a warning.
	writeFileIn(t, filepath.Join(clusterDir, "sealed-secrets", "broken.yaml"), "kind: [\n")
	require.NoError(t, createSealedSecretNamespaces(context.Background(), clusterDir, cl))
	// Twice is fine: a rerun finds them there.
	require.NoError(t, createSealedSecretNamespaces(context.Background(), clusterDir, cl))
}
