// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsV1 "k8s.io/api/apps/v1"
	coreV1 "k8s.io/api/core/v1"
	storageV1 "k8s.io/api/storage/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crFake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func readinessClient(t *testing.T, objects ...client.Object) *crFake.ClientBuilder {
	t.Helper()
	savedPoll, savedTimeout := readinessPollInterval, readinessTimeout
	t.Cleanup(func() { readinessPollInterval, readinessTimeout = savedPoll, savedTimeout })
	readinessPollInterval, readinessTimeout = time.Millisecond, 50*time.Millisecond

	scheme := runtime.NewScheme()
	require.NoError(t, coreV1.AddToScheme(scheme))
	require.NoError(t, appsV1.AddToScheme(scheme))
	require.NoError(t, storageV1.AddToScheme(scheme))
	return crFake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
}

func nodeThatIs(name string, ready coreV1.ConditionStatus) *coreV1.Node {
	return &coreV1.Node{ObjectMeta: metaV1.ObjectMeta{Name: name}, Status: coreV1.NodeStatus{
		Conditions: []coreV1.NodeCondition{{Type: coreV1.NodeReady, Status: ready}},
	}}
}

func ciliumOn(ready, nodes int32) *appsV1.DaemonSet {
	return &appsV1.DaemonSet{
		ObjectMeta: metaV1.ObjectMeta{Name: "cilium", Namespace: "cilium"},
		Status:     appsV1.DaemonSetStatus{NumberReady: ready, DesiredNumberScheduled: nodes},
	}
}

func clusterDNS(available int32) *appsV1.Deployment {
	return &appsV1.Deployment{
		ObjectMeta: metaV1.ObjectMeta{Name: "coredns", Namespace: "kube-system", Labels: map[string]string{"k8s-app": "kube-dns"}},
		Status:     appsV1.DeploymentStatus{AvailableReplicas: available},
	}
}

//nolint:paralleltest // It shortens the package's waits.
func TestWaitForNetwork(t *testing.T) {
	up := nodeThatIs("worker-1", coreV1.ConditionTrue)
	for name, tc := range map[string]struct {
		objects []client.Object
		want    string
	}{
		"ready":             {objects: []client.Object{up, ciliumOn(1, 1), clusterDNS(1)}},
		"another CNI":       {objects: []client.Object{up, clusterDNS(1)}},
		"no nodes":          {want: "the network isn't ready after 0s: the cluster has no nodes yet"},
		"a worker is down":  {objects: []client.Object{up, nodeThatIs("worker-2", coreV1.ConditionFalse)}, want: "node worker-2: Ready!=True"},
		"Cilium starts":     {objects: []client.Object{up, ciliumOn(1, 2), clusterDNS(1)}, want: "Cilium runs on 1 of 2 nodes"},
		"Cilium is nowhere": {objects: []client.Object{up, ciliumOn(0, 0), clusterDNS(1)}, want: "Cilium runs on 0 of 0 nodes"},
		"no DNS":            {objects: []client.Object{up, ciliumOn(1, 1), clusterDNS(0)}, want: "the cluster's DNS doesn't run yet"},
	} {
		t.Run(name, func(t *testing.T) {
			err := WaitForNetwork(context.Background(), readinessClient(t, tc.objects...).Build())
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

//nolint:paralleltest // It shortens the package's waits.
func TestWaitForStorageClasses(t *testing.T) {
	standard := &storageV1.StorageClass{
		ObjectMeta:  metaV1.ObjectMeta{Name: "standard", Annotations: map[string]string{defaultStorageClassAnnotation: "true"}},
		Provisioner: "csi.example.com",
	}
	local := &storageV1.StorageClass{ObjectMeta: metaV1.ObjectMeta{Name: "local"}, Provisioner: "openebs.io/local"}
	driver := &storageV1.CSIDriver{ObjectMeta: metaV1.ObjectMeta{Name: "csi.example.com"}}
	onNode := &storageV1.CSINode{ObjectMeta: metaV1.ObjectMeta{Name: "worker-1"}, Spec: storageV1.CSINodeSpec{
		Drivers: []storageV1.CSINodeDriver{{Name: "csi.example.com", NodeID: "1"}},
	}}

	for name, tc := range map[string]struct {
		objects []client.Object
		classes []string
		want    string
	}{
		"both there":        {objects: []client.Object{standard, local, driver, onNode}, classes: []string{"", "local"}},
		"nothing asked for": {},
		"no default":        {objects: []client.Object{local}, classes: []string{""}, want: "no default storage class, only local"},
		"none at all":       {classes: []string{""}, want: "the storage isn't ready after 0s: the cluster has no default storage class"},
		"another name":      {objects: []client.Object{standard, driver, onNode}, classes: []string{"fast"}, want: "no storage class fast, only standard"},
		"driver on no node": {objects: []client.Object{standard, driver}, classes: []string{"standard"}, want: "no node runs the storage driver csi.example.com of storage class standard"},
	} {
		t.Run(name, func(t *testing.T) {
			err := WaitForStorageClasses(context.Background(), readinessClient(t, tc.objects...).Build(), tc.classes)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// A real API server answers Invalid, not NotFound, for a CSIDriver name with a "/", such as k3s's
// local-path or OpenEBS's local volumes. Neither is a CSI driver.
//
//nolint:paralleltest // It shortens the package's waits.
func TestWaitForStorageClassesWithoutCSIDriver(t *testing.T) {
	for _, provisioner := range []string{"rancher.io/local-path", "openebs.io/local"} {
		t.Run(provisioner, func(t *testing.T) {
			class := &storageV1.StorageClass{
				ObjectMeta:  metaV1.ObjectMeta{Name: "local", Annotations: map[string]string{defaultStorageClassAnnotation: "true"}},
				Provisioner: provisioner,
			}
			gets := 0
			cl := readinessClient(t, class).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*storageV1.CSIDriver); ok {
						gets++
						return k8sAPIErrors.NewInvalid(storageV1.SchemeGroupVersion.WithKind("CSIDriver").GroupKind(), key.Name, nil)
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
			require.NoError(t, WaitForStorageClasses(context.Background(), cl, []string{""}))
			assert.Zero(t, gets, "a name no CSIDriver can have isn't looked up")
		})
	}
}

// When the wait runs out during a read, the message says what it waited for.
//
//nolint:paralleltest // It shortens the package's waits.
func TestWaitUntilReadySaysWhatItWaitedFor(t *testing.T) {
	readinessClient(t)
	readinessTimeout = 50 * time.Millisecond
	reads := 0
	err := waitUntilReady(context.Background(), "the storage", func(ctx context.Context) (string, error) {
		if reads++; reads == 1 {
			return "no node runs the storage driver csi.example.com", nil
		}
		<-ctx.Done()
		return "", fmt.Errorf("listing the storage classes: %w", ctx.Err())
	})
	require.ErrorContains(t, err, "no node runs the storage driver csi.example.com")
	assert.NotContains(t, err.Error(), "deadline")
}

// The API server of a new cluster can be away for a moment.
//
//nolint:paralleltest // It shortens the package's waits.
func TestReadinessTriesAgain(t *testing.T) {
	lists := 0
	cl := readinessClient(t, nodeThatIs("worker-1", coreV1.ConditionTrue), clusterDNS(1)).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if lists++; lists == 1 {
					return errors.New("connection refused")
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
	require.NoError(t, WaitForNetwork(context.Background(), cl))

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, WaitForNetwork(stopped, cl), context.Canceled)
}

func appCreating(name string, status argoCDV1Alpha1.SyncStatusCode, groupKinds ...string) argoCDV1Alpha1.Application {
	app := argoCDV1Alpha1.Application{ObjectMeta: metaV1.ObjectMeta{Name: name}}
	app.Status.Sync.Status = status
	for _, groupKind := range groupKinds {
		group, kind, _ := strings.Cut(groupKind, "/")
		app.Status.Resources = append(app.Status.Resources, argoCDV1Alpha1.ResourceStatus{Group: group, Kind: kind})
	}
	return app
}

// Bare metal can have several storage drivers at once, and a cluster can bring its own chart.
//
//nolint:paralleltest // It shortens the package's waits.
func TestStorageApps(t *testing.T) {
	savedPoll, savedTimeout := readinessPollInterval, appsReadTimeout
	t.Cleanup(func() { readinessPollInterval, appsReadTimeout = savedPoll, savedTimeout })
	readinessPollInterval, appsReadTimeout = time.Millisecond, 20*time.Millisecond

	const outOfSync = argoCDV1Alpha1.SyncStatusCodeOutOfSync
	list := &argoCDV1Alpha1.ApplicationList{Items: []argoCDV1Alpha1.Application{
		appCreating("gitea", outOfSync, "apps/Deployment", "/PersistentVolumeClaim"),
		appCreating("our-own-nfs", outOfSync, "storage.k8s.io/CSIDriver"),
		appCreating("rook-ceph", outOfSync, "ceph.rook.io/CephCluster", "storage.k8s.io/StorageClass"),
		appCreating("snapshot-controller", outOfSync, "apps/Deployment"),
		appCreating("velero", outOfSync, "snapshot.storage.k8s.io/VolumeSnapshotClass"),
		appCreating("zfs-localpv", outOfSync, "storage.k8s.io/StorageClass"),
		appCreating("repo-is-away", argoCDV1Alpha1.SyncStatusCodeUnknown),
	}}

	apps, err := (&ArgoCDAppManager{client: &fakeArgoCDAppClient{listResponse: list}}).storageApps(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []StorageApp{
		{Name: "snapshot-controller"}, {Name: "our-own-nfs"}, {Name: "rook-ceph", Ceph: true}, {Name: "zfs-localpv"},
	}, apps)

	reconnects := 0
	away := &ArgoCDAppManager{
		client: &fakeArgoCDAppClient{listErr: errors.New("connection refused")}, reconnect: func(context.Context) { reconnects++ },
	}
	_, err = away.storageApps(context.Background())
	require.ErrorContains(t, err, "connection refused")
	assert.Positive(t, reconnects)
}

//nolint:paralleltest // It shortens the package's waits.
func TestWaitForCeph(t *testing.T) {
	ceph := func(phase, health string) *unstructured.Unstructured {
		cluster := &unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{"phase": phase, "ceph": map[string]any{"health": health}},
		}}
		cluster.SetGroupVersionKind(cephClusterGVK)
		cluster.SetName("rook-ceph")
		cluster.SetNamespace("rook-ceph")
		return cluster
	}
	for name, tc := range map[string]struct {
		cluster *unstructured.Unstructured
		want    string
	}{
		"healthy":        {cluster: ceph("Ready", "HEALTH_OK")},
		"with a warning": {cluster: ceph("Ready", "HEALTH_WARN")},
		"with an error":  {cluster: ceph("Ready", "HEALTH_ERR"), want: "Ceph cluster rook-ceph is Ready, its health HEALTH_ERR"},
		"starting":       {cluster: ceph("Progressing", ""), want: "is Progressing, its health unknown"},
		"not made yet":   {want: "there's no Ceph cluster yet"},
	} {
		t.Run(name, func(t *testing.T) {
			builder := readinessClient(t)
			scheme := runtime.NewScheme()
			scheme.AddKnownTypeWithName(cephClusterGVK, &unstructured.Unstructured{})
			scheme.AddKnownTypeWithName(cephClusterGVK.GroupVersion().WithKind("CephClusterList"), &unstructured.UnstructuredList{})
			builder = builder.WithScheme(scheme)
			if tc.cluster != nil {
				builder = builder.WithObjects(tc.cluster)
			}
			err := WaitForCeph(context.Background(), builder.Build())
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}
