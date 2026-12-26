// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/cloud"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const (
	testDrill       = "demo-cluster-drill"
	testDrillBranch = "kubeaid-demo-cluster-drill-drill"
)

type fakeDrillCloud struct {
	taken   []string
	deletes []string
	keys    []string
	err     error
}

func (c *fakeDrillCloud) DrillNameTaken(context.Context, string) ([]string, error) {
	return c.taken, nil
}

func (c *fakeDrillCloud) DeleteDrillResources(_ context.Context, drill, live string) ([]string, error) {
	c.deletes = append(c.deletes, drill+" beside "+live)
	return nil, c.err
}

func (c *fakeDrillCloud) CreateHCloudSSHKey(_ context.Context, name string, _ config.SSHKeyPairConfig) error {
	c.keys = append(c.keys, name)
	return nil
}

func (c *fakeDrillCloud) GetVMSpecs(context.Context, string) (*cloud.VMSpec, error) {
	size := uint32(80)
	return &cloud.VMSpec{CPU: 4, Memory: 8, RootVolumeSize: &size}, nil
}

// useDrillConfig is a live hcloud VPN cluster with everything a drill must leave alone.
func useDrillConfig(t *testing.T) *config.GeneralConfig {
	t.Helper()
	useRecoveryConfig(t, "42.1.0")
	live := config.ParsedGeneralConfig
	live.Forks.KubeaidFork.URL = "https://github.com/Obmondo/KubeAid"
	live.Forks.KubeaidConfigFork.URL = "https://git.example.org/demo/kubeaid-config"
	live.Cluster.K8sVersion = "v1.34.0"
	live.Cluster.ACMEEmail = "ops@example.com"
	live.Cluster.ACMEDNS01 = &config.ACMEDNS01Config{Provider: "cloudflare", DNSZones: []string{"zone.example.com"}}
	live.Cluster.NetBird.StunDNS = "stun.example.com"
	live.Cluster.APIServer.ExtraArgs = map[string]string{"oidc-issuer-url": "https://keycloak.example.com/realms/demo"}
	live.Cloud.DisasterRecovery.VeleroBackupsBucketName = "demo-velero"
	live.Cloud.Hetzner = &config.HetznerConfig{
		Mode:   constants.HetznerModeHCloud,
		HCloud: &config.HCloudConfig{Zone: "eu-central", ImageName: "ubuntu-24.04"},
		SSHKeyPair: config.HetznerSSHKeyPair{
			Name:             "demo-cluster",
			SSHKeyPairConfig: config.SSHKeyPairConfig{PublicKey: "ssh-ed25519 AAAA", PrivateKey: "test"},
		},
		ControlPlane: config.HetznerControlPlane{
			Regions:       []string{"fsn1"},
			ExtraCertSANs: []string{"api.example.com"},
			HCloud: &config.HCloudControlPlane{
				MachineType: "cax21", Replicas: 3,
				LoadBalancer: config.HCloudControlPlaneLoadBalancer{Enabled: true, Region: "fsn1", Endpoint: "k8s.example.com"},
			},
		},
	}
	config.ParsedSecretsConfig.Hetzner = &config.HetznerCredentials{APIToken: "live-token"}
	return live
}

func testDrillPlan(t *testing.T, live *config.GeneralConfig) drillPlan {
	t.Helper()
	keycloak := newDatabaseRestore(restorableInventory(t), restoreLatest)
	netBirdInventory := restorableInventory(t)
	netBirdInventory.backedUpDatabase = backedUpDatabase{constants.PostgresInstanceNetBird, constants.NamespaceNetBird}
	netBirdInventory.Revision = 1
	worker, err := drillWorker(t.Context(), &fakeDrillCloud{}, live.Cloud.Hetzner)
	require.NoError(t, err)
	return drillPlan{
		Name: testDrill, Live: live.Cluster.Name, Branch: testDrillBranch, Created: time.Now(),
		Databases: []databaseRestore{keycloak, newDatabaseRestore(netBirdInventory, restoreLatest)},
		worker:    worker,
		keys:      &config.S3Credentials{AccessKeyID: "read-only-id", SecretAccessKey: "read-only-secret"},
	}
}

// writeLiveFolder writes the parts of KubeAid and the live folder a drill reads.
func writeLiveFolder(t *testing.T) (kubeAidDir, liveDir string) {
	t.Helper()
	kubeAidDir, liveDir = t.TempDir(), t.TempDir()
	files := map[string]string{}
	for app, instance := range map[string]string{"keycloakx": "keycloak", "netbird": "netbird"} {
		files[filepath.Join(kubeAidDir, "argocd-helm-charts", app, "values.yaml")] = "global:\n  postgresql:\n    instanceName: " + instance + "\n    size: 4Gi\n    instances: 2\n    database: " + instance + "\n"
		files[filepath.Join(liveDir, "argocd-apps/values-"+app+".yaml")] = `ingress:
  host: keycloak.example.com
global:
  postgresql:
    size: 20Gi
    backups: {enabled: true, bucketName: demo-backups}
    logicalbackup: {enabled: true}
    recover: {enabled: false}
    monitoring: {enablePodMonitor: true}
    extraSecret: from-another-app
`
	}
	for file, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	}
	return kubeAidDir, liveDir
}

// renderDrill renders the drill's folder with a stand-in for kubeseal, and returns what was sealed.
func renderDrill(t *testing.T) (live *config.GeneralConfig, plan drillPlan, clusterDir string, sealed map[string]string) {
	t.Helper()
	live = useDrillConfig(t)
	plan = testDrillPlan(t, live)
	kubeAidDir, liveDir := writeLiveFolder(t)
	databases, err := drillDatabases(plan, live, kubeAidDir, liveDir)
	require.NoError(t, err)

	origSeal := sealDrillSecretFn
	t.Cleanup(func() { sealDrillSecretFn = origSeal })
	sealed = map[string]string{}
	clusterDir = filepath.Join(t.TempDir(), "k8s", testDrill)
	sealDrillSecretFn = func(_ context.Context, file string, plaintext []byte) error {
		name, err := filepath.Rel(clusterDir, file)
		require.NoError(t, err)
		sealed[name] = string(plaintext)
		return os.WriteFile(file, []byte("kind: SealedSecret\nmetadata:\n  name: sealed\n"), 0o600)
	}

	config.ParsedGeneralConfig = drillConfig(live, plan)
	config.ParsedSecretsConfig = &config.SecretsConfig{Hetzner: &config.HetznerCredentials{APIToken: "live-token"}}
	run := &drillRun{plan: plan, live: live, databases: databases}
	require.NoError(t, run.render(t.Context(), clusterDir))
	return live, plan, clusterDir, sealed
}

func TestDrillFilesAreIsolated(t *testing.T) {
	live, plan, clusterDir, sealed := renderDrill(t)
	require.NoError(t, checkDrillFiles(clusterDir, plan, live))

	// Independent of checkDrillFiles: the raw text, and every app's sources.
	apps := 0
	require.NoError(t, filepath.WalkDir(clusterDir, func(file string, entry fs.DirEntry, err error) error {
		require.NoError(t, err)
		if entry.IsDir() {
			return nil
		}
		content, err := os.ReadFile(file) //nolint:gosec // The test wrote this folder.
		require.NoError(t, err)
		text := string(content)
		assert.NotContains(t, text, "example.com", file)
		assert.NotContains(t, text, "demo-velero", file)
		assert.NotContains(t, text, "demo-sealed-secrets", file)
		assert.NotContains(t, text, "k8s/demo-cluster/", file)
		assert.NotContains(t, text, "live-token", file)
		if !strings.HasSuffix(file, "object-store.yaml") {
			assert.NotContains(t, text, testBackupsBucket, file)
		}
		if filepath.Base(filepath.Dir(file)) != "templates" {
			return nil
		}

		apps++
		assert.NotContains(t, text, "targetRevision: HEAD", file)
		assert.NotContains(t, text, "automated", file)
		spec := subMap(t, readYAML(t, file), "spec")
		sources, _ := spec["sources"].([]any)
		if source, ok := spec["source"]; ok {
			sources = append(sources, source)
		}
		require.NotEmpty(t, sources, file)
		fromDrill := false
		for _, each := range sources {
			source, _ := each.(map[string]any)
			if source["repoURL"] != live.Forks.KubeaidConfigFork.URL {
				continue
			}
			fromDrill = true
			assert.Equal(t, testDrillBranch, source["targetRevision"], file)
			if sourcePath, ok := source["path"].(string); ok {
				assert.True(t, strings.HasPrefix(sourcePath, "k8s/"+testDrill+"/"), "%s reads %s", file, sourcePath)
			}
		}
		assert.True(t, fromDrill, file)
		return nil
	}))
	assert.Equal(t, 11, apps, "9 shared apps and one per database: no Keycloak, NetBird, Traefik, Velero or monitoring")

	assert.Contains(t, sealed["databases/keycloak/backup-creds.yaml"], "read-only-id")
	for name, plaintext := range sealed {
		assert.NotContains(t, plaintext, "test-secret", "%s has the live bucket keys", name)
	}
	assert.NotContains(t, sealed, "sealed-secrets/kube-system/cloud-credentials.yaml")
}

func TestDrillDatabaseFiles(t *testing.T) {
	_, _, clusterDir, _ := renderDrill(t)

	postgres := subMap(t, subMap(t, readYAML(t, filepath.Join(clusterDir, "argocd-apps/values-drill-keycloak.yaml")), "global"), "postgresql")
	assert.Equal(t, "20Gi", postgres["size"], "the live folder's size wins over the chart's")
	assert.Equal(t, "keycloak", postgres["database"])
	assert.InDelta(t, 1, postgres["instances"], 0)
	assert.Equal(t, map[string]any{"enabled": false}, postgres["backups"])
	assert.Equal(t, map[string]any{"enabled": false}, postgres["logicalbackup"])
	assert.Equal(t, true, subMap(t, postgres, "recover")["enabled"])
	assert.EqualValues(t, 2, subMap(t, postgres, "recover")["revision"])
	assert.NotContains(t, postgres, "extraSecret")

	store := readYAML(t, filepath.Join(clusterDir, "databases/keycloak/object-store.yaml"))
	assert.Equal(t, "keycloak-pgsql-backups", subMap(t, store, "metadata")["name"])
	assert.Equal(t, "s3://demo-backups/cnpg/keycloak", subMap(t, subMap(t, store, "spec"), "configuration")["destinationPath"])
	assert.NotContains(t, subMap(t, store, "spec"), "retentionPolicy")
}

func TestDrillConfigLeavesTheLiveOneAlone(t *testing.T) {
	live := useDrillConfig(t)
	before, err := yaml.Marshal(live)
	require.NoError(t, err)
	drill := drillConfig(live, testDrillPlan(t, live))

	assert.Equal(t, testDrill, drill.Cluster.Name)
	assert.Equal(t, constants.ClusterTypeWorkload, drill.Cluster.Type)
	assert.Equal(t, 1, int(drill.Cloud.Hetzner.ControlPlane.HCloud.Replicas))
	assert.Empty(t, drill.Cloud.Hetzner.ControlPlane.HCloud.LoadBalancer.Endpoint)
	assert.Empty(t, liveHostnames(drill))
	assert.Nil(t, drill.Cloud.DisasterRecovery)
	assert.Nil(t, drill.Obmondo)

	drill.Cloud.Hetzner.SSHKeyPair.Name = "another"
	drill.Cloud.Hetzner.ControlPlane.HCloud.MachineType = "cax41"
	drill.Cluster.APIServer.ExtraArgs["v"] = "5"
	after, err := yaml.Marshal(live)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

func TestCheckDrillFilesRefuses(t *testing.T) {
	testCases := []struct{ name, file, old, new, want string }{
		{"an app on the default branch", "argocd-apps/templates/cert-manager.yaml", "targetRevision: " + testDrillBranch, "targetRevision: HEAD", "not the drill's branch"},
		{"an app from the live folder", "argocd-apps/templates/secrets.yaml", "k8s/" + testDrill, "k8s/demo-cluster", "live cluster's folder"},
		{"another chart", "argocd-apps/templates/drill-keycloak.yaml", "argocd-helm-charts/kubeaid-addons", "argocd-helm-charts/velero", "installs argocd-helm-charts/velero"},
		{"another repo", "argocd-apps/templates/drill-keycloak.yaml", "https://github.com/Obmondo/KubeAid", "https://example.net/x", "reads the repo"},
		{"backups on", "argocd-apps/values-drill-keycloak.yaml", "backups:\n      enabled: false", "backups:\n      enabled: true", "backs up the database"},
		{"dumps on", "argocd-apps/values-drill-keycloak.yaml", "logicalbackup:\n      enabled: false", "logicalbackup:\n      enabled: true", "dumps the database"},
		{"a retention policy", "databases/keycloak/object-store.yaml", "spec:", "spec:\n  retentionPolicy: 1d", "sets spec.retentionPolicy"},
		{"the live cluster's name", "argocd-apps/values-capi-cluster.yaml", "clusterName: " + testDrill, "clusterName: demo-cluster", "doesn't name the cluster"},
		{"a live hostname", "argocd-apps/values-argocd.yaml", "---", "---\nhost: keycloak.example.com", "live hostname keycloak.example.com"},
		{"alerts", "argocd-apps/values-cloudnative-pg.yaml", "podMonitorEnabled: false", "podMonitorEnabled: true", "sets up alerts"},
		{"unlabelled volumes", "argocd-apps/values-hcloud-csi-driver.yaml", drillVolumeLabel, "other", "doesn't label the volumes"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			live, plan, clusterDir, _ := renderDrill(t)
			file := filepath.Join(clusterDir, testCase.file)
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Contains(t, string(content), testCase.old)
			require.NoError(t, os.WriteFile(file, []byte(strings.Replace(string(content), testCase.old, testCase.new, 1)), 0o600)) //nolint:gosec // The test wrote this folder.

			require.ErrorContains(t, checkDrillFiles(clusterDir, plan, live), testCase.want)
		})
	}

	live, plan, clusterDir, _ := renderDrill(t)
	require.NoError(t, os.WriteFile(filepath.Join(clusterDir, "argocd-apps/values-velero.yaml"), []byte("a: b\n"), 0o600))
	require.ErrorContains(t, checkDrillFiles(clusterDir, plan, live), "isn't a file a drill writes")
}

func TestDrillNames(t *testing.T) {
	assert.Equal(t, testDrill, defaultDrillName("demo-cluster"))
	long := defaultDrillName("a-cluster-with-a-very-long-name")
	assert.LessOrEqual(t, len(long), maxDrillNameLength)
	require.NoError(t, checkDrillName(long, "a-cluster-with-a-very-long-name"))

	require.NoError(t, checkDrillName("demo-cluster-2", "demo-cluster"))
	for _, name := range []string{"", "demo-cluster", "demo", "Demo", "-demo", "demo-", "a b", strings.Repeat("a", 28)} {
		require.Error(t, checkDrillName(name, "demo-cluster"), name)
	}
}

// setUpDrill answers every screen, and records what a drill does instead of doing it.
func setUpDrill(t *testing.T) (messages *[]string, provider *fakeDrillCloud, steps *[]string, liveHome string) {
	t.Helper()
	messages, _ = setUpRecoverTest(t, constants.CloudProviderHetzner)
	useDrillConfig(t)
	provider, steps, liveHome = &fakeDrillCloud{}, &[]string{}, t.TempDir()

	origOutputs := []*string{
		&constants.OutputsDirectory, &constants.OutputLogsDirectory, &constants.OutputPathMainClusterKubeconfig,
		&constants.OutputPathManagementClusterHostKubeconfig, &constants.OutputPathManagementClusterContainerKubeconfig,
		&constants.OutputPathJWKSDocument, &constants.OutputPathKnownHostsFile,
	}
	for _, variable := range origOutputs {
		value := *variable
		t.Cleanup(func() { *variable = value })
	}
	constants.OutputsDirectory = liveHome

	origCloud, origEnv, origProvision := drillCloudFn, createDevEnvFn, provisionAndSetupMainClusterFn
	origRestore, origPrepare, origAuth := restoreDrillDatabasesFn, prepareDrillFilesFn, gitAuthMethodFn
	origDelete, origInventory, origTerminal := deleteRemoteBranchFn, takeDatabaseInventoryFn, stdinIsTerminal
	origName, origKeys, origLive, origStart := askDrillName, askDrillBucketKeys, askToUseLiveKeys, askToStartDrill
	origCheck, origRestorePoint := checkDrillBucketKeys, askDatabaseRestore
	origAll, origKeyCheck := askAllToLatest, checkArgoCDKeyReadOnlyFn
	t.Cleanup(func() {
		drillCloudFn, createDevEnvFn, provisionAndSetupMainClusterFn = origCloud, origEnv, origProvision
		restoreDrillDatabasesFn, prepareDrillFilesFn, gitAuthMethodFn = origRestore, origPrepare, origAuth
		deleteRemoteBranchFn, takeDatabaseInventoryFn, stdinIsTerminal = origDelete, origInventory, origTerminal
		askDrillName, askDrillBucketKeys, askToUseLiveKeys, askToStartDrill = origName, origKeys, origLive, origStart
		checkDrillBucketKeys, askDatabaseRestore = origCheck, origRestorePoint
		askAllToLatest, checkArgoCDKeyReadOnlyFn = origAll, origKeyCheck
	})
	step := func(name string) { *steps = append(*steps, name) }

	drillCloudFn = func() (drillCloud, error) { return provider, nil }
	stdinIsTerminal = func() bool { return true }
	askDrillName = func(live string) (string, error) { return defaultDrillName(live), nil }
	takeDatabaseInventoryFn = func(context.Context) ([]databaseInventory, error) {
		return []databaseInventory{restorableInventory(t)}, nil
	}
	askAllToLatest = func([]databaseInventory) (bool, error) { return true, nil }
	askDatabaseRestore = func(databaseInventory, int, int) (databaseRestore, error) {
		t.Fatal("asked about one database")
		return databaseRestore{}, nil
	}
	checkArgoCDKeyReadOnlyFn = func(context.Context) string { return "" }
	askDrillBucketKeys = func() (*config.S3Credentials, error) {
		return &config.S3Credentials{AccessKeyID: "read-only-id", SecretAccessKey: "read-only-secret"}, nil
	}
	askToUseLiveKeys = func(string) error { t.Fatal("asked for the live keys"); return nil }
	checkDrillBucketKeys = func(context.Context, drillPlan) error { return nil }
	askToStartDrill = func(string) (bool, error) { return true, nil }
	gitAuthMethodFn = func(context.Context) (transport.AuthMethod, error) { return nil, nil }
	prepareDrillFilesFn = func(run *drillRun, _ context.Context, _ transport.AuthMethod) error {
		run.home.record.Branch = run.plan.Branch
		step("prepare")
		return run.home.save()
	}
	createDevEnvFn = func(_ context.Context, args *CreateDevEnvArgs) {
		assert.Equal(t, testDrill, config.ParsedGeneralConfig.Cluster.Name, "nothing is created before the switch")
		assert.True(t, strings.HasPrefix(constants.OutputPathMainClusterKubeconfig, filepath.Join(liveHome, "drills", testDrill)))
		assert.NotNil(t, args.Drill)
		assert.True(t, args.SkipMonitoringSetup)
		step("k3d " + args.ManagementClusterName)
	}
	provisionAndSetupMainClusterFn = func(_ context.Context, args ProvisionAndSetupMainClusterArgs) {
		assert.True(t, args.SkipClusterctlMove)
		step("provision")
	}
	restoreDrillDatabasesFn = func(run *drillRun, _ context.Context) ([]drillResult, error) {
		step("restore")
		return []drillResult{{restore: run.plan.restores()[0], took: time.Minute}}, nil
	}
	k3dClusterExistsFn = func(context.Context, string) (bool, error) { return len(*steps) > 0, nil }
	deleteK3DClusterFn = func(_ context.Context, name string) error { step("delete k3d " + name); return nil }
	deleteRemoteBranchFn = func(_ context.Context, _, branch string, _ transport.AuthMethod) error {
		step("delete branch " + branch)
		return nil
	}
	removeAllFn = func(dir string) error {
		assert.Equal(t, filepath.Join(liveHome, "drills", testDrill), dir)
		return os.RemoveAll(dir)
	}
	return messages, provider, steps, liveHome
}

func TestRunDrill(t *testing.T) {
	messages, provider, steps, liveHome := setUpDrill(t)

	require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
	assert.Equal(t, []string{
		"prepare", "k3d mgmt-" + testDrill, "provision", "restore",
		"delete k3d mgmt-" + testDrill, "delete branch " + testDrillBranch,
	}, *steps)
	assert.Equal(t, []string{testDrill}, provider.keys)
	assert.Equal(t, []string{testDrill + " beside demo-cluster"}, provider.deletes)
	assert.NoDirExists(t, filepath.Join(liveHome, "drills", testDrill))
}

func TestCancelledDrillCreatesNothing(t *testing.T) {
	testCases := []struct {
		name   string
		cancel func(provider *fakeDrillCloud)
	}{
		{"at the name", func(*fakeDrillCloud) { askDrillName = func(string) (string, error) { return "", huh.ErrUserAborted } }},
		{"at the latest point", func(*fakeDrillCloud) {
			askAllToLatest = func([]databaseInventory) (bool, error) { return false, huh.ErrUserAborted }
		}},
		{"at a database's restore point", func(*fakeDrillCloud) {
			askAllToLatest = func([]databaseInventory) (bool, error) { return false, nil }
			askDatabaseRestore = func(databaseInventory, int, int) (databaseRestore, error) {
				return databaseRestore{}, huh.ErrUserAborted
			}
		}},
		{"ArgoCD's key can push", func(*fakeDrillCloud) {
			checkArgoCDKeyReadOnlyFn = func(context.Context) string { return "ArgoCD's deploy key can push." }
			askDrillName = func(string) (string, error) { t.Fatal("asked before the key check"); return "", nil }
		}},
		{"at the keys", func(*fakeDrillCloud) {
			askDrillBucketKeys = func() (*config.S3Credentials, error) { return nil, huh.ErrUserAborted }
		}},
		{"at the live keys", func(*fakeDrillCloud) {
			askDrillBucketKeys = func() (*config.S3Credentials, error) { return nil, nil }
			askToUseLiveKeys = func(string) error { return huh.ErrUserAborted }
		}},
		{"at the confirm", func(*fakeDrillCloud) { askToStartDrill = func(string) (bool, error) { return false, nil } }},
		{"a taken name", func(provider *fakeDrillCloud) { provider.taken = []string{"network " + testDrill} }},
		{"no database has a backup", func(*fakeDrillCloud) {
			takeDatabaseInventoryFn = func(context.Context) ([]databaseInventory, error) {
				return []databaseInventory{databaseWithoutBackup()}, nil
			}
		}},
		{"every database left out", func(*fakeDrillCloud) {
			askAllToLatest = func([]databaseInventory) (bool, error) { return false, nil }
			askDatabaseRestore = func(inventory databaseInventory, _, _ int) (databaseRestore, error) {
				assert.True(t, inventory.LeaveOut)
				return newDatabaseRestore(inventory, restoreEmpty), nil
			}
		}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			messages, provider, steps, liveHome := setUpDrill(t)
			live := config.ParsedGeneralConfig
			origCancelled := drillCancelledFn
			t.Cleanup(func() { drillCancelledFn = origCancelled })
			drillCancelledFn = func() { exitFn() }
			*messages = append(*messages, "cancelled")
			testCase.cancel(provider)

			runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) })
			assert.Empty(t, *steps)
			assert.Empty(t, provider.keys)
			assert.Empty(t, provider.deletes)
			assert.NoDirExists(t, filepath.Join(liveHome, "drills"))
			assert.Same(t, live, config.ParsedGeneralConfig)
		})
	}
}

// Recover's own cleanup would delete the live cluster's folder and k3d cluster, and its Ctrl+C would
// end the run before the drill's cleanup asks.
func TestRecoverClusterLeavesADrillToCleanUp(t *testing.T) {
	messages, _, steps, _ := setUpDrill(t)
	require.NoError(t, os.MkdirAll(constants.TempDirectory, 0o700))
	workspace := constants.TempDirectory
	savedInterrupt, savedDevEnv := onInterruptFn, createDevEnvFn
	t.Cleanup(func() { onInterruptFn, createDevEnvFn = savedInterrupt, savedDevEnv })
	listening := 0
	onInterruptFn = func(func()) func() {
		listening++
		return func() { listening-- }
	}
	createDevEnvFn = func(ctx context.Context, args *CreateDevEnvArgs) {
		assert.Equal(t, 1, listening, "only the drill listens for Ctrl+C")
		savedDevEnv(ctx, args)
	}

	require.Empty(t, runStopping(t, messages, func() {
		RecoverCluster(t.Context(), RecoverClusterArgs{Kind: string(recoverKindDrill), Yes: true})
	}))
	assert.Zero(t, listening)
	assert.Contains(t, *steps, "restore")
	assert.Contains(t, *steps, "delete k3d mgmt-"+testDrill)
	for _, step := range *steps {
		if strings.HasPrefix(step, "delete k3d") {
			assert.Equal(t, "delete k3d mgmt-"+testDrill, step)
		}
	}
	assert.DirExists(t, workspace, "the live cluster's folder stays")
}

func TestDrillRefusals(t *testing.T) {
	testCases := []struct {
		name, want string
		change     func(args *drillArgs)
	}{
		{"bare metal", "only Hetzner cloud", func(*drillArgs) {
			config.ParsedGeneralConfig.Cloud.Hetzner.Mode = constants.HetznerModeBareMetal
		}},
		{"a workload cluster", "VPN cluster", func(*drillArgs) { config.ParsedGeneralConfig.Cluster.Type = constants.ClusterTypeWorkload }},
		{"no backups", "no database backups", func(*drillArgs) { config.ParsedGeneralConfig.Cloud.DisasterRecovery = nil }},
		{"an old KubeAid", "42.1.0 or newer", func(*drillArgs) { config.ParsedGeneralConfig.Forks.KubeaidFork.Version = "42.0.0" }},
		{"an unknown KubeAid", "42.1.0 or newer", func(*drillArgs) { config.ParsedGeneralConfig.Forks.KubeaidFork.Version = "main" }},
		{"no terminal", "no terminal", func(*drillArgs) { stdinIsTerminal = func() bool { return false } }},
		{"a k3d name", "management-cluster-name", func(args *drillArgs) { args.managementClusterName = "x" }},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			messages, _, steps, _ := setUpDrill(t)
			args := drillArgs{yes: true}
			testCase.change(&args)
			assert.Contains(t, runStopping(t, messages, func() { runDrill(t.Context(), args) }), testCase.want)
			assert.Empty(t, *steps)
		})
	}
}

func TestFailedDrillOffersCleanupAndTheNextRunFinishesIt(t *testing.T) {
	messages, provider, steps, liveHome := setUpDrill(t)
	provider.err = errors.New("Hetzner is down")

	assert.Contains(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }), "Hetzner is down")
	assert.FileExists(t, filepath.Join(liveHome, "drills", testDrill, "drill.yaml"), "what's left stays on record")

	// The next run is a new process: it has the live cluster's config and outputs again.
	provider.err, *steps = nil, []string{"earlier run"}
	useDrillConfig(t)
	constants.OutputsDirectory = liveHome
	askDrillName = func(string) (string, error) { t.Fatal("started a second drill"); return "", nil }
	require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
	assert.Len(t, provider.deletes, 2)
	assert.NoDirExists(t, filepath.Join(liveHome, "drills", testDrill))
}

func TestDrillCleanupDeletesNothingWhenK3dStays(t *testing.T) {
	_, provider, steps, liveHome := setUpDrill(t)
	home, err := createDrillHome(liveHome, drillPlan{Name: testDrill, Live: "demo-cluster"})
	require.NoError(t, err)
	*steps = append(*steps, "k3d runs")
	deleteK3DClusterFn = func(context.Context, string) error { return errors.New("docker is stuck") }

	err = newDrillCleanup(home, provider, consent{}).delete(t.Context())
	require.ErrorContains(t, err, "Nothing on Hetzner was deleted")
	assert.Empty(t, provider.deletes)
}

func TestDrillRecordsThatDontFitAreRefused(t *testing.T) {
	for name, record := range map[string]drillRecord{
		"the live cluster":  {Name: "demo-cluster", Live: "demo-cluster"},
		"another folder":    {Name: "other", Live: "demo-cluster"},
		"no live cluster":   {Name: testDrill},
		"a prefix of live":  {Name: "demo", Live: "demo-cluster"},
		"no name of itself": {Live: "demo-cluster"},
	} {
		liveHome := t.TempDir()
		folder := record.Name
		if name == "another folder" || folder == "" {
			folder = testDrill
		}
		home := drillHome{dir: filepath.Join(liveHome, "drills", folder), record: record}
		require.NoError(t, os.MkdirAll(home.dir, 0o750))
		require.NoError(t, home.save())
		_, err := findDrillHomes(liveHome)
		require.Error(t, err, name)
	}
}

func cnpgCluster(instance, bootstrap, phase string, ready int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"name": instance + "-pgsql", "namespace": constants.NamespaceKeycloak},
		"spec":     map[string]any{"bootstrap": map[string]any{bootstrap: map[string]any{"source": "x"}}},
		"status":   map[string]any{"phase": phase, "readyInstances": ready},
	}}
}

func TestWaitForDrillDatabases(t *testing.T) {
	origInterval := drillDatabasePollInterval
	t.Cleanup(func() { drillDatabasePollInterval = origInterval })
	drillDatabasePollInterval = time.Millisecond

	wait := func(cluster client.Object) drillResult {
		builder := fake.NewClientBuilder().WithScheme(runtime.NewScheme())
		if cluster != nil {
			builder = builder.WithObjects(cluster)
		}
		results := []drillResult{{restore: newDatabaseRestore(restorableInventory(t), restoreLatest)}}
		require.NoError(t, waitForDrillDatabases(t.Context(), builder.Build(), results, []time.Time{time.Now()}, 5*time.Millisecond))
		return results[0]
	}

	assert.Empty(t, wait(cnpgCluster("keycloak", "recovery", cnpgHealthyPhase, 1)).problem)
	assert.Contains(t, wait(cnpgCluster("keycloak", "initdb", cnpgHealthyPhase, 1)).problem, "doesn't start from a backup")
	assert.Contains(t, wait(cnpgCluster("keycloak", "recovery", "Setting up primary", 0)).problem, "Setting up primary")
	assert.Contains(t, wait(nil).problem, "couldn't read its Cluster")
}

// drillInventories is both databases as a drill asks about them, NetBird without a backup.
func drillInventories(t *testing.T) []databaseInventory {
	t.Helper()
	inventories := []databaseInventory{restorableInventory(t), databaseWithoutBackup()}
	for i := range inventories {
		inventories[i].LeaveOut = true
	}
	return inventories
}

func TestDrillRestorePointScreens(t *testing.T) {
	inventories, now := drillInventories(t), mustUTC(t, "2026-12-23T10:43:00Z")

	assert.Equal(t, "  netbird     no backup: left out", latestPointLines(inventories, now)[2])

	var choice latestChoice
	question := focusedView(latestQuestion(inventories, &choice))
	assert.Contains(t, question, "Restore what has a backup to its latest point?")
	assert.Contains(t, question, "> Yes, and leave the rest out")

	var picked restorePoint
	list := focusedView(restorePointQuestion(inventories[0], now, &picked))
	assert.Contains(t, list, "> Latest          23 Dec 10:41")
	assert.Contains(t, list, "  Leave out       don't test this one")

	assert.Equal(t, "left out", newDatabaseRestore(inventories[0], restoreEmpty).describe())
	for _, screen := range []string{question, list} {
		assert.NotContains(t, screen, "empty")
		assert.NotContains(t, screen, "lost")
		t.Log("\n" + screen)
	}
	t.Log("\n" + strings.Join(latestPointLines(inventories, now), "\n"))
}

func TestDrillPlanBox(t *testing.T) {
	live := useDrillConfig(t)
	plan := testDrillPlan(t, live)
	box := ui.RenderBox("Drill plan", ui.Accent, drillPlanLines(plan)...)
	assert.Equal(t, `╭──────────────────────────────────────────────────────────╮
│ Drill plan                                               │
│                                                          │
│ Copy       demo-cluster-drill                            │
│ Live       demo-cluster keeps running, unchanged         │
│ KEYCLOAK   latest, 23 Dec 10:41 UTC                      │
│ NETBIRD    latest, 23 Dec 10:41 UTC                      │
│                                                          │
│ Creates    2 servers, 1 load balancer, 2 disks           │
│ Costs      Hetzner bills them until you delete the drill │
│ Off        apps, backups, DNS, certificates, alerts      │
│ Holds      the live Hetzner token                        │
│ Open       its API is on the internet, behind login,     │
│            and it holds a copy of the live data          │
╰──────────────────────────────────────────────────────────╯`, box)

	plan.liveKeys = true
	plan.Databases[1] = newDatabaseRestore(drillInventories(t)[1], restoreEmpty)
	box = ui.RenderBox("Drill plan", ui.Accent, drillPlanLines(plan)...)
	assert.Contains(t, box, "NETBIRD    left out ")
	assert.Contains(t, box, "2 servers, 1 load balancer, 1 disk ")
	assert.Contains(t, box, "the live Hetzner token and the live bucket keys")
	assert.LessOrEqual(t, lipgloss.Width(box), 68)
	t.Log("\n" + box)
}

func TestDrillResultBox(t *testing.T) {
	live := useDrillConfig(t)
	plan := testDrillPlan(t, live)
	keycloak := drillResult{restore: plan.Databases[0], took: 4 * time.Minute}
	netBird := drillResult{restore: plan.Databases[1], took: 190 * time.Second}
	broken := drillResult{restore: plan.Databases[1], problem: "not ready after 2h: Setting up primary"}
	one := plan
	one.Databases = []databaseRestore{plan.Databases[0], newDatabaseRestore(drillInventories(t)[1], restoreEmpty)}

	testCases := []struct {
		name    string
		plan    drillPlan
		results []drillResult
		ending  drillEnding
		want    []string
	}{
		{"both", plan, []drillResult{keycloak, netBird}, drillRestored, []string{
			"✓ The backups restore", "KEYCLOAK   came back in 4m 0s", "NETBIRD    came back in 3m 10s",
			"Postgres started from both backups. The rows aren't", "checked: look at them before you delete the drill.",
		}},
		{"one, the other left out", one, []drillResult{keycloak}, drillRestored, []string{
			"✓ The backup restores", "NETBIRD    left out, not tested", "Postgres started from the backup.",
		}},
		{"one of two", plan, []drillResult{keycloak, broken}, drillPartlyRestored, []string{
			"✗ 1 of 2 databases didn't come back", "KEYCLOAK   came back in 4m 0s", "NETBIRD    didn't come back ", "not ready after 2h: Setting up primary",
			"Postgres started from keycloak's backup only.", "Find out what went wrong",
		}},
		{"none", one, []drillResult{{restore: plan.Databases[0], problem: broken.problem}}, drillPartlyRestored, []string{
			"✗ The database didn't come back", "Find out what went wrong",
		}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			box := ui.RenderBox(drillResultTitle(testCase.results), drillResultColour(testCase.results), drillResultLines(testCase.plan, testCase.results)...)
			t.Log("\n" + box)
			for _, want := range testCase.want {
				assert.Contains(t, box, want)
			}
			if len(failedDatabases(testCase.results)) > 0 {
				assert.NotContains(t, box, "✓")
			}
			assert.LessOrEqual(t, lipgloss.Width(box), 68)
			assert.Equal(t, testCase.ending, endingOf(testCase.results))
		})
	}
}

func TestDrillDeleteQuestionDefault(t *testing.T) {
	for ending, wantYes := range map[drillEnding]bool{drillStopped: false, drillPartlyRestored: false, drillRestored: true} {
		var asked deletionPrompt
		cleanup := newDrillCleanup(drillHome{record: drillRecord{Name: testDrill, Live: "demo-cluster"}}, &fakeDrillCloud{},
			consent{terminal: true, ask: func(prompt deletionPrompt) (bool, error) {
				asked = prompt
				return false, nil
			}})
		require.NoError(t, cleanup.offerToDelete(t.Context(), ending))
		assert.Equal(t, "Delete the drill cluster now?", asked.question)
		assert.Equal(t, wantYes, asked.defaultYes, "ending %d", ending)
	}
}

func TestArgoCDKeyMustBeReadOnly(t *testing.T) {
	useDrillConfig(t)
	origTemp, origKnownHosts := constants.TempDirectory, constants.OutputPathKnownHostsFile
	origAuth, origRead, origPush := gitAuthMethodFn, argoCDDeployKeyReadAccessFn, checkCanPushFn
	t.Cleanup(func() {
		constants.TempDirectory, constants.OutputPathKnownHostsFile = origTemp, origKnownHosts
		gitAuthMethodFn, argoCDDeployKeyReadAccessFn, checkCanPushFn = origAuth, origRead, origPush
	})
	workspace := filepath.Join(t.TempDir(), "workspace")
	constants.UseTemporaryDirectory(workspace)
	var scratch string
	gitAuthMethodFn = func(context.Context) (transport.AuthMethod, error) {
		scratch = constants.TempDirectory
		return nil, os.WriteFile(constants.OutputPathKnownHostsFile, nil, 0o600)
	}
	argoCDDeployKeyReadAccessFn = func(context.Context) (transport.AuthMethod, error) { return nil, nil }

	check := func(pushErr error) string {
		checkCanPushFn = func(context.Context, string, transport.AuthMethod) error { return pushErr }
		return checkArgoCDKeyReadOnly(t.Context())
	}
	assert.Empty(t, check(errors.New("the key you are authenticating with has been marked as read only")))
	assert.Contains(t, check(nil), "write access off")
	assert.Contains(t, check(context.DeadlineExceeded), "Couldn't tell whether")
	assert.Contains(t, check(context.Canceled), "Couldn't tell whether")
	assert.Contains(t, check(errors.New("ssh: handshake failed: EOF")), "Couldn't tell whether")

	config.ParsedGeneralConfig.Git.SSHKeyPairConfig = &config.SSHKeyPairConfig{PrivateKeyFilePath: "/keys/push", PublicKey: "ssh-ed25519 AAAA"}
	config.ParsedGeneralConfig.Cluster.ArgoCD.DeployKeys.KubeaidConfig.PublicKey = "ssh-ed25519 AAAA"
	assert.Contains(t, check(nil), "make a separate push key first")

	// A private KubeAid fork's own key counts too.
	origKeyAuth := deployKeyAuthFn
	t.Cleanup(func() { deployKeyAuthFn = origKeyAuth })
	deployKeyAuthFn = func(*config.SSHKeyPairConfig) (transport.AuthMethod, error) { return nil, nil }
	config.ParsedGeneralConfig.Forks.KubeaidFork.URL = "git@git.example.com:demo-org/kubeaid.git"
	config.ParsedGeneralConfig.Cluster.ArgoCD.DeployKeys.Kubeaid = &config.SSHKeyPairConfig{PrivateKeyFilePath: "/keys/kubeaid"}
	checkCanPushFn = func(_ context.Context, repoURL string, _ transport.AuthMethod) error {
		if strings.HasSuffix(repoURL, "/kubeaid.git") {
			return nil
		}
		return errors.New("the key you are authenticating with has been marked as read only")
	}
	assert.Contains(t, checkArgoCDKeyReadOnly(t.Context()), "/keys/kubeaid can push to git@git.example.com:demo-org/kubeaid.git")

	assert.NoDirExists(t, workspace, "the check leaves nothing in the live cluster's workspace")
	assert.NoDirExists(t, scratch)
	assert.Equal(t, workspace, constants.TempDirectory)
}

func TestDrillQuestionsFit(t *testing.T) {
	var typed, typedID, typedKey string
	name := testDrill
	questions := append([]huh.Field{drillNameQuestion("demo-cluster", &name), liveKeysQuestion("demo-cluster", &typed)},
		drillKeysQuestions(&typedID, &typedKey)...)
	for _, question := range questions {
		question.Focus()
		for line := range strings.SplitSeq(question.View(), "\n") {
			assert.LessOrEqual(t, lipgloss.Width(line), 68, line)
		}
	}
	record := drillRecord{Name: testDrill, Live: "demo-cluster"}
	assert.LessOrEqual(t, lipgloss.Width(ui.RenderBox("Drill", ui.Accent, drillLeftLines(record, "mgmt-"+testDrill)...)), 68)
}
