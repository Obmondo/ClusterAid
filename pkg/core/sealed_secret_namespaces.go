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
	"log/slog"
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
// one stops its sync: "namespaces ... not found". A file that can't be read as Kubernetes objects is
// skipped, and returned in unreadable with why: making namespaces mustn't stop on it.
func sealedSecretNamespaces(dir string) (namespaces, unreadable []string, err error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()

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
		found, err := fileSealedSecretNamespaces(content)
		if err != nil {
			unreadable = append(unreadable, file+": "+err.Error())
			return nil
		}
		for _, namespace := range found {
			if !slices.Contains(namespaces, namespace) {
				namespaces = append(namespaces, namespace)
			}
		}
		return nil
	})
	slices.Sort(namespaces)
	return namespaces, unreadable, err
}

// fileSealedSecretNamespaces returns the namespaces of the SealedSecrets in one YAML file.
func fileSealedSecretNamespaces(content []byte) ([]string, error) {
	var found []string
	decoder := k8sYAML.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
	for {
		object := unstructured.Unstructured{}
		err := decoder.Decode(&object.Object)
		if errors.Is(err, io.EOF) {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
		if object.GetKind() != "SealedSecret" {
			continue
		}
		namespace := object.GetNamespace()
		if namespace == "" {
			namespace, _, _ = unstructured.NestedString(object.Object, "spec", "template", "metadata", "namespace")
		}
		if namespace != "" {
			found = append(found, namespace)
		}
	}
}

// createSealedSecretNamespaces makes the namespaces the SealedSecrets in the cluster's folder go to,
// so the secrets app can sync before the apps that would make them.
func createSealedSecretNamespaces(ctx context.Context, clusterDir string, clusterClient client.Client) error {
	namespaces, unreadable, err := sealedSecretNamespaces(filepath.Join(clusterDir, "sealed-secrets"))
	if err != nil {
		return fmt.Errorf("reading the SealedSecrets: %w", err)
	}
	for _, file := range unreadable {
		slog.WarnContext(ctx, "Skipped a file in sealed-secrets/ that isn't Kubernetes YAML: the secrets app may not sync it either",
			slog.String("file", file))
	}
	for _, namespace := range namespaces {
		if err := kubernetes.CreateNamespace(ctx, namespace, clusterClient); err != nil {
			return err
		}
	}
	return nil
}
