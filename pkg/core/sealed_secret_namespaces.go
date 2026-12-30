// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// sealedSecretNamespaces returns the namespaces the SealedSecrets under dir go to, sorted. The
// secrets app applies them all at once, before the apps that make those namespaces, so a missing
// one stops its sync: "namespaces ... not found". A file it can't read leaves out only that file's
// namespaces, and err names it.
func sealedSecretNamespaces(dir string) (namespaces []string, err error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	secrets, err := kubernetes.ReadSealedSecrets(dir)
	for _, secret := range secrets {
		if !slices.Contains(namespaces, secret.Namespace) {
			namespaces = append(namespaces, secret.Namespace)
		}
	}
	slices.Sort(namespaces)
	return namespaces, err
}

// createSealedSecretNamespaces makes the namespaces the SealedSecrets in the cluster's folder go to,
// so the secrets app can sync before the apps that would make them. A file it can't read doesn't
// stop the run: the operator is told, as the secrets app may not sync it either.
func createSealedSecretNamespaces(ctx context.Context, clusterDir string, clusterClient client.Client) error {
	namespaces, err := sealedSecretNamespaces(filepath.Join(clusterDir, "sealed-secrets"))
	if err != nil {
		slog.WarnContext(ctx, "Couldn't read the SealedSecrets to make their namespaces", logger.Error(err))
		bar := progress.FromCtx(ctx)
		bar.Pause()
		fmt.Fprintln(os.Stderr, ui.Warning("  ⚠ Couldn't read all of sealed-secrets/: "+err.Error()+
			". The secrets app may not sync until that's fixed."))
		bar.Resume()
	}
	for _, namespace := range namespaces {
		if err := kubernetes.CreateNamespace(ctx, namespace, clusterClient); err != nil {
			return err
		}
	}
	return nil
}
