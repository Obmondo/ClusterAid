// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	argoCDV1Aplha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appsV1 "k8s.io/api/apps/v1"
	coreV1 "k8s.io/api/core/v1"
	storageV1 "k8s.io/api/storage/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

const defaultStorageClassAnnotation = "storageclass.kubernetes.io/is-default-class"

// Package-level vars, so tests don't wait.
var (
	readinessPollInterval = 5 * time.Second
	readinessTimeout      = 15 * time.Minute
	// appsReadTimeout bounds the wait for Argo CD to read every App. One it can't read, such as
	// from a repo that's away, mustn't stop a recovery.
	appsReadTimeout = 5 * time.Minute
)

// WaitForNetwork waits until every node is ready, and pods on them can reach each other and look up names.
func WaitForNetwork(ctx context.Context, clusterClient client.Client) error {
	return waitUntilReady(ctx, "the network", func(ctx context.Context) (string, error) {
		return networkMissing(ctx, clusterClient)
	})
}

// WaitForStorageClasses waits until each class exists, with its driver running on a node. An empty
// name is the cluster's default class.
func WaitForStorageClasses(ctx context.Context, clusterClient client.Client, names []string) error {
	return waitUntilReady(ctx, "the storage", func(ctx context.Context) (string, error) {
		return storageMissing(ctx, clusterClient, names)
	})
}

// waitUntilReady waits until missing returns "", and shows meanwhile what it returns. A failed read
// is tried again: a new cluster's API server can be away for a moment.
func waitUntilReady(ctx context.Context, what string, missing func(context.Context) (string, error)) error {
	clearNote := func() {}
	defer func() { clearNote() }()

	why := ""
	err := wait.PollUntilContextTimeout(ctx, readinessPollInterval, readinessTimeout, true, func(ctx context.Context) (bool, error) {
		now, err := missing(ctx)
		if err != nil && ctx.Err() != nil && why != "" {
			// The wait ran out during this read: say what it waited for, not that it ran out.
			return false, nil
		}
		if err != nil {
			now = err.Error()
		}
		if now != "" && now != why {
			why = now
			clearNote = progress.Note(ctx, "Waiting: "+why)
		}
		return now == "", nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("%s isn't ready after %s: %s", what, progress.FormatDuration(readinessTimeout), why)
	}
	return nil
}

func networkMissing(ctx context.Context, clusterClient client.Client) (string, error) {
	nodes := &coreV1.NodeList{}
	if err := clusterClient.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("listing the nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		return "the cluster has no nodes yet", nil
	}
	for i := range nodes.Items {
		if problems := nodeNetworkingProblems(&nodes.Items[i]); len(problems) > 0 {
			return "node " + problems[0], nil
		}
	}

	cilium := &appsV1.DaemonSet{}
	err := clusterClient.Get(ctx, client.ObjectKey{Namespace: constants.NamespaceCilium, Name: "cilium"}, cilium)
	if client.IgnoreNotFound(err) != nil {
		return "", fmt.Errorf("reading Cilium: %w", err)
	}
	// Another CNI has no such DaemonSet; the nodes' own word is enough then.
	if err == nil && (cilium.Status.DesiredNumberScheduled == 0 || cilium.Status.NumberReady < cilium.Status.DesiredNumberScheduled) {
		return fmt.Sprintf("Cilium runs on %d of %d nodes", cilium.Status.NumberReady, cilium.Status.DesiredNumberScheduled), nil
	}

	dns := &appsV1.DeploymentList{}
	if err := clusterClient.List(ctx, dns, client.InNamespace("kube-system"), client.MatchingLabels{"k8s-app": "kube-dns"}); err != nil {
		return "", fmt.Errorf("reading the cluster's DNS: %w", err)
	}
	if !slices.ContainsFunc(dns.Items, func(server appsV1.Deployment) bool { return server.Status.AvailableReplicas > 0 }) {
		return "the cluster's DNS doesn't run yet", nil
	}
	return "", nil
}

func storageMissing(ctx context.Context, clusterClient client.Client, names []string) (string, error) {
	classes := &storageV1.StorageClassList{}
	if err := clusterClient.List(ctx, classes); err != nil {
		return "", fmt.Errorf("listing the storage classes: %w", err)
	}

	for _, name := range names {
		index := slices.IndexFunc(classes.Items, func(class storageV1.StorageClass) bool {
			if name == "" {
				return class.Annotations[defaultStorageClassAnnotation] == "true"
			}
			return class.Name == name
		})
		if index < 0 && name == "" {
			return "the cluster has no default storage class" + classesThere(classes.Items), nil
		}
		if index < 0 {
			return "the cluster has no storage class " + name + classesThere(classes.Items), nil
		}
		if missing, err := driverMissing(ctx, clusterClient, classes.Items[index]); missing != "" || err != nil {
			return missing, err
		}
	}
	return "", nil
}

func classesThere(classes []storageV1.StorageClass) string {
	if len(classes) == 0 {
		return ""
	}
	names := make([]string, 0, len(classes))
	for _, class := range classes {
		names = append(names, class.Name)
	}
	return ", only " + strings.Join(names, ", ")
}

// driverMissing says when no node runs the class's CSI driver. A provisioner that isn't a CSI
// driver, such as OpenEBS's local volumes or k3s's local-path, has nothing to register on the
// nodes. Such a name often has a "/", which no CSIDriver can be called: the API server answers
// Invalid then, not NotFound.
func driverMissing(ctx context.Context, clusterClient client.Client, class storageV1.StorageClass) (string, error) {
	if len(validation.IsDNS1123Subdomain(class.Provisioner)) > 0 {
		return "", nil
	}
	err := clusterClient.Get(ctx, client.ObjectKey{Name: class.Provisioner}, &storageV1.CSIDriver{})
	if k8sAPIErrors.IsNotFound(err) || k8sAPIErrors.IsInvalid(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the storage driver %s: %w", class.Provisioner, err)
	}

	nodes := &storageV1.CSINodeList{}
	if err := clusterClient.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("listing the nodes' storage drivers: %w", err)
	}
	for _, node := range nodes.Items {
		if slices.ContainsFunc(node.Spec.Drivers, func(driver storageV1.CSINodeDriver) bool { return driver.Name == class.Provisioner }) {
			return "", nil
		}
	}
	return "no node runs the storage driver " + class.Provisioner + " of storage class " + class.Name, nil
}

// StorageApp is an Argo CD App that sets up storage.
type StorageApp struct {
	Name string
	// Ceph is set when the App makes a Ceph cluster.
	Ceph bool
}

// StorageApps lists the Apps that create a storage class or a CSI driver, whatever chart they use:
// a cluster can have several. Argo CD knows what an App creates before it's synced. The snapshot
// controller comes first, because it brings kinds the others use.
func StorageApps(ctx context.Context) ([]StorageApp, error) {
	return newGlobalArgoCDAppManager().storageApps(ctx)
}

func (m *ArgoCDAppManager) storageApps(ctx context.Context) ([]StorageApp, error) {
	apps, err := m.readApps(ctx)
	if err != nil {
		return nil, err
	}

	var storage []StorageApp
	for i := range apps {
		app, found := storageAppIn(&apps[i])
		if found && app.Name == constants.ArgoCDAppSnapshotController {
			storage = slices.Insert(storage, 0, app)
			continue
		}
		if found {
			storage = append(storage, app)
		}
	}
	return storage, nil
}

// AppsWithCRDs lists the Apps that set up the given kinds, in the order of the kinds.
func AppsWithCRDs(ctx context.Context, crds []string) ([]string, error) {
	return newGlobalArgoCDAppManager().appsWithCRDs(ctx, crds)
}

func (m *ArgoCDAppManager) appsWithCRDs(ctx context.Context, crds []string) ([]string, error) {
	apps, err := m.readApps(ctx)
	if err != nil {
		return nil, err
	}

	var found []string
	for _, crd := range crds {
		for i := range apps {
			setsUp := slices.ContainsFunc(apps[i].Status.Resources, func(resource argoCDV1Aplha1.ResourceStatus) bool {
				return resource.Kind == "CustomResourceDefinition" && resource.Name == crd
			})
			if setsUp && !slices.Contains(found, apps[i].Name) {
				found = append(found, apps[i].Name)
			}
		}
	}
	return found, nil
}

// readApps lists the Apps once ArgoCD knows what each creates, or can't tell.
func (m *ArgoCDAppManager) readApps(ctx context.Context) ([]argoCDV1Aplha1.Application, error) {
	var apps []argoCDV1Aplha1.Application
	var unread []string
	var listErr error
	err := wait.PollUntilContextTimeout(ctx, readinessPollInterval, appsReadTimeout, true, func(ctx context.Context) (bool, error) {
		var list *argoCDV1Aplha1.ApplicationList
		if list, listErr = m.client.List(ctx, &application.ApplicationQuery{}); listErr != nil {
			slog.WarnContext(ctx, "Couldn't list the ArgoCD Apps. Trying again", logger.Error(listErr))
			if m.reconnect != nil {
				m.reconnect(ctx)
			}
			return false, nil
		}
		apps, unread = list.Items, nil
		for i := range apps {
			if status := apps[i].Status.Sync.Status; status == "" || status == argoCDV1Aplha1.SyncStatusCodeUnknown {
				unread = append(unread, apps[i].Name)
			}
		}
		return len(apps) > 0 && len(unread) == 0, nil
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && len(apps) == 0 {
		return nil, errors.Join(errors.New("couldn't list the ArgoCD Apps"), listErr)
	}
	if len(unread) > 0 {
		slog.WarnContext(ctx, "ArgoCD couldn't read some Apps, so what they create isn't known",
			slog.Any("apps", unread))
	}
	return apps, nil
}

func storageAppIn(app *argoCDV1Aplha1.Application) (StorageApp, bool) {
	found := StorageApp{Name: app.Name}
	setsUpStorage := app.Name == constants.ArgoCDAppSnapshotController
	for _, resource := range app.Status.Resources {
		if resource.Group == storageV1.GroupName && (resource.Kind == "StorageClass" || resource.Kind == "CSIDriver") {
			setsUpStorage = true
		}
		if resource.Group == cephClusterGVK.Group && resource.Kind == cephClusterGVK.Kind {
			setsUpStorage, found.Ceph = true, true
		}
	}
	return found, setsUpStorage
}

var cephClusterGVK = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephCluster"}

// WaitForCeph waits until each Ceph cluster can store data. ArgoCD calls one with a warning
// degraded, but a new Ceph cluster often has one, and works.
func WaitForCeph(ctx context.Context, clusterClient client.Client) error {
	return waitUntilReady(ctx, "Ceph", func(ctx context.Context) (string, error) {
		return cephMissing(ctx, clusterClient)
	})
}

func cephMissing(ctx context.Context, clusterClient client.Client) (string, error) {
	clusters := &unstructured.UnstructuredList{}
	clusters.SetGroupVersionKind(cephClusterGVK.GroupVersion().WithKind(cephClusterGVK.Kind + "List"))
	if err := clusterClient.List(ctx, clusters); err != nil {
		return "", fmt.Errorf("listing the Ceph clusters: %w", err)
	}
	if len(clusters.Items) == 0 {
		return "there's no Ceph cluster yet", nil
	}
	for _, cluster := range clusters.Items {
		phase, _, _ := unstructured.NestedString(cluster.Object, "status", "phase")
		health, _, _ := unstructured.NestedString(cluster.Object, "status", "ceph", "health")
		if phase != statusReady || (health != "HEALTH_OK" && health != "HEALTH_WARN") {
			return fmt.Sprintf("Ceph cluster %s is %s, its health %s", cluster.GetName(), orUnknown(phase), orUnknown(health)), nil
		}
	}
	return "", nil
}

func orUnknown(text string) string {
	if text == "" {
		return "unknown"
	}
	return text
}
