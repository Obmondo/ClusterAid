// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"fmt"

	argoCDV1Aplha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// ListArgoCDApplications lists ArgoCD Applications in every namespace, read
// through the unstructured client so it needs no port-forward to ArgoCD's API
// server. It returns none, without an error, when ArgoCD isn't installed.
func ListArgoCDApplications(ctx context.Context, kubeClient client.Client) ([]unstructured.Unstructured, error) {
	return listUnstructured(ctx, kubeClient, argoCDV1Aplha1.ApplicationSchemaGroupVersionKind)
}

// ArgoCDAppSyncsAutomatically reports whether ArgoCD syncs the named App on its own.
func ArgoCDAppSyncsAutomatically(ctx context.Context, kubeClient client.Client, name string) (bool, error) {
	object, err := getArgoCDApplication(ctx, kubeClient, name)
	if err != nil {
		return false, err
	}

	app := &argoCDV1Aplha1.Application{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, app); err != nil {
		return false, fmt.Errorf("parsing ArgoCD App %s: %w", name, err)
	}
	return app.Spec.SyncPolicy != nil && app.Spec.SyncPolicy.IsAutomatedSyncEnabled(), nil
}

// ArgoCDAppHasAnnotation reports whether the named App has the annotation, whatever its value.
func ArgoCDAppHasAnnotation(ctx context.Context, kubeClient client.Client, name, annotation string) (bool, error) {
	app, err := getArgoCDApplication(ctx, kubeClient, name)
	if err != nil {
		return false, err
	}
	_, found := app.GetAnnotations()[annotation]
	return found, nil
}

func getArgoCDApplication(ctx context.Context, kubeClient client.Client, name string) (*unstructured.Unstructured, error) {
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(argoCDV1Aplha1.ApplicationSchemaGroupVersionKind)
	key := types.NamespacedName{Namespace: constants.NamespaceArgoCD, Name: name}
	if err := kubeClient.Get(ctx, key, app); err != nil {
		return nil, fmt.Errorf("reading ArgoCD App %s: %w", name, err)
	}
	return app, nil
}
