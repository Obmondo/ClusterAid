// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"helm.sh/helm/v3/pkg/chartutil"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils"
	gitUtils "github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/templates"
)

// drillTemplateNames are the only templates a drill renders. An app that isn't here isn't in the copy.
var drillTemplateNames = []string{
	"argocd-apps/Chart.yaml",
	"argocd-apps/templates/root.yaml.tmpl",
	"argocd-apps/templates/argocd.yaml.tmpl",
	"argocd-apps/values-argocd.yaml.tmpl",
	"argocd-apps/templates/cert-manager.yaml.tmpl",
	"argocd-apps/values-cert-manager.yaml.tmpl",
	"argocd-apps/templates/sealed-secrets.yaml.tmpl",
	"argocd-apps/values-sealed-secrets.yaml.tmpl",
	"argocd-apps/templates/secrets.yaml.tmpl",
	"argocd-apps/templates/cluster-api-operator.yaml.tmpl",
	"argocd-apps/values-cluster-api-operator.yaml.tmpl",
	"argocd-apps/templates/capi-cluster.yaml.tmpl",
	"argocd-apps/values-capi-cluster.yaml.tmpl",
	"argocd-apps/templates/hcloud-csi-driver.yaml.tmpl",
	"argocd-apps/values-hcloud-csi-driver.yaml.tmpl",
	"argocd-apps/templates/cloudnative-pg.yaml.tmpl",
}

// drillSecretTemplateNames leaves out kube-system/cloud-credentials: Cluster API writes that Secret
// itself, with the ID of the drill's own network.
var drillSecretTemplateNames = []string{
	"sealed-secrets/argocd/repo-kubeaid-config.yaml.tmpl",
	"sealed-secrets/capi-cluster/cloud-credentials.yaml.tmpl",
}

// drillPostgresKeys are the settings of a live database its copy gets. Whatever else the live values
// set, such as a second instance to replicate to or a Secret from another app, stays out.
var drillPostgresKeys = []string{
	"imageName", "database", "owner", "size", "resources", "disableCpuLimit", "parameters", "podSecurityContext",
}

const drillDatabasesFolder = "databases"

// drillDatabase is one database the drill restores.
type drillDatabase struct {
	restore databaseRestore
	backups DatabaseBackupValues
	values  map[string]any
}

func (d drillDatabase) appName() string { return "drill-" + d.restore.Instance }

// Tests replace these.
var (
	sealDrillSecretFn    = kubernetes.SealIfPlaintextChanged
	cloneKubeAidConfigFn = func(ctx context.Context, auth transport.AuthMethod) {
		_ = gitUtils.CloneRepo(ctx, config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL, auth)
	}
)

// prepareFiles checks git access and reads what the databases need from the live folder and KubeAid's
// charts. It changes nothing on the git host, unlike bootstrap's checks, which add and restrict deploy
// keys there.
func (r *drillRun) prepareFiles(ctx context.Context, auth transport.AuthMethod) error {
	bar := progress.FromCtx(ctx)

	if err := pushKeyAccessFn(ctx, auth); err != nil {
		return err
	}
	bar.Substep("clusteraid can push to kubeaid-config")

	if err := r.checkBranchIsFree(ctx, auth); err != nil {
		return err
	}

	cloneAndCheckKubeAidFn(ctx, auth, true, false)
	cloneKubeAidConfigFn(ctx, auth)
	if _, err := os.Stat(utils.GetClusterDir()); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("kubeaid-config already has a folder k8s/%s. Pick another name for the drill", r.plan.Name)
	}

	liveDir := path.Join(utils.GetKubeAidConfigDir(), "k8s", r.live.Forks.KubeaidConfigFork.Directory)
	var err error
	if r.databases, err = drillDatabases(r.plan, r.live, utils.GetKubeAidDir(), liveDir); err != nil {
		return err
	}
	bar.Substep("Read the databases' settings")
	return nil
}

func (r *drillRun) checkBranchIsFree(ctx context.Context, auth transport.AuthMethod) error {
	exists, err := remoteBranchExistsFn(ctx, r.live.Forks.KubeaidConfigFork.URL, r.plan.Branch, auth)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("kubeaid-config already has a branch %s, which this drill didn't make. "+
			"Delete it or pick another name for the drill", r.plan.Branch)
	}
	return nil
}

// drillDatabases builds each restored database's chart values: the app chart's defaults, then what the
// live folder sets, then the drill's own settings.
func drillDatabases(plan drillPlan, live *config.GeneralConfig, kubeAidDir, liveDir string) ([]drillDatabase, error) {
	backups := live.Cloud.DisasterRecovery.DatabaseBackups
	var databases []drillDatabase
	for _, restore := range plan.restores() {
		valuesFile := appValuesFile(restore.database)
		app := strings.TrimSuffix(strings.TrimPrefix(path.Base(valuesFile), "values-"), ".yaml")
		defaults, err := readPostgresValues(path.Join(kubeAidDir, "argocd-helm-charts", app, "values.yaml"))
		if err != nil {
			return nil, err
		}
		set, err := readPostgresValues(path.Join(liveDir, valuesFile))
		if err != nil {
			return nil, err
		}
		values, err := drillPostgresValues(restore, chartutil.CoalesceTables(set, defaults))
		if err != nil {
			return nil, err
		}
		databases = append(databases, drillDatabase{
			restore: restore,
			values:  values,
			backups: DatabaseBackupValues{
				Instance:        restore.Instance,
				Endpoint:        backups.Endpoint,
				Bucket:          backups.BucketName,
				AccessKeyID:     plan.keys.AccessKeyID,
				SecretAccessKey: plan.keys.SecretAccessKey,
			},
		})
	}
	return databases, nil
}

func readPostgresValues(file string) (map[string]any, error) {
	content, err := os.ReadFile(file) //nolint:gosec // In the drill's own clones, at a fixed name.
	if err != nil {
		return nil, fmt.Errorf("reading a database's settings: %w", err)
	}
	values, err := chartutil.ReadValues(content)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", file, err)
	}
	postgres, err := values.Table("global.postgresql")
	if err != nil {
		return nil, fmt.Errorf("%s has no global.postgresql", file)
	}
	return postgres, nil
}

func drillPostgresValues(restore databaseRestore, live map[string]any) (map[string]any, error) {
	if live["instanceName"] != restore.Instance {
		return nil, fmt.Errorf("the live values name the %s database %v, so its backups may be elsewhere",
			restore.Instance, live["instanceName"])
	}

	recovery := map[string]any{"enabled": true, "revision": restore.FromRevision}
	if restore.TargetTime != nil {
		recovery["targetTime"] = restore.TargetTime.UTC().Format(time.RFC3339)
	}
	postgres := map[string]any{
		"enabled":      true,
		"instanceName": restore.Instance,
		"instances":    1,
		"recover":      recovery,
		// With backups off the chart gives the Cluster no WAL archiver and no scheduled backup. The
		// restore reads the drill's own ObjectStore.
		"backups":       map[string]any{"enabled": false},
		"logicalbackup": map[string]any{"enabled": false},
		"monitoring":    map[string]any{"enablePodMonitor": false},
	}
	for _, key := range drillPostgresKeys {
		if value, ok := live[key]; ok {
			postgres[key] = value
		}
	}
	return map[string]any{"global": map[string]any{"postgresql": postgres}}, nil
}

// publish puts the drill's files on its own branch, once: the management and the drill cluster share
// them. It never opens a pull request, so nothing reaches the default branch.
func (r *drillRun) publish(ctx context.Context, auth transport.AuthMethod) error {
	if r.published {
		return nil
	}
	bar := progress.FromCtx(ctx)
	forks := config.ParsedGeneralConfig.Forks.KubeaidConfigFork
	if forks.Directory != r.plan.Name {
		return fmt.Errorf("the drill's folder is k8s/%s, not its own", forks.Directory)
	}

	repo, err := goGit.PlainOpen(utils.GetKubeAidConfigDir())
	if err != nil {
		return fmt.Errorf("opening the kubeaid-config clone: %w", err)
	}
	workTree, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("getting the kubeaid-config worktree: %w", err)
	}
	defaultBranch := gitUtils.GetDefaultBranchName(ctx, auth, repo)
	if r.plan.Branch == defaultBranch {
		return fmt.Errorf("the drill's branch %s is the default branch", r.plan.Branch)
	}
	if err := r.checkBranchIsFree(ctx, auth); err != nil {
		return err
	}
	gitUtils.CreateAndCheckoutToBranch(ctx, repo, r.plan.Branch, workTree, auth)

	if err := r.render(ctx, utils.GetClusterDir()); err != nil {
		return err
	}
	if err := checkDrillFiles(utils.GetClusterDir(), r.plan, r.live); err != nil {
		return fmt.Errorf("the drill's files aren't isolated from %s, so they weren't pushed: %w", r.plan.Live, err)
	}
	bar.Substep("Rendered the drill's files, isolated from " + r.plan.Live)

	r.home.record.Branch = r.plan.Branch
	if err := r.home.save(); err != nil {
		return fmt.Errorf("recording the drill's branch: %w", err)
	}
	if err := gitUtils.CommitFolderToNewBranch(ctx, repo, path.Join("k8s", r.plan.Name), r.plan.Branch,
		fmt.Sprintf("(cluster/%s) : drill of %s, never merged", r.plan.Name, r.plan.Live), auth); err != nil {
		return err
	}
	bar.Substep("Pushed branch " + r.plan.Branch)
	r.published = true
	return nil
}

// render writes the drill's folder: the templates it shares with bootstrap, edited to follow the
// drill's branch, then an app per database.
func (r *drillRun) render(ctx context.Context, clusterDir string) error {
	values := getTemplateValues(ctx)
	for _, name := range drillTemplateNames {
		file := path.Join(clusterDir, strings.TrimSuffix(name, ".tmpl"))
		createFileFromTemplate(ctx, file, name, values)
		if path.Dir(name) != "argocd-apps/templates" {
			continue
		}
		content, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		content = []byte(strings.ReplaceAll(string(content), "targetRevision: HEAD", "targetRevision: "+r.plan.Branch))
		if err := os.WriteFile(file, content, 0o600); err != nil { //nolint:gosec // In the drill's own clone, at a fixed name.
			return err
		}
	}

	for file, expression := range map[string]string{
		"templates/secrets.yaml": "del(.spec.syncPolicy.automated)",
		// Volumes are named pvc-<uid>, so the cleanup finds the drill's by this label.
		"values-hcloud-csi-driver.yaml": fmt.Sprintf(".hcloud-csi.controller.volumeExtraLabels = {%q: %q}", drillVolumeLabel, r.plan.Name),
	} {
		if err := yqEdit(ctx, path.Join(clusterDir, "argocd-apps", file), expression); err != nil {
			return err
		}
	}
	// No Prometheus runs in the copy, so its kinds don't exist there.
	if err := writeYAML(path.Join(clusterDir, "argocd-apps/values-cloudnative-pg.yaml"), map[string]any{
		"cloudnative-pg": map[string]any{"monitoring": map[string]any{
			"podMonitorEnabled": false,
			"prometheusRule":    map[string]any{"enabled": false},
		}},
	}); err != nil {
		return err
	}

	secretNames := drillSecretTemplateNames
	if config.ParsedGeneralConfig.Cluster.ArgoCD.DeployKeys.Kubeaid != nil {
		secretNames = append([]string{constants.KubeaidDeployKeySecretTemplateName}, secretNames...)
	}
	for _, name := range secretNames {
		plaintext := templates.ParseAndExecuteTemplate(ctx, &KubeaidConfigFileTemplates, path.Join("templates", name), values)
		if err := sealDrillSecret(ctx, path.Join(clusterDir, strings.TrimSuffix(name, ".tmpl")), plaintext); err != nil {
			return err
		}
	}

	for _, database := range r.databases {
		if err := r.renderDatabase(ctx, clusterDir, database); err != nil {
			return err
		}
	}
	return nil
}

// renderDatabase writes an app that has kubeaid-addons' Cluster, and beside it the ObjectStore and the
// bucket keys the restore reads with. They sync first.
func (r *drillRun) renderDatabase(ctx context.Context, clusterDir string, database drillDatabase) error {
	instance := database.restore.Instance
	valuesFile := "argocd-apps/values-" + database.appName() + ".yaml"
	folder := path.Join(drillDatabasesFolder, instance)
	drillFolder := path.Join("k8s", r.plan.Name)
	forks := config.ParsedGeneralConfig.Forks
	syncFirst := map[string]any{"argocd.argoproj.io/sync-wave": "-1"}

	if err := writeYAML(path.Join(clusterDir, valuesFile), database.values); err != nil {
		return err
	}
	if err := writeYAML(path.Join(clusterDir, "argocd-apps/templates", database.appName()+".yaml"), map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name":      database.appName(),
			"namespace": constants.NamespaceArgoCD,
			"labels": map[string]any{
				"kubeaid.io/version":    forks.KubeaidFork.Version,
				"kubeaid.io/managed-by": "kubeaid",
			},
		},
		"spec": map[string]any{
			"project":     constants.ArgoCDProjectKubeAid,
			"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": database.restore.database.namespace},
			"sources": []any{
				map[string]any{
					"repoURL": forks.KubeaidFork.URL, "path": "argocd-helm-charts/kubeaid-addons", "targetRevision": forks.KubeaidFork.Version,
					"helm": map[string]any{"valueFiles": []any{"$values/" + path.Join(drillFolder, valuesFile)}},
				},
				map[string]any{"repoURL": forks.KubeaidConfigFork.URL, "targetRevision": r.plan.Branch, "ref": "values"},
				map[string]any{"repoURL": forks.KubeaidConfigFork.URL, "targetRevision": r.plan.Branch, "path": path.Join(drillFolder, folder)},
			},
			"syncPolicy": map[string]any{"syncOptions": []any{"CreateNamespace=true"}},
		},
	}); err != nil {
		return err
	}

	// The names kubeaid-addons' recovery refers to. Without a retentionPolicy, nothing expires a backup.
	credentials := instance + "-pgsql-backup-creds"
	configuration := map[string]any{
		"destinationPath": database.backups.DestinationPath(),
		"s3Credentials": map[string]any{
			"accessKeyId":     map[string]any{"name": credentials, "key": "ACCESS_KEY_ID"},
			"secretAccessKey": map[string]any{"name": credentials, "key": "ACCESS_SECRET_KEY"},
		},
		"wal": map[string]any{"compression": "gzip", "encryption": "AES256", "maxParallel": 8},
	}
	if database.backups.Endpoint != "" {
		configuration["endpointURL"] = database.backups.Endpoint
	}
	if err := writeYAML(path.Join(clusterDir, folder, "object-store.yaml"), map[string]any{
		"apiVersion": "barmancloud.cnpg.io/v1",
		"kind":       "ObjectStore",
		"metadata":   map[string]any{"name": instance + "-pgsql-backups", "annotations": syncFirst},
		"spec":       map[string]any{"configuration": configuration},
	}); err != nil {
		return err
	}

	plaintext, err := yaml.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": credentials, "namespace": database.restore.database.namespace},
		"type":       "Opaque",
		"stringData": map[string]any{
			"ACCESS_KEY_ID":     database.backups.AccessKeyID,
			"ACCESS_SECRET_KEY": database.backups.SecretAccessKey,
		},
	})
	if err != nil {
		return err
	}
	sealed := path.Join(clusterDir, folder, "backup-creds.yaml")
	if err := sealDrillSecret(ctx, sealed, plaintext); err != nil {
		return err
	}
	return yqEdit(ctx, sealed, `.metadata.annotations."argocd.argoproj.io/sync-wave" = "-1"`)
}

func sealDrillSecret(ctx context.Context, file string, plaintext []byte) error {
	if err := utils.CreateIntermediateDirsForFile(file); err != nil {
		return err
	}
	if err := sealDrillSecretFn(ctx, file, plaintext); err != nil {
		return fmt.Errorf("sealing %s: %w", filepath.Base(file), err)
	}
	return nil
}

func writeYAML(file string, value map[string]any) error {
	content, err := yaml.Marshal(value)
	if err != nil {
		return err
	}
	if err := utils.CreateIntermediateDirsForFile(file); err != nil {
		return err
	}
	return os.WriteFile(file, content, 0o600)
}
