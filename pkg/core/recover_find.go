// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

const (
	enginePostgres   = "Postgres"
	engineMongoDB    = "MongoDB"
	engineOpenSearch = "OpenSearch"

	kindApplication = "Application"

	kindObjectStore = "ObjectStore"
)

// appDatabase says where the settings and the backups are of a database that belongs to an app
// ClusterAid doesn't set up itself. recovery-plan.yaml records it.
type appDatabase struct {
	App       string `yaml:"app"`
	Namespace string `yaml:"namespace"`
	// ValuesFile is the app's values file, from the cluster's folder.
	ValuesFile string `yaml:"valuesFile"`
	Endpoint   string `yaml:"endpoint,omitempty"`
	Bucket     string `yaml:"bucket"`
	// Folder holds the database's revision-N folders.
	Folder string `yaml:"folder"`
}

// foundDatabase is an app's Postgres that recover can restore, and the revision it backs up to.
type foundDatabase struct {
	backedUpDatabase
	revision int
}

// foundData is what the apps keep outside git, apart from the databases ClusterAid sets up itself.
type foundData struct {
	databases []foundDatabase
	// dumps are the databases that are loaded from a dump, and dumpFolders counts the backup jobs
	// that write to each folder.
	dumps       []dumpedDatabase
	dumpFolders map[string]int
	unrestored  []unrestoredDatabase
	// inBuckets are apps that keep their data in a bucket of their own.
	inBuckets []string
	// unread are apps whose charts couldn't be read.
	unread []string
}

// findData looks at the objects each app creates, whatever its chart is and wherever its values are.
func findData(ctx context.Context, repos appRepos) (foundData, error) {
	apps, err := clusterApps(ctx, repos)
	if err != nil {
		return foundData{}, err
	}

	var data foundData
	for i := range apps {
		app := &apps[i]
		if app.Name == "root" {
			continue
		}
		objects, err := appObjects(ctx, app, repos, "")
		if err != nil {
			slog.WarnContext(ctx, "Couldn't read what an app creates", slog.String("app", app.Name), logger.Error(err))
			data.unread = append(data.unread, app.Name)
			continue
		}
		if err := data.add(ctx, app, objects, repos); err != nil {
			return foundData{}, fmt.Errorf("looking for %s's databases: %w", app.Name, err)
		}
	}
	data.listShared()
	return data, nil
}

func (d *foundData) add(
	ctx context.Context, app *argoCDV1Alpha1.Application, objects []unstructured.Unstructured, repos appRepos,
) error {
	setUpByClusterAid := slices.ContainsFunc(clusterDatabases(), func(known backedUpDatabase) bool {
		return databaseApp(known) == app.Name
	})
	d.countDumpFolders(objects)
	for i := range objects {
		object := &objects[i]
		switch object.GetKind() + "." + object.GroupVersionKind().Group {
		case "Cluster.postgresql.cnpg.io":
			if setUpByClusterAid {
				continue
			}
			if err := d.addPostgres(ctx, app, object, objects, repos); err != nil {
				return err
			}
		case "MariaDB.k8s.mariadb.com":
			dump, why, backedUp := mariaDBDump(object, objects)
			if !backedUp {
				d.unrestored = append(d.unrestored, unrestoredDatabase{name: object.GetName(), engine: engineMariaDB})
				continue
			}
			d.addDump(app, object, object.GetName(), engineMariaDB, dump, why)
		case "MongoDBCommunity.mongodbcommunity.mongodb.com":
			pod := backupPodOf(objects, object.GetName()+"-backup")
			if pod == nil {
				d.unrestored = append(d.unrestored, unrestoredDatabase{name: object.GetName(), engine: engineMongoDB})
				continue
			}
			dump, why := mongoDump(object, pod)
			d.addDump(app, object, object.GetName(), engineMongoDB, dump, why)
		case "StatefulSet.apps":
			if object.GetLabels()["app.kubernetes.io/name"] == "opensearch" {
				d.addOpenSearch(app, object, objects)
			}
		case "ConfigMap.", "Secret.":
			if keepsLogsInBucket(object) && !slices.Contains(d.inBuckets, app.Name) {
				d.inBuckets = append(d.inBuckets, app.Name)
			}
		}
	}
	return nil
}

// addOpenSearch lists an app's OpenSearch once, however many StatefulSets it has.
func (d *foundData) addOpenSearch(
	app *argoCDV1Alpha1.Application, statefulSet *unstructured.Unstructured, objects []unstructured.Unstructured,
) {
	listed := slices.ContainsFunc(d.unrestored, func(database unrestoredDatabase) bool {
		return database.name == app.Name && database.engine == engineOpenSearch
	}) || slices.ContainsFunc(d.dumps, func(dump dumpedDatabase) bool {
		return dump.app == app.Name && dump.engine == engineOpenSearch
	})
	if listed {
		return
	}
	pod := backupPodOf(objects, openSearchBackupJob)
	if pod == nil {
		d.unrestored = append(d.unrestored, unrestoredDatabase{name: app.Name, engine: engineOpenSearch})
		return
	}
	dump, why := openSearchDump(statefulSet, objects, pod)
	d.addDump(app, statefulSet, app.Name, engineOpenSearch, dump, why)
}

func (d *foundData) addPostgres(
	ctx context.Context, app *argoCDV1Alpha1.Application, cluster *unstructured.Unstructured,
	objects []unstructured.Unstructured, repos appRepos,
) error {
	backups, backedUp := postgresBackups(cluster, objects)
	if pod := backupPodOf(objects, cluster.GetName()+"-logical-backup"); pod != nil && !backedUp {
		dump, why := postgresDump(cluster.GetName(), pod)
		d.addDump(app, cluster, strings.TrimSuffix(cluster.GetName(), "-pgsql"), enginePostgres, dump, why)
		return nil
	}
	listed := unrestoredDatabase{
		name: strings.TrimSuffix(cluster.GetName(), "-pgsql"), engine: enginePostgres,
		backedUp: backedUp, backups: backups.String(),
	}
	found := foundDatabase{backedUpDatabase: backedUpDatabase{instance: listed.name, namespace: cluster.GetNamespace()}}
	if found.namespace == "" {
		found.namespace = app.Spec.Destination.Namespace
	}
	valuesFile, inClusterDir := lastValuesFile(app, repos)
	revision, hasRevision := parseRevision(backups.server)
	if !backedUp || !inClusterDir || !hasRevision || backups.bucket == "" || cluster.GetName() != found.clusterName() {
		d.unrestored = append(d.unrestored, listed)
		return nil
	}

	restorable, err := takesRestoreSettings(ctx, app, cluster.GetName(), revision, repos)
	if err != nil {
		return err
	}
	if !restorable {
		d.unrestored = append(d.unrestored, listed)
		return nil
	}
	found.revision = revision
	found.appDatabase = appDatabase{
		App: app.Name, Namespace: found.namespace, ValuesFile: valuesFile,
		Endpoint: backups.endpoint, Bucket: backups.bucket, Folder: backups.folder,
	}
	d.databases = append(d.databases, found)
	return nil
}

// listShared only lists databases that share their name, which the plan and the report go by, or
// their values file: one's restore settings would change the other too.
func (d *foundData) listShared() {
	count := map[string]int{}
	for _, database := range clusterDatabases() {
		count[database.instance]++
	}
	inFile := map[string]int{}
	for _, database := range d.databases {
		count[database.instance]++
		inFile[database.ValuesFile]++
	}
	d.databases = slices.DeleteFunc(d.databases, func(database foundDatabase) bool {
		if count[database.instance] == 1 && inFile[database.ValuesFile] == 1 {
			return false
		}
		d.unrestored = append(d.unrestored, unrestoredDatabase{
			name: database.instance + " in " + database.namespace, engine: enginePostgres, backedUp: true,
			backups: "s3://" + path.Join(database.Bucket, database.Folder),
		})
		return true
	})
	d.listSharedDumps()
}

// postgresLocation is where a Postgres keeps its point-in-time backups.
type postgresLocation struct {
	endpoint, destination, server string
	bucket, folder                string
}

func (l postgresLocation) String() string {
	if l.destination == "" {
		return ""
	}
	return strings.TrimSuffix(l.destination, "/") + "/" + l.server
}

// postgresBackups reads a CNPG Cluster's backup settings: an ObjectStore for the barman-cloud
// plugin, or the older settings in the Cluster itself.
func postgresBackups(cluster *unstructured.Unstructured, objects []unstructured.Unstructured) (postgresLocation, bool) {
	store, _, _ := unstructured.NestedMap(cluster.Object, "spec", "backup", "barmanObjectStore")
	server, _, _ := unstructured.NestedString(store, "serverName")

	plugins, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "plugins")
	for _, plugin := range plugins {
		plugin, ok := plugin.(map[string]any)
		if !ok || plugin["name"] != barmanCloudPlugin || plugin["enabled"] == false {
			continue
		}
		name, _, _ := unstructured.NestedString(plugin, "parameters", "barmanObjectName")
		server, _, _ = unstructured.NestedString(plugin, "parameters", "serverName")
		store = objectStore(name, objects)
	}

	location := postgresLocation{server: server}
	location.endpoint, _, _ = unstructured.NestedString(store, "endpointURL")
	location.destination, _, _ = unstructured.NestedString(store, "destinationPath")
	if location.destination == "" {
		return postgresLocation{}, false
	}
	if location.server == "" {
		location.server = cluster.GetName()
	}
	if rest, isS3 := strings.CutPrefix(location.destination, "s3://"); isS3 {
		location.bucket, location.folder, _ = strings.Cut(strings.TrimSuffix(rest, "/"), "/")
	}
	return location, true
}

func objectStore(name string, objects []unstructured.Unstructured) map[string]any {
	for i := range objects {
		if objects[i].GetKind() == kindObjectStore && objects[i].GetName() == name {
			configuration, _, _ := unstructured.NestedMap(objects[i].Object, "spec", "configuration")
			return configuration
		}
	}
	return nil
}

func parseRevision(server string) (int, bool) {
	number, found := strings.CutPrefix(server, backupFolderPrefix)
	revision, err := strconv.Atoi(number)
	return revision, found && err == nil
}

// takesRestoreSettings renders the app with the settings a restore would commit, and reports whether
// its Postgres then restores: a chart that isn't built on kubeaid-addons ignores them.
func takesRestoreSettings(
	ctx context.Context, app *argoCDV1Alpha1.Application, cluster string, revision int, repos appRepos,
) (bool, error) {
	file, err := tempValuesFile(restoreProbeValues(revision))
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(file) }()

	objects, err := appObjects(ctx, app, repos, file)
	if err != nil {
		slog.InfoContext(ctx, "The app's chart refuses the restore settings", slog.String("app", app.Name), logger.Error(err))
		return false, nil
	}
	for i := range objects {
		if objects[i].GroupVersionKind() == cnpgClusterGVK && objects[i].GetName() == cluster {
			return checkRestoreSettings(&objects[i], databaseRestore{
				Restore: restoreLatest, FromRevision: revision, NewRevision: revision + 1,
			}) == nil, nil
		}
	}
	return false, nil
}

// restoreProbeValues are the settings takesRestoreSettings tries the chart with. targetTime: null
// drops one the values file has: a run that carries on finds the restore it planned there.
func restoreProbeValues(revision int) []byte {
	return fmt.Appendf(nil,
		"global: {postgresql: {revision: %d, recover: {enabled: true, revision: %d, targetTime: null}}}\n", revision+1, revision)
}

// lastValuesFile is the values file that wins over the app's others, when it's in the cluster's folder.
func lastValuesFile(app *argoCDV1Alpha1.Application, repos appRepos) (string, bool) {
	refs := map[string]string{}
	for _, source := range app.Spec.GetSources() {
		if dir, known := repos.dirOf(source.RepoURL); known && source.Ref != "" {
			refs["$"+source.Ref] = dir
		}
	}
	for _, source := range app.Spec.GetSources() {
		if source.Helm == nil || len(source.Helm.ValueFiles) == 0 {
			continue
		}
		dir, _ := repos.dirOf(source.RepoURL)
		files := source.Helm.ValueFiles
		file, err := valuesFilePath(files[len(files)-1], filepath.Join(dir, source.Path), dir, refs)
		if err != nil {
			return "", false
		}
		relative, err := filepath.Rel(repos.clusterDir, file)
		if err != nil || !filepath.IsLocal(relative) {
			return "", false
		}
		_, err = os.Stat(file)
		return relative, err == nil
	}
	return "", false
}

// keepsLogsInBucket reports whether the object is the config of a Loki that keeps its logs in a bucket.
func keepsLogsInBucket(object *unstructured.Unstructured) bool {
	if object.GetLabels()["app.kubernetes.io/name"] != "loki" {
		return false
	}
	data, _, _ := unstructured.NestedStringMap(object.Object, "data")
	for _, content := range data {
		for _, store := range []string{"s3", "gcs", "azure"} {
			if strings.Contains(content, "object_store: "+store) {
				return true
			}
		}
	}
	return false
}
