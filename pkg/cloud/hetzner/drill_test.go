// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeResource struct {
	ID     int               `json:"id"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

// fakeProject is a Hetzner project. With ignoreSelector it returns everything whatever is asked, so
// the caller's own checks are what protects the live resources.
type fakeProject struct {
	resources      map[string][]fakeResource
	ignoreSelector bool
	deleted        []string
}

func (p *fakeProject) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	kind := parts[0]

	if r.Method == http.MethodDelete {
		id, _ := strconv.Atoi(parts[1])
		p.resources[kind] = slices.DeleteFunc(p.resources[kind], func(resource fakeResource) bool {
			if resource.ID != id {
				return false
			}
			p.deleted = append(p.deleted, kind+"/"+resource.Name)
			return true
		})
		_, _ = fmt.Fprint(w, `{"action":{"id":1,"status":"success"}}`)
		return
	}

	matching := []fakeResource{}
	key, value, hasValue := strings.Cut(r.URL.Query().Get("label_selector"), "==")
	for _, resource := range p.resources[kind] {
		got, labelled := resource.Labels[key]
		if key == "" || p.ignoreSelector || (labelled && (!hasValue || got == value)) {
			matching = append(matching, resource)
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{kind: matching})
}

func newFakeProject(t *testing.T, project *fakeProject) *Hetzner {
	t.Helper()
	server := httptest.NewServer(project)
	t.Cleanup(server.Close)
	origTimeout, origInterval := drillServersGoneTimeout, drillPollInterval
	t.Cleanup(func() { drillServersGoneTimeout, drillPollInterval = origTimeout, origInterval })
	drillServersGoneTimeout, drillPollInterval = 50*time.Millisecond, time.Millisecond
	return &Hetzner{hcloudClient: hcloud.NewClient(hcloud.WithEndpoint(server.URL), hcloud.WithToken("test"))}
}

func owned(cluster string) map[string]string {
	return map[string]string{"caph-cluster-" + cluster: "owned"}
}

// clusterResources is what Cluster API and the CSI driver create for one cluster.
func clusterResources(firstID int, cluster string, volumeLabels map[string]string) map[string][]fakeResource {
	return map[string][]fakeResource{
		"servers":          {{firstID, cluster + "-control-plane-x", owned(cluster)}, {firstID + 1, cluster + "-worker-x", owned(cluster)}},
		"load_balancers":   {{firstID, cluster + "-kube-apiserver-x", owned(cluster)}},
		"placement_groups": {{firstID, cluster + "-control-plane-pg", owned(cluster)}},
		"networks":         {{firstID, cluster, owned(cluster)}},
		"volumes":          {{firstID, fmt.Sprintf("pvc-%d", firstID), volumeLabels}},
		"ssh_keys":         {{firstID, cluster, nil}},
	}
}

func merge(projects ...map[string][]fakeResource) map[string][]fakeResource {
	merged := map[string][]fakeResource{}
	for _, project := range projects {
		for kind, resources := range project {
			merged[kind] = append(merged[kind], resources...)
		}
	}
	return merged
}

func TestDeleteDrillResourcesKeepsEveryOtherCluster(t *testing.T) {
	testCases := []struct{ name, drill, live string }{
		{"the usual name", "demo-cluster-drill", "demo-cluster"},
		{"the drill's name starts the live one", "demo", "demo-cluster"},
		{"the live name starts the drill's", "demo-cluster-2", "demo-cluster"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			live := clusterResources(1, testCase.live, nil)
			project := &fakeProject{resources: merge(live,
				clusterResources(10, testCase.drill, map[string]string{DrillVolumeLabel: testCase.drill}))}
			h := newFakeProject(t, project)

			deleted, err := h.DeleteDrillResources(t.Context(), testCase.drill, testCase.live)
			require.NoError(t, err)
			assert.Len(t, deleted, 7)
			assert.Equal(t, live, project.resources, "every live resource is still there")
			assert.Equal(t, "volumes/pvc-10", project.deleted[2], "volumes go once the servers are gone")

			deleted, err = h.DeleteDrillResources(t.Context(), testCase.drill, testCase.live)
			require.NoError(t, err, "a second run has nothing left to do")
			assert.Empty(t, deleted)
		})
	}
}

func TestDeleteDrillResourcesRefusesWhatIsntTheDrills(t *testing.T) {
	const drill, live = "demo-cluster-drill", "demo-cluster"

	for _, name := range []string{"", live, "Demo-Cluster"} {
		project := &fakeProject{resources: clusterResources(1, live, nil)}
		_, err := newFakeProject(t, project).DeleteDrillResources(t.Context(), name, live)
		require.Error(t, err, name)
		assert.Empty(t, project.deleted)
	}

	t.Run("the API ignores the label selector", func(t *testing.T) {
		project := &fakeProject{ignoreSelector: true, resources: merge(clusterResources(1, live, nil), clusterResources(10, drill, nil))}
		_, err := newFakeProject(t, project).DeleteDrillResources(t.Context(), drill, live)
		require.ErrorContains(t, err, "isn't the drill")
		assert.Empty(t, project.deleted)
	})

	t.Run("a resource two clusters share", func(t *testing.T) {
		shared := map[string]string{"caph-cluster-" + drill: "owned", "caph-cluster-" + live: "owned"}
		project := &fakeProject{resources: map[string][]fakeResource{"servers": {{1, drill + "-x", shared}}}}
		_, err := newFakeProject(t, project).DeleteDrillResources(t.Context(), drill, live)
		require.ErrorContains(t, err, "also belongs to cluster demo-cluster")
		assert.Empty(t, project.deleted)
	})
}

func TestDrillNameTaken(t *testing.T) {
	project := &fakeProject{resources: clusterResources(1, "demo-cluster", nil)}
	h := newFakeProject(t, project)

	taken, err := h.DrillNameTaken(context.Background(), "demo-cluster-drill")
	require.NoError(t, err)
	assert.Empty(t, taken)

	for _, name := range []string{"demo-cluster", "demo"} {
		taken, err = h.DrillNameTaken(context.Background(), name)
		require.NoError(t, err)
		assert.NotEmpty(t, taken, name)
	}

	project.resources["volumes"] = []fakeResource{{5, "pvc-5", map[string]string{DrillVolumeLabel: "other-drill"}}}
	taken, err = h.DrillNameTaken(context.Background(), "other-drill")
	require.NoError(t, err)
	assert.Equal(t, []string{"volume pvc-5"}, taken)
	assert.Empty(t, project.deleted)
}
