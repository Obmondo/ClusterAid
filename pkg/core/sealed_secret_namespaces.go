// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sYAML "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// sealedSecretNamespaces returns the namespaces the SealedSecrets under dir go to, sorted. The
// secrets app applies them all at once, before the apps that make those namespaces, so a missing
// one stops its sync: "namespaces ... not found".
func sealedSecretNamespaces(dir string) ([]string, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	var namespaces []string
	err = fs.WalkDir(root.FS(), ".", func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || (!strings.HasSuffix(file, ".yaml") && !strings.HasSuffix(file, ".yml")) {
			return nil
		}
		content, err := root.ReadFile(file)
		if err != nil {
			return err
		}
		decoder := k8sYAML.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
		for {
			object := unstructured.Unstructured{}
			err := decoder.Decode(&object.Object)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("reading %s: %w", file, err)
			}
			if object.GetKind() != "SealedSecret" {
				continue
			}
			namespace := object.GetNamespace()
			if namespace == "" {
				namespace, _, _ = unstructured.NestedString(object.Object, "spec", "template", "metadata", "namespace")
			}
			if namespace != "" && !slices.Contains(namespaces, namespace) {
				namespaces = append(namespaces, namespace)
			}
		}
	})
	slices.Sort(namespaces)
	return namespaces, err
}

// createSealedSecretNamespaces makes the namespaces the SealedSecrets in the cluster's folder go to,
// so the secrets app can sync before the apps that would make them.
func createSealedSecretNamespaces(ctx context.Context, clusterDir string, clusterClient client.Client) error {
	namespaces, err := sealedSecretNamespaces(filepath.Join(clusterDir, "sealed-secrets"))
	if err != nil {
		return fmt.Errorf("reading the SealedSecrets: %w", err)
	}
	for _, namespace := range namespaces {
		if err := kubernetes.CreateNamespace(ctx, namespace, clusterClient); err != nil {
			return err
		}
	}
	return nil
}
