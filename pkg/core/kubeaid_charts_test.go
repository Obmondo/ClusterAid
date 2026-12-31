// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	helmValues "helm.sh/helm/v3/pkg/cli/values"
	"helm.sh/helm/v3/pkg/engine"
	coreV1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// envKubeAidDir is a KubeAid checkout for the tests that render its charts, which are skipped
// without it. `make check-kubeaid-charts` downloads one and sets it.
const envKubeAidDir = "CLUSTERAID_TEST_KUBEAID_DIR"

// renderKubeAidChart renders a KubeAid chart with clusteraid's values, as Argo CD does, and returns
// the objects by "Kind/name". It fails when the values don't fit the chart's schema.
func renderKubeAidChart(t *testing.T, app string, values map[string]any) map[string]map[string]any {
	t.Helper()
	kubeAidDir := os.Getenv(envKubeAidDir)
	if kubeAidDir == "" {
		t.Skip(envKubeAidDir + " isn't set : run make check-kubeaid-charts")
	}

	chart, err := loader.Load(filepath.Join(kubeAidDir, "argocd-helm-charts", app))
	require.NoError(t, err)
	require.NoError(t, chartutil.ProcessDependenciesWithMerge(chart, values))
	renderValues, err := chartutil.ToRenderValues(chart, values,
		chartutil.ReleaseOptions{Name: app, Namespace: app, IsInstall: true}, chartutil.DefaultCapabilities)
	require.NoError(t, err, "KubeAid's %s chart refuses clusteraid's values", app)
	files, err := engine.Render(chart, renderValues)
	require.NoError(t, err)

	objects := map[string]map[string]any{}
	for name, content := range files {
		if filepath.Ext(name) != ".yaml" {
			continue
		}
		for _, document := range strings.Split("\n"+content, "\n---") {
			var object map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(document), &object), name)
			if object != nil {
				objects[fmt.Sprintf("%v/%v", object["kind"], subMap(t, object, "metadata")["name"])] = object
			}
		}
	}
	return objects
}

// asText is an object as YAML, to search.
func asText(t *testing.T, object map[string]any) string {
	t.Helper()
	require.NotNil(t, object)
	text, err := yaml.Marshal(object)
	require.NoError(t, err)
	return string(text)
}

func chartTestValues(t *testing.T) *TemplateValues {
	t.Helper()
	cluster := vpnClusterWithManagedKeycloak()
	cluster.Keycloak.DNS, cluster.Keycloak.Realm = "keycloak.acme.test", "acme"
	cluster.NetBird = &config.NetBirdConfig{
		DNS: "netbird.acme.test", StunDNS: "stun.acme.test", TurnDNS: "turn.acme.test", DNSZone: "mesh.acme.test",
	}
	return &TemplateValues{
		ClusterConfig:          cluster,
		KeycloakDatabaseBackup: testDatabaseBackup(constants.NamespaceKeycloak, constants.PostgresInstanceKeycloak),
		NetBirdDatabaseBackup:  testDatabaseBackup(constants.NamespaceNetBird, constants.PostgresInstanceNetBird),
	}
}

func TestKubeAidNetBirdChart(t *testing.T) {
	for name, floatingIPs := range map[string][]string{
		"one control plane": nil,
		"floating IPs":      {"203.0.113.9"},
	} {
		t.Run(name, func(t *testing.T) {
			values := chartTestValues(t)
			values.CoturnFloatingIPs = floatingIPs
			objects := renderKubeAidChart(t, "netbird",
				renderTemplateToMap(t, "templates/argocd-apps/values-netbird.yaml.tmpl", values))

			for key, object := range objects {
				assert.NotContains(t, asText(t, object), "vpn.example.com", "%s keeps the chart's placeholder host", key)
				assert.NotContains(t, asText(t, object), "keycloak.example.com", "%s keeps the chart's placeholder host", key)
			}

			management, _ := subMap(t, objects["ConfigMap/netbird-management"], "data")["management.json"].(string)
			for _, want := range []string{
				`"rels://netbird.acme.test:443/relay"`,
				`"uri": "netbird.acme.test:443"`,
				`"https://keycloak.acme.test/auth/realms/acme/.well-known/openid-configuration"`,
				`"https://keycloak.acme.test/auth/realms/acme/protocol/openid-connect/token"`,
				`"https://keycloak.acme.test/auth/admin/realms/acme"`,
				`"engine": "postgres"`,
				// What pkg/keycloak sets up in the realm.
				`"http://localhost:53000"`,
				`"openid profile email offline_access api"`,
			} {
				assert.Contains(t, management, want)
			}

			deployment := asText(t, objects["Deployment/netbird-management"])
			assert.Contains(t, deployment, "--single-account-mode-domain=netbird.acme.test")
			assert.Contains(t, deployment, "--dns-domain=mesh.acme.test")
			assert.Contains(t, asText(t, objects["Deployment/netbird-relay"]), "rels://netbird.acme.test:443/relay")
			assert.Contains(t, asText(t, objects["Deployment/netbird-dashboard"]), "openid profile email offline_access api")

			for ingress, path := range map[string]string{
				"netbird-management": "/api", "netbird-management-grpc": "/management",
				"netbird-signal": "/signalexchange", "netbird-relay": "/relay", "netbird-dashboard": "/",
			} {
				text := asText(t, objects["Ingress/"+ingress])
				assert.Contains(t, text, "path: "+path+"\n", ingress)
				assert.Contains(t, text, "host: netbird.acme.test\n", ingress)
				assert.Contains(t, text, "secretName: netbird-tls\n", ingress)
			}
		})
	}
}

// TestKubeAidChartsDatabaseRecovery checks that recover's settings make each app's chart restore
// its database from the old backup folder and back up to a new one, and that commit 2 undoes it.
func TestKubeAidChartsDatabaseRecovery(t *testing.T) {
	target := mustUTC(t, "2026-12-23T09:00:00Z")
	for _, app := range []struct {
		name     string
		database backedUpDatabase
	}{
		{"keycloakx", backedUpDatabase{instance: constants.PostgresInstanceKeycloak, namespace: constants.NamespaceKeycloak}},
		{"netbird", backedUpDatabase{instance: constants.PostgresInstanceNetBird, namespace: constants.NamespaceNetBird}},
	} {
		t.Run(app.name, func(t *testing.T) {
			repoDir, clusterDir, workTree := initClusterFolder(t)
			relativeDir, err := filepath.Rel(repoDir, clusterDir)
			require.NoError(t, err)
			valuesFile := filepath.Join(clusterDir, appValuesFile(app.database))
			values, err := yaml.Marshal(renderTemplateToMap(t,
				"templates/argocd-apps/values-"+app.name+".yaml.tmpl", chartTestValues(t)))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(valuesFile, values, 0o600))

			restore := newDatabaseRestore(databaseInventory{backedUpDatabase: app.database, Revision: 3, BaseBackups: []time.Time{target}}, restoreAtTime)
			restore.TargetTime = &target
			plan := recoveryPlan{Cluster: "demo-cluster", Kind: "disaster-recovery", Databases: []databaseRestore{restore}}
			cluster := "Cluster/" + app.database.instance + "-pgsql"

			require.NoError(t, recoverySettings(plan)(t.Context(), clusterDir, relativeDir, workTree))
			objects := renderKubeAidChart(t, app.name, readYAML(t, valuesFile))
			spec := subMap(t, objects[cluster], "spec")
			recovery := subMap(t, subMap(t, spec, "bootstrap"), "recovery")
			assert.Equal(t, "2026-12-23T09:00:00Z", subMap(t, recovery, "recoveryTarget")["targetTime"])
			assert.Contains(t, asText(t, map[string]any{"from": spec["externalClusters"]}), "serverName: revision-3\n")
			assert.Contains(t, asText(t, map[string]any{"to": spec["plugins"]}), "serverName: revision-4\n")
			require.NoError(t, checkRestoreSettings(&unstructured.Unstructured{Object: objects[cluster]}, restore))

			_, err = workTree.Add(filepath.Join(relativeDir, recoveryPlanFile))
			require.NoError(t, err)
			require.NoError(t, backToNormal(plan)(t.Context(), clusterDir, relativeDir, workTree))
			spec = subMap(t, renderKubeAidChart(t, app.name, readYAML(t, valuesFile))[cluster], "spec")
			assert.NotContains(t, spec, "externalClusters")
			assert.Contains(t, asText(t, map[string]any{"to": spec["plugins"]}), "serverName: revision-4\n")
		})
	}
}

// TestKubeAidChartsRestoreInPlace checks what a restore in place relies on in each app's chart: the
// database's kind and name, what the Cluster asks for before commit 1 and when it starts empty, and
// which pods read the database's login.
func TestKubeAidChartsRestoreInPlace(t *testing.T) {
	for _, app := range []struct {
		name     string
		database backedUpDatabase
		reader   string
	}{
		{"keycloakx", testKeycloak, "StatefulSet/keycloakx"},
		{"netbird", testNetBird, "Deployment/netbird-management"},
	} {
		t.Run(app.name, func(t *testing.T) {
			_, clusterDir, workTree := initClusterFolder(t)
			valuesFile := filepath.Join(clusterDir, appValuesFile(app.database))
			values, err := yaml.Marshal(renderTemplateToMap(t,
				"templates/argocd-apps/values-"+app.name+".yaml.tmpl", chartTestValues(t)))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(valuesFile, values, 0o600))
			database := func() *unstructured.Unstructured {
				return &unstructured.Unstructured{
					Object: renderKubeAidChart(t, app.name, readYAML(t, valuesFile))["Cluster/"+app.database.clusterName()],
				}
			}

			running := database()
			assert.Equal(t, cnpgClusterGVK, running.GroupVersionKind())
			revision := backupRevision(running)
			require.Positive(t, revision)

			restore := newDatabaseRestore(databaseInventory{backedUpDatabase: app.database, Revision: revision}, restoreEmpty)
			require.Error(t, checkRestoreSettings(running, restore), "the chart before commit 1")
			plan := recoveryPlan{Databases: []databaseRestore{restore}}
			require.NoError(t, recoverySettings(plan)(t.Context(), clusterDir, "", workTree))
			require.NoError(t, checkRestoreSettings(database(), restore))

			reader := renderKubeAidChart(t, app.name, readYAML(t, valuesFile))[app.reader]
			require.NotNil(t, reader)
			template := subMap(t, subMap(t, reader, "spec"), "template")
			pod := &coreV1.Pod{}
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(template, pod))
			assert.True(t, podReadsSecret(pod, app.database.credentialsSecret()))
		})
	}
}

// A run that carries on finds its planned restore in the values file, target time included. The
// finder's probe must still see a chart that takes the restore settings.
func TestKubeAidChartsProbeAfterAPlannedRestore(t *testing.T) {
	dir := t.TempDir()
	values := renderTemplateToMap(t, "templates/argocd-apps/values-keycloakx.yaml.tmpl", chartTestValues(t))
	postgres := subMap(t, subMap(t, values, "global"), "postgresql")
	postgres["revision"] = 2
	postgres["recover"] = map[string]any{"enabled": true, "revision": 1, "targetTime": "2026-12-29T06:43:40Z"}
	planned, err := yaml.Marshal(values)
	require.NoError(t, err)
	valuesFile, probeFile := filepath.Join(dir, "values.yaml"), filepath.Join(dir, "probe.yaml")
	require.NoError(t, os.WriteFile(valuesFile, planned, 0o600))
	require.NoError(t, os.WriteFile(probeFile, restoreProbeValues(2), 0o600))

	merged, err := (&helmValues.Options{ValueFiles: []string{valuesFile, probeFile}}).MergeValues(nil)
	require.NoError(t, err)
	cluster := &unstructured.Unstructured{Object: renderKubeAidChart(t, "keycloakx", merged)["Cluster/"+testKeycloak.clusterName()]}
	require.NoError(t, checkRestoreSettings(cluster, databaseRestore{Restore: restoreLatest, FromRevision: 2, NewRevision: 3}))
}
