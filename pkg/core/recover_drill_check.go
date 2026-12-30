// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/cloud/hetzner"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

const drillVolumeLabel = hetzner.DrillVolumeLabel

// drillCharts are the only KubeAid charts an app of the drill may install.
var drillCharts = []string{
	"argo-cd", "cert-manager", "sealed-secrets", "cluster-api-operator", "capi-cluster",
	"hcloud-csi-driver", "cloudnative-pg", "kubeaid-addons",
}

// checkDrillFiles is the last check before the drill's files are pushed. It reads them back, and
// refuses what isn't known to be isolated, so a template that changes later stops the drill instead of
// reaching the live cluster.
func checkDrillFiles(clusterDir string, plan drillPlan, live *config.GeneralConfig) error {
	hostnames, buckets := liveHostnames(live), liveBuckets(live)
	for _, restore := range plan.restores() {
		buckets = append(buckets, drillBucketIn(live, restore.database).name)
	}
	var problems []error
	err := filepath.WalkDir(clusterDir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(file) //nolint:gosec // This run just rendered the folder.
		if err != nil {
			return err
		}
		name, err := filepath.Rel(clusterDir, file)
		if err != nil {
			return err
		}
		for _, problem := range drillFileProblems(filepath.ToSlash(name), content, plan, live, hostnames, buckets) {
			problems = append(problems, fmt.Errorf("%s %s", name, problem))
		}
		return nil
	})
	return errors.Join(err, errors.Join(problems...))
}

func drillFileProblems(
	name string, content []byte, plan drillPlan, live *config.GeneralConfig, hostnames, buckets []string,
) []string {
	if plan.apps != nil && isAppFile(name) {
		return drillAppFileProblems(name, content, plan.apps)
	}
	var problems []string
	text := string(content)
	for _, hostname := range hostnames {
		if containsHostname(text, hostname) {
			problems = append(problems, "has the live hostname "+hostname)
		}
	}
	if strings.Contains(text, "k8s/"+live.Forks.KubeaidConfigFork.Directory+"/") {
		problems = append(problems, "points at the live cluster's folder")
	}

	var object map[string]any
	if err := yaml.Unmarshal(content, &object); err != nil {
		return append(problems, "isn't one YAML document: "+err.Error())
	}
	kind, _ := object["kind"].(string)

	if kind != kindObjectStore {
		for _, bucket := range buckets {
			if containsHostname(text, bucket) {
				problems = append(problems, "names the live bucket "+bucket)
			}
		}
	}

	switch {
	case name == "argocd-apps/Chart.yaml":
		return problems
	case kind == "Application" && path.Dir(name) == "argocd-apps/templates":
		return append(problems, drillAppProblems(object, plan, live)...)
	case kind == kindSealedSecret && !strings.HasPrefix(name, "argocd-apps/"):
		return problems
	case kind == kindObjectStore && strings.HasPrefix(name, drillDatabasesFolder+"/"):
		return append(problems, objectStoreProblems(object, path.Base(path.Dir(name)), plan, live)...)
	case kind == "" && path.Dir(name) == "argocd-apps" && strings.HasPrefix(path.Base(name), "values-"):
		return append(problems, drillValuesProblems(path.Base(name), object, plan)...)
	}
	return append(problems, "isn't a file a drill writes")
}

func drillAppProblems(app map[string]any, plan drillPlan, live *config.GeneralConfig) []string {
	var problems []string
	spec := table(app, "spec")
	if _, automated := table(spec, "syncPolicy")["automated"]; automated {
		problems = append(problems, "syncs automatically")
	}

	sources, _ := spec["sources"].([]any)
	if source, ok := spec["source"]; ok {
		sources = append(sources, source)
	}
	if len(sources) == 0 {
		problems = append(problems, "has no source")
	}
	folder := "k8s/" + plan.Name + "/"
	for _, each := range sources {
		source, _ := each.(map[string]any)
		sourcePath, _ := source["path"].(string)
		switch source["repoURL"] {
		case live.Forks.KubeaidConfigFork.URL:
			if source["targetRevision"] != plan.Branch {
				problems = append(problems, fmt.Sprintf("follows %v, not the drill's branch", source["targetRevision"]))
			}
			if sourcePath != "" && !strings.HasPrefix(path.Clean(sourcePath)+"/", folder) {
				problems = append(problems, "reads "+sourcePath+", not the drill's folder")
			}
		case live.Forks.KubeaidFork.URL:
			if path.Dir(sourcePath) != "argocd-helm-charts" || !plan.mayInstall(path.Base(sourcePath)) {
				problems = append(problems, "installs "+sourcePath)
			}
			valueFiles, _ := table(source, "helm")["valueFiles"].([]any)
			if len(valueFiles) == 0 {
				problems = append(problems, "installs "+sourcePath+" with no values")
			}
			for _, file := range valueFiles {
				if name, _ := file.(string); !strings.HasPrefix(path.Clean(name), "$values/"+folder) {
					problems = append(problems, fmt.Sprintf("takes values from %v", file))
				}
			}
		default:
			problems = append(problems, fmt.Sprintf("reads the repo %v", source["repoURL"]))
		}
	}
	return problems
}

func objectStoreProblems(store map[string]any, instance string, plan drillPlan, live *config.GeneralConfig) []string {
	spec := table(store, "spec")
	var problems []string
	for key := range spec {
		// A retentionPolicy deletes old backups from the bucket.
		if key != "configuration" {
			problems = append(problems, "sets spec."+key)
		}
	}
	destination, _ := table(spec, "configuration")["destinationPath"].(string)
	if !slices.ContainsFunc(plan.restores(), func(restore databaseRestore) bool {
		return restore.Instance == instance && destination == drillDestination(live, restore.database)
	}) {
		problems = append(problems, "reads "+destination)
	}
	return problems
}

func drillValuesProblems(name string, values map[string]any, plan drillPlan) []string {
	var problems []string
	refuse := func(bad bool, problem string) {
		if bad {
			problems = append(problems, problem)
		}
	}
	switch name {
	case "values-argocd.yaml", "values-cluster-api-operator.yaml":

	case "values-cert-manager.yaml":
		solvers := tables(table(values, "issuer")["solvers"])
		refuse(values["issuer"] != nil && (plan.apps == nil || len(solvers) != 1 || !isOnly(solvers[0]["dnsZones"], plan.apps.zone)),
			"orders certificates")

	case "values-sealed-secrets.yaml":
		refuse(values["backup"] != nil, "backs up the sealed-secrets keys")

	case "values-cloudnative-pg.yaml":
		monitoring := table(values, "cloudnative-pg", "monitoring")
		refuse(monitoring["podMonitorEnabled"] != false || table(monitoring, "prometheusRule")["enabled"] != false, "sets up alerts")

	case "values-hcloud-csi-driver.yaml":
		refuse(table(values, "hcloud-csi", "controller", "volumeExtraLabels")[drillVolumeLabel] != plan.Name,
			"doesn't label the volumes, so the cleanup couldn't find them")

	case "values-capi-cluster.yaml":
		controlPlane := table(values, "hetzner", "controlPlane")
		refuse(table(values, "global")["clusterName"] != plan.Name, "doesn't name the cluster "+plan.Name)
		refuse(table(values, "hetzner")["mode"] != constants.HetznerModeHCloud || table(values, "hetzner")["bareMetal"] != nil, "claims bare-metal servers")
		refuse(controlPlane["endpoint"] != nil || controlPlane["loadBalancer"] != nil, "uses a load balancer that exists already")
		refuse(table(controlPlane, "hcloud")["floatingIPs"] != nil, "takes floating IPs")
		refuse(table(controlPlane, "hcloud", "loadBalancer")["enabled"] != true, "has no load balancer of its own")

	case "values-traefik.yaml":
		service := table(values, "traefik", "service", "spec")
		refuse(plan.apps == nil, "opens the apps")
		refuse(service["type"] != "NodePort" || service["externalTrafficPolicy"] != "Local", "makes a load balancer")

	case "values-external-dns.yaml":
		dns := table(values, "external-dns")
		refuse(plan.apps == nil || !isOnly(dns["domainFilters"], plan.apps.zone), "writes DNS outside the copy's zone")
		refuse(dns["txtOwnerId"] != plan.Name, "has no owner ID of its own")

	default:
		instance := strings.TrimSuffix(strings.TrimPrefix(name, "values-drill-"), ".yaml")
		postgres := table(values, "global", "postgresql")
		if !strings.HasPrefix(name, "values-drill-") || postgres["instanceName"] != instance {
			return []string{"isn't a file a drill writes"}
		}
		refuse(len(values) != 1 || len(table(values, "global")) != 1, "sets more than the database")
		refuse(table(postgres, "backups")["enabled"] != false, "backs up the database")
		refuse(table(postgres, "logicalbackup")["enabled"] != false, "dumps the database")
		refuse(table(postgres, "monitoring")["enablePodMonitor"] != false, "sets up monitoring")
		refuse(table(postgres, "recover")["enabled"] != true, "doesn't restore the database")
	}
	return problems
}

func isOnly(list any, value string) bool {
	items, _ := list.([]any)
	return len(items) == 1 && items[0] == value
}

func (p drillPlan) mayInstall(chart string) bool {
	return slices.Contains(drillCharts, chart) || (p.apps != nil && slices.Contains(drillInfraCharts, chart))
}

func isAppFile(name string) bool {
	folder, _, _ := strings.Cut(name, "/")
	return slices.Contains([]string{drillAppsFolder, drillNetworkFolder, drillDNSFolder}, folder)
}

// drillAppFileProblems checks a file of the apps once more as it's pushed.
func drillAppFileProblems(name string, content []byte, apps *drillApps) []string {
	objects, err := parseObjects(content)
	if err != nil || len(objects) != 1 {
		return []string{"isn't one manifest"}
	}
	object := &objects[0]
	folder, _, _ := strings.Cut(name, "/")
	expected := object.GetKind() == kindSealedSecret ||
		(folder == drillNetworkFolder && object.GetKind() == "CiliumClusterwideNetworkPolicy") ||
		(folder == drillAppsFolder && object.GetKind() != kindSecret && slices.Contains(startedKinds, object.GetKind()))
	if !expected {
		return []string{"has a " + object.GetKind()}
	}
	if folder == drillNetworkFolder {
		// It names the hosts of the live buckets, which the databases read.
		return nil
	}
	text, err := textWithoutImages(object)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	for _, left := range apps.marks.leftIn(text) {
		problems = append(problems, "has "+left)
	}
	return problems
}

// table is the map at the path of keys, or an empty one.
func table(values map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		values, _ = values[key].(map[string]any)
	}
	if values == nil {
		return map[string]any{}
	}
	return values
}

// liveHostnames are the names the live cluster answers on. The git hosts stay out: the copy reads the
// same repos.
func liveHostnames(live *config.GeneralConfig) []string {
	var names []string
	if keycloak := live.Cluster.Keycloak; keycloak != nil {
		names = append(names, keycloak.DNS)
	}
	if netBird := live.Cluster.NetBird; netBird != nil {
		names = append(names, netBird.DNS, netBird.DNSZone, netBird.StunDNS, netBird.TurnDNS)
	}
	if acme := live.Cluster.ACMEDNS01; acme != nil {
		names = append(names, acme.DNSZones...)
	}
	if prometheus := live.KubePrometheus; prometheus != nil {
		names = append(names, strings.TrimSuffix(strings.TrimPrefix(prometheus.GrafanaURL, "https://"), "/"))
	}
	if hetznerConfig := live.Cloud.Hetzner; hetznerConfig != nil {
		names = append(names, hetznerConfig.ControlPlane.ExtraCertSANs...)
		if hetznerConfig.ControlPlane.HCloud != nil {
			names = append(names, hetznerConfig.ControlPlane.HCloud.LoadBalancer.Endpoint)
		}
	}
	gitHosts := live.Forks.KubeaidFork.URL + "\n" + live.Forks.KubeaidConfigFork.URL
	return slices.DeleteFunc(names, func(name string) bool { return name == "" || containsHostname(gitHosts, name) })
}

func liveBuckets(live *config.GeneralConfig) []string {
	disasterRecovery := live.Cloud.DisasterRecovery
	if disasterRecovery == nil {
		return nil
	}
	buckets := []string{disasterRecovery.VeleroBackups.BucketName, disasterRecovery.SealedSecretsBackups.BucketName}
	if disasterRecovery.DatabaseBackups != nil {
		buckets = append(buckets, disasterRecovery.DatabaseBackups.BucketName)
	}
	// A drill app may write to the bucket, whatever folder of it the live cluster uses.
	for i, bucket := range buckets {
		buckets[i], _, _ = strings.Cut(bucket, "/")
	}
	return slices.DeleteFunc(buckets, func(bucket string) bool { return bucket == "" })
}

// containsHostname finds the name as a whole, not as a part of a longer one.
func containsHostname(text, hostname string) bool {
	return regexp.MustCompile(`(^|[^a-zA-Z0-9.-])` + regexp.QuoteMeta(hostname) + `($|[^a-zA-Z0-9.-])`).MatchString(text)
}
