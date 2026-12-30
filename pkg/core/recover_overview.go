// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"os"
	"path"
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

	// dumps are the databases that are loaded from a dump or a snapshot.
	dumps []dumpRestore

	// unrestored are the cluster's other databases.
	unrestored []unrestoredDatabase

	// inBuckets are the apps whose data is still in a bucket of their own, and unread the ones whose
	// charts couldn't be read.
	inBuckets []string
	unread    []string

	// oldServersOff is set when the provider's API says that no server of the old cluster runs.
	oldServersOff bool

	// reinstalled counts the bare-metal servers the rebuild installs again, or is empty without any.
	// bareMetal names the ones this run stops first: none when an earlier run did.
	reinstalled string
	bareMetal   bareMetalServers

	// settingsMerged is set when an earlier run merged the recovery settings.
	settingsMerged bool

	// volumes is set when a Velero backup is restored, and disks is what came back from it.
	volumes bool
	disks   kubernetes.RestoredDisks

	// velero is how the new cluster's Velero is set up, backups are the ones it can restore, the newest
	// first, and expiring counts the ones left out because they expire.
	velero   veleroSettings
	backups  []kubernetes.VeleroBackup
	expiring int
}

const engineMariaDB = "MariaDB"

// unrestoredDatabase is a database whose data recover doesn't bring back.
type unrestoredDatabase struct {
	name, engine string
	// backedUp is set when the database has backups of its own, which the operator can restore, and
	// backups says where, if it's known.
	backedUp bool
	backups  string
	// unreadable is set when recover could restore the database, but couldn't read its backups.
	unreadable bool
	// why says what keeps recover from restoring its backups, or that there are none yet.
	why string
}

func (d unrestoredDatabase) label() string {
	if strings.EqualFold(d.name, d.engine) {
		return ""
	}
	return d.engine + ": "
}

// restoreText says what becomes of the database.
func (d unrestoredDatabase) restoreText() string {
	switch {
	case d.unreadable:
		return d.label() + "its backups can't be read, restore it yourself"
	case d.backedUp:
		text := d.label() + "planned, restore it yourself for now"
		if d.engine == engineOpenSearch {
			text = d.label() + "planned, restore its snapshot yourself for now"
		}
		if d.why != "" {
			text += ": " + d.why
		}
		return text
	case d.why != "":
		return d.label() + d.why
	}
	return d.label() + "no backup, it starts empty"
}

// clusterFolder is what the cluster's folder in kubeaid-config says about the rebuild.
type clusterFolder struct {
	servers       string
	bareMetal     bareMetalLayout
	data          foundData
	sealedSecrets []sealedSecretsV1Aplha1.SealedSecret
	velero        veleroSettings
}

// readClusterFolderFn reads the cluster's folder in kubeaid-config. Tests replace it.
var readClusterFolderFn = func(ctx context.Context) (clusterFolder, error) {
	auth, err := gitAuthMethodFn(ctx)
	if err != nil {
		return clusterFolder{}, fmt.Errorf("setting up git: %w", err)
	}
	_ = git.CloneRepo(ctx, config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL, auth)
	// The check bootstrap would do later, done while nothing has changed yet.
	cloneAndCheckKubeAidFn(ctx, auth, true, true)
	data, err := findData(ctx, clusterAppRepos())
	if err != nil {
		return clusterFolder{}, err
	}
	data.unrestored = append(databasesWithoutBackups(), data.unrestored...)
	sealedSecrets, err := kubernetes.ReadSealedSecrets(utils.GetClusterDir())
	if err != nil {
		return clusterFolder{}, fmt.Errorf("reading the SealedSecrets: %w", err)
	}
	folder := clusterFolder{servers: newServers(utils.GetClusterDir()), data: data, sealedSecrets: sealedSecrets}
	if folder.velero, err = readVeleroSettings(utils.GetClusterDir()); err != nil {
		return clusterFolder{}, err
	}
	if config.UsingHetznerBareMetal() {
		folder.bareMetal, err = readBareMetalLayout(utils.GetClusterDir())
	}
	return folder, err
}

func newRecoveryScope(
	keyBackups []kubernetes.SealedSecretsKeyBackup, databases []databaseInventory, folder clusterFolder,
) recoveryScope {
	var dumps []dumpRestore
	for _, dump := range folder.data.dumps {
		dumps = append(dumps, dumpRestore{dumpedDatabase: dump})
	}
	return recoveryScope{
		dumps:         dumps,
		servers:       folder.servers,
		keysTaken:     newestKeyBackup(keyBackups),
		databases:     databases,
		unrestored:    folder.data.unrestored,
		inBuckets:     folder.data.inBuckets,
		unread:        folder.data.unread,
		oldServersOff: oldClusterChecked() && !config.UsingHetznerBareMetal(),
		reinstalled:   reinstalledServers(),
		volumes:       veleroEnabled() && config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackups.BucketName != "",
		velero:        folder.velero,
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
	var smallest, largest uint
	for _, group := range groups {
		smallest += group.MinSize
		largest += group.MaxSize
	}
	workers := pluralize(int(smallest), "worker") //nolint:gosec // A node group's size.
	if largest > smallest {
		workers = fmt.Sprintf("%d to %d workers", smallest, largest)
	}

	// AWS runs an EKS cluster's control plane.
	if config.EKSEnabled() && largest > 0 {
		return workers
	}
	if controlPlane == 0 {
		return ""
	}
	servers := fmt.Sprintf("%d control plane", controlPlane)
	if largest == 0 {
		return servers
	}
	return servers + ", " + workers
}

// databasesWithoutBackups lists the databases ClusterAid sets up when general.yaml sets no backups.
func databasesWithoutBackups() []unrestoredDatabase {
	var found []unrestoredDatabase
	for _, database := range clusterDatabases() {
		if !slices.Contains(backedUpDatabases(), database) {
			found = append(found, unrestoredDatabase{name: database.instance, engine: enginePostgres})
		}
	}
	return found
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
	var parts []string
	if s.servers != "" {
		parts = append(parts, "new: "+s.servers)
	}
	if s.reinstalled != "" {
		parts = append(parts, "reinstalled: "+s.reinstalled)
	}
	if len(parts) == 0 {
		return "new ones"
	}
	return strings.Join(parts, "; ")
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
	if len(s.bareMetal.all()) > 0 {
		rows = append(rows, scopeRow{"Old cluster", "its bare-metal servers are stopped once you confirm"})
	}
	rows = append(rows, []scopeRow{
		{"Servers", s.serversText()},
		{"Apps", "from kubeaid-config in git"},
		{"Secrets", keys},
	}...)
	for _, database := range s.databases {
		text := ui.Warning("✗ no backup to restore: it starts empty")
		if len(database.BaseBackups) > 0 && !kubeAidRestoresToAPoint() {
			text = ui.Warning("✗ this KubeAid can't restore its backups: it starts empty")
		}
		if database.restoresFromBackups() {
			text = "from its backups, up to " + shortTime(database.Latest) + " UTC"
			if database.Gap {
				text += ", where the gap starts"
			}
		}
		rows = append(rows, scopeRow{database.instance, text})
	}
	for _, dump := range s.dumps {
		listed := unrestoredDatabase{name: dump.name, engine: dump.engine}
		from := "from its newest " + dump.backup() + ", " + shortTime(dump.taken) + " UTC"
		if s.volumes && listed.onVeleroDisk() {
			from = "its disk from Velero, or " + strings.TrimPrefix(from, "from ") + ", if that's empty"
		}
		rows = append(rows, scopeRow{dump.name, listed.label() + from})
	}
	for _, database := range s.unrestored {
		text := database.restoreText()
		if s.volumes && database.onVeleroDisk() && !database.backedUp {
			text = database.label() + "only what the Velero backup holds"
		}
		rows = append(rows, scopeRow{database.name, ui.Warning("✗ " + text)})
	}
	for _, app := range s.inBuckets {
		rows = append(rows, scopeRow{app, "its logs are still in its own bucket"})
	}
	if len(s.unread) > 0 {
		rows = append(rows, scopeRow{"Not checked", ui.Warning("✗ " + strings.Join(s.unread, ", ") + ": couldn't read their charts")})
	}
	disks := scopeRow{"Other disks", ui.Warning("✗ no backup: they start empty")}
	if s.volumes {
		disks.text = "from a Velero backup"
	}
	if s.volumes && len(s.backups) > 0 {
		disks.text += ", up to " + shortTime(s.backups[0].Taken) + " UTC"
	}
	return renderRows(append(rows, disks), "  ", width)
}

// lossRows says what's gone after the recovery.
func (s recoveryScope) lossRows(plan recoveryPlan, now time.Time) []scopeRow {
	var rows []scopeRow
	if len(s.bareMetal.reinstalled) > 0 {
		rows = append(rows, scopeRow{"Server disks", "everything. Every disk is wiped on " + serverNames(s.bareMetal.reinstalled)})
	}
	for _, restore := range plan.Databases {
		rows = append(rows, scopeRow{restore.Instance, restore.goneAfterRebuild(now)})
	}
	for _, dump := range s.dumps {
		text := fmt.Sprintf("changes after %s UTC (%s)", exactTime(dump.taken), ago(now.Sub(dump.taken)))
		if s.volumes && dump.engine == engineMariaDB {
			text = "changes after the Velero backup, or its newest dump"
		}
		rows = append(rows, scopeRow{dump.name, text})
	}
	for _, database := range s.unrestored {
		text := "everything"
		if s.volumes && database.onVeleroDisk() {
			text = "what the Velero backup doesn't hold"
		}
		if database.backedUp || database.unreadable {
			text += ", until you restore its backup yourself"
		}
		rows = append(rows, scopeRow{database.name, text})
	}
	return append(append(rows, s.lossRow(plan, now)), s.fileCopyRows(plan)...)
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
	if len(s.bareMetal.reinstalled) > 0 {
		steps = append(steps, "The bare-metal servers are restarted into Hetzner's rescue system, and their disks wiped")
	}
	if len(s.bareMetal.retired) > 0 {
		steps = append(steps, "The replaced servers are restarted into it too, but keep their disks: "+
			serverNames(s.bareMetal.retired)+". Cancel or wipe them: another restart would bring the old cluster back")
	}
	commits := plan.hasSettings() || s.reinstalled != ""
	if commits && !s.settingsMerged {
		steps = append(steps, merge+"the recovery settings")
	}
	created := "New servers are created"
	if s.reinstalled != "" {
		created = "The servers are installed"
	}
	steps = append(steps, created+", and their network and storage checked")
	steps = append(steps, merge+"the cluster's address, if it changed")
	if s.volumes {
		steps = append(steps, s.diskStep(plan))
	}
	steps = append(steps, "You update DNS, if the ingress IP changed")
	apps := "The apps start"
	restores := slices.ContainsFunc(plan.Databases, func(restore databaseRestore) bool { return restore.Restore != restoreEmpty })
	switch {
	case restores || len(s.dumps) > 0:
		apps += ", and the databases are restored"
	case len(plan.Databases) > 0:
		apps += ", with empty databases"
	}
	steps = append(steps, apps)
	if !commits {
		return steps
	}
	return append(steps, merge+"the normal settings again")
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
