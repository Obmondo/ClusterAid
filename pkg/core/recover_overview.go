// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// recoveryScope is what a disaster recovery brings back, and what it can't.
type recoveryScope struct {
	// servers counts the new servers, or is empty when kubeaid-config doesn't say.
	servers string

	// keysTaken is when the newest sealed-secrets key backup was written, or zero when unknown.
	keysTaken time.Time

	// secrets is whether the backed-up keys open the SealedSecrets.
	secrets secretsCheck

	// databases are the ones recover restores.
	databases []databaseInventory

	// unrestored are the cluster's other databases.
	unrestored []unrestoredDatabase

	// oldServersOff is set when the provider's API says that no server of the old cluster runs.
	oldServersOff bool

	// settingsMerged is set when an earlier run merged the recovery settings.
	settingsMerged bool

	// volumes is set when the newest Velero backup is restored.
	volumes bool
}

// unrestoredDatabase is a database whose data recover doesn't bring back.
type unrestoredDatabase struct {
	name, engine string
	// backedUp is set when the database has backups of its own, which the operator can restore.
	backedUp bool
}

// clusterFolder is what the cluster's folder in kubeaid-config says about the rebuild.
type clusterFolder struct {
	servers       string
	unrestored    []unrestoredDatabase
	sealedSecrets []sealedSecretsV1Aplha1.SealedSecret
}

// readClusterFolderFn reads the cluster's folder in kubeaid-config. Tests replace it.
var readClusterFolderFn = func(ctx context.Context) (clusterFolder, error) {
	auth, err := gitAuthMethodFn(ctx)
	if err != nil {
		return clusterFolder{}, fmt.Errorf("setting up git: %w", err)
	}
	_ = git.CloneRepo(ctx, config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL, auth)
	unrestored, err := unrestoredDatabasesIn(utils.GetClusterDir())
	if err != nil {
		return clusterFolder{}, err
	}
	sealedSecrets, err := kubernetes.ReadSealedSecrets(utils.GetClusterDir())
	if err != nil {
		return clusterFolder{}, fmt.Errorf("reading the SealedSecrets: %w", err)
	}
	return clusterFolder{
		servers: newServers(utils.GetClusterDir()), unrestored: unrestored, sealedSecrets: sealedSecrets,
	}, nil
}

func newRecoveryScope(
	keyBackups []kubernetes.SealedSecretsKeyBackup, databases []databaseInventory, folder clusterFolder,
) recoveryScope {
	return recoveryScope{
		servers:       folder.servers,
		keysTaken:     newestKeyBackup(keyBackups),
		databases:     databases,
		unrestored:    folder.unrestored,
		oldServersOff: globals.CloudProviderName == constants.CloudProviderHetzner,
		volumes:       veleroEnabled() && config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackupsBucketName != "",
	}
}

// newServers counts the servers the rebuild creates, such as "3 control plane, 2 to 5 workers". The
// new cluster is made from the cluster's folder in kubeaid-config, whatever general.yaml says. It's
// empty when the count isn't there.
func newServers(clusterDir string) string {
	contents, err := os.ReadFile(path.Join(clusterDir, "argocd-apps", "values-capi-cluster.yaml"))
	if err != nil {
		return ""
	}

	type nodeGroups []struct {
		MinSize uint `yaml:"minSize"`
		MaxSize uint `yaml:"maxSize"`
	}
	type cluster struct {
		ControlPlane struct {
			Replicas uint `yaml:"replicas"`
		} `yaml:"controlPlane"`
		NodeGroups nodeGroups `yaml:"nodeGroups"`
	}
	var values struct {
		AWS     cluster `yaml:"aws"`
		Azure   cluster `yaml:"azure"`
		Hetzner struct {
			ControlPlane struct {
				HCloud struct {
					Replicas uint `yaml:"replicas"`
				} `yaml:"hcloud"`
			} `yaml:"controlPlane"`
			NodeGroups struct {
				HCloud nodeGroups `yaml:"hcloud"`
			} `yaml:"nodeGroups"`
		} `yaml:"hetzner"`
	}
	if err := yaml.Unmarshal(contents, &values); err != nil {
		return ""
	}

	var controlPlane uint
	var groups nodeGroups
	switch globals.CloudProviderName {
	case constants.CloudProviderHetzner:
		controlPlane, groups = values.Hetzner.ControlPlane.HCloud.Replicas, values.Hetzner.NodeGroups.HCloud
	case constants.CloudProviderAWS:
		controlPlane, groups = values.AWS.ControlPlane.Replicas, values.AWS.NodeGroups
	case constants.CloudProviderAzure:
		controlPlane, groups = values.Azure.ControlPlane.Replicas, values.Azure.NodeGroups
	}
	if controlPlane == 0 {
		return ""
	}
	var smallest, largest uint
	for _, group := range groups {
		smallest += group.MinSize
		largest += group.MaxSize
	}

	servers := fmt.Sprintf("%d control plane", controlPlane)
	switch {
	case largest == 0:
		return servers
	case largest > smallest:
		return fmt.Sprintf("%s, %d to %d workers", servers, smallest, largest)
	case smallest == 1:
		return servers + ", 1 worker"
	}
	return fmt.Sprintf("%s, %d workers", servers, smallest)
}

// unrestoredDatabasesIn lists the databases the values files in the cluster's kubeaid-config folder
// set up through kubeaid-addons, without the ones recover restores.
func unrestoredDatabasesIn(clusterDir string) ([]unrestoredDatabase, error) {
	files, err := filepath.Glob(path.Join(clusterDir, "argocd-apps", "values*.y*ml"))
	if err != nil {
		return nil, fmt.Errorf("listing the values files: %w", err)
	}

	// Their Postgres is known from general.yaml, whatever its values file says.
	known := clusterDatabases()

	var found []unrestoredDatabase
	for _, database := range known {
		if !slices.Contains(backedUpDatabases(), database) {
			found = append(found, unrestoredDatabase{name: database.instance, engine: "Postgres"})
		}
	}
	for _, file := range files {
		contents, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", filepath.Base(file), err)
		}
		var values map[string]any
		if err := yaml.Unmarshal(contents, &values); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", filepath.Base(file), err)
		}

		isKnown := slices.ContainsFunc(known, func(database backedUpDatabase) bool {
			return path.Base(appValuesFile(database)) == filepath.Base(file)
		})
		if !isKnown {
			found = append(found, databasesInValues(values, "Postgres", "postgresql", "backups", "logicalbackup")...)
		}
		found = append(found, databasesInValues(values, "MariaDB", "mariadb", "backup")...)
		found = append(found, databasesInValues(values, "MongoDB", "mongodb", "logicalbackup")...)
	}
	return found, nil
}

// databasesInValues reads one engine's settings under global: the database there, and each of its
// instances. Values are the operator's own, so what doesn't look like kubeaid-addons' is skipped.
func databasesInValues(values map[string]any, engine, key string, backupKeys ...string) []unrestoredDatabase {
	settings := subValues(subValues(values, "global"), key)
	all := []map[string]any{settings}
	instances, _ := settings["instances"].([]any)
	for _, instance := range instances {
		if instance, ok := instance.(map[string]any); ok {
			all = append(all, instance)
		}
	}

	var found []unrestoredDatabase
	for _, database := range all {
		backedUp := slices.ContainsFunc(backupKeys, func(key string) bool { return switchedOn(subValues(database, key)) })
		if !switchedOn(database) && !backedUp {
			continue
		}
		name, _ := database["instanceName"].(string)
		if name == "" {
			name = "(unnamed)"
		}
		found = append(found, unrestoredDatabase{name: name, engine: engine, backedUp: backedUp})
	}
	return found
}

func subValues(values map[string]any, key string) map[string]any {
	sub, _ := values[key].(map[string]any)
	return sub
}

func switchedOn(values map[string]any) bool {
	enabled, _ := values["enabled"].(bool)
	return enabled
}

// scopeRow is one line of the overview or the plan: a name, and what happens to it.
type scopeRow struct{ name, text string }

// renderRows lines the rows' texts up in a column, wrapped to width.
func renderRows(rows []scopeRow, indent string, width int) []string {
	nameWidth := 0
	for _, row := range rows {
		nameWidth = max(nameWidth, utf8.RuneCountInString(row.name))
	}
	var lines []string
	for _, row := range rows {
		lines = append(lines, ui.Hang(fmt.Sprintf("%s%-*s  ", indent, nameWidth, row.name), row.text, width))
	}
	return lines
}

func (s recoveryScope) serversText() string {
	if s.servers == "" {
		return "new ones"
	}
	return "new: " + s.servers
}

// overviewLines says where each part of the cluster comes back from.
func (s recoveryScope) overviewLines(width int) []string {
	keys := "from the sealed-secrets key backup"
	if !s.keysTaken.IsZero() {
		keys += ", " + shortTime(s.keysTaken) + " UTC"
	}

	var rows []scopeRow
	if s.oldServersOff {
		rows = append(rows, scopeRow{"Old cluster", "✓ no servers running"})
	}
	rows = append(rows, []scopeRow{
		{"Servers", s.serversText()},
		{"Apps", "from kubeaid-config in git"},
		{"Secrets", keys},
	}...)
	for _, database := range s.databases {
		text := ui.Warning("✗ no backup to restore: it starts empty")
		if database.Restorable() {
			text = "from its backups, up to " + shortTime(database.Latest) + " UTC"
			if database.Gap {
				text += ", where the gap starts"
			}
		}
		rows = append(rows, scopeRow{database.instance, text})
	}
	for _, database := range s.unrestored {
		text := "✗ " + database.engine + " without a backup of its own"
		if database.backedUp {
			text = "✗ " + database.engine + ": recover can't restore it yet"
		}
		rows = append(rows, scopeRow{database.name, ui.Warning(text)})
	}
	disks := scopeRow{"Other disks", ui.Warning("✗ no backup: they start empty")}
	if s.volumes {
		disks.text = "from the newest Velero backup"
	}
	return renderRows(append(rows, disks), "  ", width)
}

// lossRows says what's gone after the recovery.
func (s recoveryScope) lossRows(plan recoveryPlan, now time.Time) []scopeRow {
	var rows []scopeRow
	for _, restore := range plan.Databases {
		rows = append(rows, scopeRow{restore.Instance, restore.goneAfterRebuild(now)})
	}
	for _, database := range s.unrestored {
		text := "everything"
		if s.volumes {
			text = "what the Velero backup doesn't hold"
		}
		if database.backedUp {
			text += ", until you restore its backup yourself"
		}
		rows = append(rows, scopeRow{database.name, text})
	}
	if s.volumes {
		return append(rows, scopeRow{"Other disks", "changes after the newest Velero backup"})
	}
	return append(rows, scopeRow{"Other disks", "everything"})
}

// goneAfterRebuild is what a database misses in the rebuilt cluster.
func (r databaseRestore) goneAfterRebuild(now time.Time) string {
	point := r.latest
	switch r.Restore {
	case restoreAtTime:
		point = *r.TargetTime
	case restoreLatest:
	case restoreEmpty:
		return "everything: it starts empty"
	}
	if point.IsZero() {
		// A plan read back from kubeaid-config.
		return "changes after its latest point"
	}
	return fmt.Sprintf("changes after %s UTC (%s)", exactTime(point), ago(now.Sub(point)))
}

// steps is what the run does, and what it asks of the operator.
func (s recoveryScope) steps(plan recoveryPlan, skipPRWorkflow bool) []string {
	merge := "You merge a pull request with "
	if skipPRWorkflow {
		merge = "ClusterAid pushes a commit with "
	}

	var steps []string
	if len(plan.Databases) > 0 && !s.settingsMerged {
		steps = append(steps, merge+"the recovery settings")
	}
	steps = append(steps, "New servers are created")
	steps = append(steps, merge+"the cluster's address, if it changed")
	if s.volumes {
		steps = append(steps, "The disks are restored from the newest Velero backup")
	}
	steps = append(steps, "You update DNS, if the ingress IP changed")
	if len(plan.Databases) == 0 {
		return append(steps, "The apps start")
	}
	return append(steps, "The apps start, and the databases are restored", merge+"the normal settings again")
}

// planLines is the plan, as the box before the confirm shows it.
func (s recoveryScope) planLines(plan recoveryPlan, skipPRWorkflow bool, now time.Time, width int) []string {
	lines := append([]string{ui.Label("YOU LOSE")}, renderRows(s.lossRows(plan, now), "", width)...)
	lines = append(lines, "", ui.Label("WHAT HAPPENS"))
	for i, step := range s.steps(plan, skipPRWorkflow) {
		lines = append(lines, ui.Hang(fmt.Sprintf("%d. ", i+1), step, width))
	}
	return lines
}

// printOverview shows where everything comes back from, before the first question.
func (s recoveryScope) printOverview() {
	fmt.Println(ui.Heading("Rebuild "+config.ParsedGeneralConfig.Cluster.Name) + " from its backups\n")
	fmt.Println(strings.Join(s.overviewLines(ui.TerminalWidth()), "\n") + "\n")
}
