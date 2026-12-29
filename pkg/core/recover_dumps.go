// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	batchV1 "k8s.io/api/batch/v1"
	coreV1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
)

var (
	mongoDBGVK     = schema.GroupVersionKind{Group: "mongodbcommunity.mongodb.com", Version: "v1", Kind: "MongoDBCommunity"}
	statefulSetGVK = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}
)

// The images whose backups recover knows. Their scripts say what a backup is called and holds.
const (
	postgresDumpImage   = "postgres-logical-backup"
	mongoDumpImage      = "mongodb-backup"
	openSearchDumpImage = "opensearch-curator"
)

// usesPgDump is the only value with which the Postgres image makes a pg_dump.
const usesPgDump = "true"

const openSearchBackupJob = "opensearch-s3-snapshot-create"

// sharedDumpFolder is where kubeaid-addons before KubeAid 42.2.0 puts Postgres dumps when an app's values
// name no folder.
const sharedDumpFolder = "cnpg/logicalbackup/logical_backups/"

// errNoSnapshotRepository is a bucket that holds no OpenSearch snapshots.
var errNoSnapshotRepository = errors.New("the bucket holds no OpenSearch snapshots")

// dumpedDatabase is a database a rebuild loads from its newest dump or snapshot, with a Job made
// from its backup job.
type dumpedDatabase struct {
	name, engine, app, namespace string

	// kind and objectName are what runs the database.
	kind       schema.GroupVersionKind
	objectName string

	bucket backupsBucket
	region string
	folder string
	// parseName reads when a dump was taken from its name.
	parseName func(name string) (time.Time, bool)

	// backupPod is the pod of the backup job. The Job runs command in it, with env added.
	backupPod coreV1.PodTemplateSpec
	command   []string
	env       []coreV1.EnvVar

	// mariaDB is set when the mariadb-operator loads the dump, with a Restore instead of the Job.
	mariaDB *mariaDBBackup

	// key is the newest dump's place in the bucket, or the snapshot's name.
	key   string
	taken time.Time
	// before leaves out later dumps, when it's set.
	before time.Time
}

func (d dumpedDatabase) tooNew(taken time.Time) bool {
	return !d.before.IsZero() && taken.After(d.before)
}

func (d dumpedDatabase) location() string {
	return "s3://" + d.bucket.name + "/" + strings.TrimSuffix(d.folder, "/")
}

// backup is what the engine's backups are called.
func (d dumpedDatabase) backup() string {
	if d.engine == engineOpenSearch {
		return "snapshot"
	}
	return "dump"
}

// planned is the database when it isn't restored after all.
func (d dumpedDatabase) planned(why string) unrestoredDatabase {
	return unrestoredDatabase{name: d.name, engine: d.engine, backedUp: true, backups: d.location(), why: why}
}

// backupPodOf returns the pod of a backup CronJob, or nil when the app has none with that name.
func backupPodOf(objects []unstructured.Unstructured, name string) *coreV1.PodTemplateSpec {
	for i := range objects {
		if objects[i].GetKind() != kindCronJob || objects[i].GetName() != name {
			continue
		}
		cronJob := &batchV1.CronJob{}
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(objects[i].Object, cronJob)
		if err != nil || len(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers) != 1 {
			return &coreV1.PodTemplateSpec{}
		}
		return &cronJob.Spec.JobTemplate.Spec.Template
	}
	return nil
}

// runsImage reports whether the pod runs one of the known backup images, from any registry.
func runsImage(pod *coreV1.PodTemplateSpec, image string) bool {
	if len(pod.Spec.Containers) == 0 {
		return false
	}
	reference, _, _ := strings.Cut(pod.Spec.Containers[0].Image, "@")
	name, _, _ := strings.Cut(path.Base(reference), ":")
	return name == image
}

// literalEnv is the pod's settings that are in git. Kubernetes takes the last one of a name.
func literalEnv(env []coreV1.EnvVar) map[string]string {
	values := map[string]string{}
	for _, variable := range env {
		values[variable.Name] = variable.Value
	}
	return values
}

const (
	whyUnknownJob  = "recover doesn't know its backup job"
	whyAzure       = "its dumps are in Azure storage"
	whyNoBucket    = "kubeaid-config doesn't say which bucket its backups are in"
	whyOtherServer = "its backup job dumps another server"
	whySharedDumps = "it shares its folder of dumps with another database"
)

// postgresDumpFolder is where a backup job of kubeaid-addons puts its Postgres dumps.
func postgresDumpFolder(env map[string]string) string {
	operator := cmp.Or(env["POSTGRES_OPERATOR"], "spilo")
	return operator + "/" + env["LOGICAL_BACKUP_S3_BUCKET_SCOPE_SUFFIX"] + "/logical_backups/"
}

// postgresDump is a Postgres that has only dumps. why says when recover can't load them.
func postgresDump(cluster string, pod *coreV1.PodTemplateSpec) (dump dumpedDatabase, why string) {
	if !runsImage(pod, postgresDumpImage) {
		return dump, whyUnknownJob
	}
	env := literalEnv(pod.Spec.Containers[0].Env)
	extension := ".sql.gz"
	if env["USE_PG_DUMP"] == usesPgDump {
		extension = ".dump.gz"
	}
	dump = dumpedDatabase{
		kind: cnpgClusterGVK, objectName: cluster,
		bucket: backupsBucket{env["LOGICAL_BACKUP_S3_ENDPOINT"], env["LOGICAL_BACKUP_S3_BUCKET"]},
		region: env["LOGICAL_BACKUP_S3_REGION"], folder: postgresDumpFolder(env), parseName: epochDumpTime(extension),
		backupPod: *pod, command: []string{"bash", "-c", postgresRestoreScript},
	}
	switch {
	case env["PGHOST"] != cluster+"-rw":
		return dump, whyOtherServer
	case env["LOGICAL_BACKUP_PROVIDER"] == "az":
		return dump, whyAzure
	case env["LOGICAL_BACKUP_PROVIDER"] != "s3" || dump.bucket.name == "":
		return dump, whyNoBucket
	}
	return dump, ""
}

func mongoDump(database *unstructured.Unstructured, pod *coreV1.PodTemplateSpec) (dump dumpedDatabase, why string) {
	if !runsImage(pod, mongoDumpImage) {
		return dump, whyUnknownJob
	}
	env := literalEnv(pod.Spec.Containers[0].Env)
	dump = dumpedDatabase{
		kind: mongoDBGVK, objectName: database.GetName(),
		bucket: backupsBucket{env["AWS_S3_ENDPOINT"], env["S3_BUCKET"]}, region: env["AWS_DEFAULT_REGION"],
		folder: env["S3_PATH"] + "/", parseName: mongoDumpTime,
		backupPod: *pod, command: []string{"python3", "-c", mongoDBRestoreScript}, env: mongoLogins(database),
	}
	_, ownName := env["BACKUP_NAME"]
	switch {
	case env["BACKUP_PROVIDER"] == "az":
		return dump, whyAzure
	case ownName:
		return dump, whyUnknownJob
	case env["BACKUP_PROVIDER"] != "s3" || dump.bucket.name == "":
		return dump, whyNoBucket
	}
	return dump, ""
}

// mongoLogins are the logins the operator makes for the database's users, one Secret each. The backup
// job's own login may only be allowed to read.
func mongoLogins(database *unstructured.Unstructured) []coreV1.EnvVar {
	users, _, _ := unstructured.NestedSlice(database.Object, "spec", "users")
	var env []coreV1.EnvVar
	for _, user := range users {
		user, _ := user.(map[string]any)
		name, _ := user["name"].(string)
		in, _ := user["db"].(string)
		secret, _ := user["connectionStringSecretName"].(string)
		if name == "" {
			continue
		}
		env = append(env, coreV1.EnvVar{
			Name: fmt.Sprintf("RESTORE_URI_%d", len(env)+1),
			ValueFrom: &coreV1.EnvVarSource{SecretKeyRef: &coreV1.SecretKeySelector{
				LocalObjectReference: coreV1.LocalObjectReference{
					Name: cmp.Or(secret, database.GetName()+"-"+cmp.Or(in, "admin")+"-"+name),
				},
				Key: "connectionString.standard", Optional: ptr.To(true),
			}},
		})
	}
	return env
}

// openSearchDump is an OpenSearch with snapshots. Its repository isn't in git, only its name, which
// KubeAid's values call the bucket. newestDump checks that the bucket really holds one.
func openSearchDump(
	statefulSet *unstructured.Unstructured, objects []unstructured.Unstructured, pod *coreV1.PodTemplateSpec,
) (dump dumpedDatabase, why string) {
	if !runsImage(pod, openSearchDumpImage) {
		return dump, whyUnknownJob
	}
	repository := snapshotRepository(objects)
	if repository == "" {
		return dump, whyNoBucket
	}
	settings := openSearchSettings(objects)
	endpoint := settings["s3.client.default.endpoint"]
	if endpoint != "" && !strings.Contains(endpoint, "://") {
		endpoint = cmp.Or(settings["s3.client.default.protocol"], "https") + "://" + endpoint
	}
	return dumpedDatabase{
		kind: statefulSetGVK, objectName: statefulSet.GetName(),
		bucket: backupsBucket{endpoint, repository}, region: settings["s3.client.default.region"], backupPod: *pod,
		command: []string{"sh", "-c", `PATH=/opt/bitnami/python/bin:$PATH exec python3 -c "$0"`, openSearchRestoreScript},
		env:     []coreV1.EnvVar{{Name: "RESTORE_BUCKET", Value: repository}, {Name: "RESTORE_REPOSITORY", Value: repository}},
	}, ""
}

func snapshotRepository(objects []unstructured.Unstructured) string {
	var file struct {
		Actions map[string]struct {
			Options struct {
				Repository string `json:"repository"`
			} `json:"options"`
		} `json:"actions"`
	}
	content := configMapFile(objects, "curator-actions-create-snapshot", "actions.yaml")
	if yaml.Unmarshal([]byte(content), &file) != nil {
		return ""
	}
	return file.Actions["1"].Options.Repository
}

// openSearchSettings reads opensearch.yml, where a setting's name can be one key or a nested one.
func openSearchSettings(objects []unstructured.Unstructured) map[string]string {
	settings := map[string]string{}
	var flatten func(prefix string, value any)
	flatten = func(prefix string, value any) {
		nested, isMap := value.(map[string]any)
		if !isMap {
			settings[prefix] = fmt.Sprint(value)
			return
		}
		for key, value := range nested {
			flatten(strings.TrimPrefix(prefix+"."+key, "."), value)
		}
	}
	file := map[string]any{}
	if yaml.Unmarshal([]byte(configMapFile(objects, "", "opensearch.yml")), &file) == nil {
		flatten("", file)
	}
	return settings
}

// configMapFile is a file in the ConfigMap called name, or in any when name is empty.
func configMapFile(objects []unstructured.Unstructured, name, file string) string {
	for i := range objects {
		if objects[i].GetKind() != "ConfigMap" || (name != "" && objects[i].GetName() != name) {
			continue
		}
		data, _, _ := unstructured.NestedStringMap(objects[i].Object, "data")
		if content, found := data[file]; found {
			return content
		}
	}
	return ""
}

// addDump lists a database that has only dumps: to be restored, or as planned with the reason.
func (d *foundData) addDump(
	app *argoCDV1Alpha1.Application, object *unstructured.Unstructured, name, engine string, dump dumpedDatabase, why string,
) {
	dump.name, dump.engine, dump.app = name, engine, app.Name
	dump.namespace = cmp.Or(object.GetNamespace(), app.Spec.Destination.Namespace)
	if why == "" {
		d.dumps = append(d.dumps, dump)
		return
	}
	d.unrestored = append(d.unrestored, unrestoredDatabase{name: name, engine: engine, backedUp: true, why: why})
}

// countDumpFolders counts the backup jobs that write to each folder.
func (d *foundData) countDumpFolders(objects []unstructured.Unstructured) {
	if d.dumpFolders == nil {
		d.dumpFolders = map[string]int{}
	}
	for i := range objects {
		if objects[i].GetKind() == "Backup" && objects[i].GroupVersionKind().Group == mariaDBGroup {
			bucket, _, folder := mariaDBBucket(&objects[i])
			d.dumpFolders[bucket.endpoint+"/"+bucket.name+"/"+folder]++
		}
		if objects[i].GetKind() != kindCronJob {
			continue
		}
		pod := backupPodOf(objects[i:i+1], objects[i].GetName())
		if len(pod.Spec.Containers) == 0 {
			continue
		}
		env := literalEnv(pod.Spec.Containers[0].Env)
		var folder string
		switch {
		case runsImage(pod, postgresDumpImage):
			folder = env["LOGICAL_BACKUP_S3_ENDPOINT"] + "/" + env["LOGICAL_BACKUP_S3_BUCKET"] + "/" + postgresDumpFolder(env)
		case runsImage(pod, mongoDumpImage):
			folder = env["AWS_S3_ENDPOINT"] + "/" + env["S3_BUCKET"] + "/" + env["S3_PATH"] + "/"
		case runsImage(pod, mariaDBDumpImage):
			folder = env["LOGICAL_BACKUP_S3_ENDPOINT"] + "/" + env["LOGICAL_BACKUP_S3_BUCKET"] + "/" + mariaDBJobFolder(env)
		default:
			continue
		}
		d.dumpFolders[folder]++
	}
}

// listSharedDumps only lists databases whose newest dump may be another one's.
func (d *foundData) listSharedDumps() {
	d.dumps = slices.DeleteFunc(d.dumps, func(dump dumpedDatabase) bool {
		shared := d.dumpFolders[dump.bucket.endpoint+"/"+dump.bucket.name+"/"+dump.folder] > 1
		mayBeShared := len(d.unread) > 0 && dump.folder == sharedDumpFolder
		if shared || mayBeShared {
			d.unrestored = append(d.unrestored, dump.planned(whySharedDumps))
		}
		return shared || mayBeShared
	})
	count := map[string]int{}
	for _, dump := range d.dumps {
		count[dump.name]++
	}
	for i := range d.dumps {
		if count[d.dumps[i].name] > 1 {
			d.dumps[i].name += " in " + d.dumps[i].namespace
		}
	}
}

var mongoDumpName = regexp.MustCompile(`^(\d{4}-\d\d-\d\d_\d\d-\d\d-\d\d)_UTC\.gz$`)

func mongoDumpTime(name string) (time.Time, bool) {
	match := mongoDumpName.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}, false
	}
	taken, err := time.Parse("2006-01-02_15-04-05", match[1])
	return taken, err == nil
}

func epochDumpTime(extension string) func(string) (time.Time, bool) {
	return func(name string) (time.Time, bool) {
		seconds, found := strings.CutSuffix(name, extension)
		epoch, err := strconv.ParseInt(seconds, 10, 64)
		return time.Unix(epoch, 0).UTC(), found && err == nil
	}
}

// Tests replace this.
var newestDumpFn = func(ctx context.Context, dump dumpedDatabase) (string, time.Time, error) {
	location := databaseBucketLocation(backedUpDatabase{
		appDatabase: appDatabase{App: dump.app, Endpoint: dump.bucket.endpoint, Bucket: dump.bucket.name},
	})
	location.Region = cmp.Or(dump.region, location.Region)
	return newestDump(ctx, awsServices.NewS3Client(location), dump)
}

// newestDump finds the newest dump in the database's folder, or returns "" when there's none.
func newestDump(ctx context.Context, client awsServices.S3API, dump dumpedDatabase) (key string, taken time.Time, err error) {
	if dump.engine == engineOpenSearch {
		return newestSnapshot(ctx, client, dump)
	}
	err = listObjects(ctx, client, dump.bucket.name, dump.folder, func(found string, _ time.Time) {
		if at, isDump := dump.parseName(strings.TrimPrefix(found, dump.folder)); isDump && at.After(taken) && !dump.tooNew(at) {
			key, taken = found, at
		}
	})
	return key, taken, err
}

var snapshotTime = regexp.MustCompile(`-(\d{12})$`)

// snapshotComplete is OpenSearch's number for a snapshot without failures.
const snapshotComplete = 1

// newestSnapshot reads the list of an OpenSearch snapshot repository: index.latest holds the number
// of the newest list, index-<number>.
func newestSnapshot(ctx context.Context, client awsServices.S3API, dump dumpedDatabase) (name string, taken time.Time, err error) {
	bucket := dump.bucket.name
	latest, err := readObject(ctx, client, bucket, "index.latest")
	var noKey *s3Types.NoSuchKey
	var noBucket *s3Types.NoSuchBucket
	if errors.As(err, &noKey) || errors.As(err, &noBucket) || (err == nil && len(latest) != 8) {
		return "", time.Time{}, errNoSnapshotRepository
	}
	if err != nil {
		return "", time.Time{}, err
	}
	content, err := readObject(ctx, client, bucket, "index-"+strconv.FormatUint(binary.BigEndian.Uint64(latest), 10))
	if err != nil {
		return "", time.Time{}, err
	}
	var list struct {
		Snapshots []struct {
			Name  string `json:"name"`
			State int    `json:"state"`
		} `json:"snapshots"`
	}
	if err := json.Unmarshal(content, &list); err != nil {
		return "", time.Time{}, fmt.Errorf("reading the list of snapshots in %s: %w", bucket, err)
	}
	for _, snapshot := range list.Snapshots {
		match := snapshotTime.FindStringSubmatch(snapshot.Name)
		if match == nil || snapshot.State != snapshotComplete {
			continue
		}
		if at, err := time.Parse("200601021504", match[1]); err == nil && at.After(taken) && !dump.tooNew(at) {
			name, taken = snapshot.Name, at
		}
	}
	return name, taken, nil
}

func readObject(ctx context.Context, client awsServices.S3API, bucket, key string) ([]byte, error) {
	output, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("reading %s/%s: %w", bucket, key, err)
	}
	defer output.Body.Close()
	return io.ReadAll(output.Body)
}

// addDumps looks for each database's newest dump. The databases without one move to those that
// aren't restored.
func (f *clusterFolder) addDumps(ctx context.Context, canAsk bool, before time.Time) error {
	var restored []dumpedDatabase
	for _, dump := range f.data.dumps {
		dump.before = before
		err := readBucketAsking(ctx, dump.bucket, dump.name, canAsk, func() (err error) {
			dump.key, dump.taken, err = newestDumpFn(ctx, dump)
			return err
		})
		listed := dump.planned("")
		switch {
		case isAborted(err), errors.Is(err, errBucketUnreachable):
			return err
		case errors.Is(err, errNoSnapshotRepository):
			listed.why, listed.backups = whyNoBucket, ""
		case err != nil:
			listed.unreadable = true
		case dump.key == "":
			listed.backedUp, listed.why = false, "no "+dump.backup()+" in "+dump.location()+" yet, it starts empty"
		default:
			restored = append(restored, dump)
			continue
		}
		f.data.unrestored = append(f.data.unrestored, listed)
	}
	f.data.dumps = restored
	return nil
}
