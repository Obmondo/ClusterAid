// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	"github.com/charmbracelet/huh"
	"github.com/google/renameio"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/config/prompt"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

type secretsSource int

const (
	secretsFromFile secretsSource = iota + 1
	secretsTyped
	secretsNone
)

// Tests replace these.
var (
	askSecretsSourceFn = askSecretsSource
	askSecretsFileFn   = askSecretsFile
	askLoginFn         = prompt.AskLoginAndBucketKeys
	askSecretFn        = prompt.AskSecret
	askLostSecretFn    = askLostSecret
)

// getSecrets asks for the secrets.yaml that isn't in any of the places looked in, and writes it once
// it has everything this cluster needs.
func (r *Recovery) getSecrets(ctx context.Context, looked []string) error {
	directory, err := directoryForSecrets(config.ParsedGeneralConfig.Cluster.Name)
	if err != nil {
		return err
	}
	file := filepath.Join(directory, secretsConfigName)

	if r.Yes || !stdinIsTerminal() {
		failure.MarkConfigMistake()
		return fmt.Errorf("%s is missing: put your copy of the cluster's secrets.yaml there "+
			"(from your password store), then run recover again. Recover can't make up the secrets "+
			"bootstrap generated: new ones wouldn't match the restored data.\n%s", file, lookedIn(looked))
	}
	if err := refuseExisting(file, looked); err != nil {
		return err
	}

	source, err := askSecretsSourceFn(ctx, looked)
	if err != nil {
		return err
	}
	var contents []byte
	switch source {
	case secretsFromFile:
		contents, err = askSecretsFileFn(ctx)
	case secretsTyped:
		contents, err = r.typeSecrets(ctx)
	case secretsNone:
		return huh.ErrUserAborted
	}
	if err != nil {
		return err
	}

	if err := writeNewFile(file, contents); err != nil {
		return err
	}
	useSecretsDirectory(directory)
	return nil
}

func lookedIn(looked []string) string {
	return "Looked in:\n  " + strings.Join(looked, "\n  ")
}

func refuseExisting(file string, looked []string) error {
	_, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking %s: %w", file, err)
	}
	failure.MarkConfigMistake()
	return fmt.Errorf("%s can't be used, and recover doesn't overwrite it. Fix it, or move it away. %s", file, lookedIn(looked))
}

// writeNewFile writes a file only its owner can read, all of it or nothing. It never replaces one.
func writeNewFile(file string, contents []byte) error {
	directory := filepath.Dir(file)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", directory, err)
	}
	// Next to the file, not in /tmp: it can hold secrets.
	pending, err := renameio.TempFile(directory, file)
	if err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	defer pending.Cleanup() //nolint:errcheck // Nothing is left to clean up once it's in place.

	if _, err := pending.Write(contents); err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	if err := pending.Chmod(0o600); err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("writing %s: %w", file, cmp.Or(err, fs.ErrExist))
	}
	if err := pending.CloseAtomicallyReplace(); err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	return nil
}

func askSecretsSource(ctx context.Context, looked []string) (secretsSource, error) {
	source := secretsFromFile
	err := ui.NewForm(huh.NewGroup(
		huh.NewSelect[secretsSource]().
			Title(config.ParsedGeneralConfig.Cluster.Name+" has no secrets.yaml here. How do you want to give it?").
			Description(lookedIn(looked)).
			Options(
				huh.NewOption("Read it from a file      your copy, for example from your password store", secretsFromFile),
				huh.NewOption("Type in what's needed    if you don't have the file any more", secretsTyped),
				huh.NewOption("Stop                     nothing was changed", secretsNone),
			).
			Value(&source),
	)).RunWithContext(ctx)
	return source, err
}

// askSecretsFile asks until the file is this cluster's secrets.yaml, and returns what's in it.
func askSecretsFile(ctx context.Context) ([]byte, error) {
	var name string
	var contents []byte
	err := ui.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Where is your secrets.yaml?").
			Value(&name).
			Validate(func(name string) (err error) {
				contents, err = readSecretsCopy(name)
				return err
			}),
	)).RunWithContext(ctx)
	return contents, err
}

func readSecretsCopy(name string) ([]byte, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("enter the file's path")
	}
	file, err := utils.ToAbsolutePath(name)
	if err != nil {
		return nil, err
	}
	return parser.ReadSecretsFile(file)
}

// typeSecrets asks for what only the operator has, and reads the rest back from kubeaid-config. The
// result is the contents of a secrets.yaml.
func (r *Recovery) typeSecrets(ctx context.Context) ([]byte, error) {
	var sealed []parser.NeededSecret
	for _, secret := range parser.NeededSecrets() {
		if secret.SealedIn != "" {
			sealed = append(sealed, secret)
		}
	}
	manifests, lost, err := r.sealedManifests(ctx, sealed)
	if err != nil {
		return nil, err
	}

	// Failure reports leave out what's in here.
	secrets := config.ParsedSecretsConfig
	// First, so whoever has to stop here hasn't typed anything yet.
	if err := askLostSecrets(ctx, secrets, lost); err != nil {
		return nil, err
	}
	backups, err := r.askLoginAndReadKeys(ctx, secrets, manifests)
	if err != nil {
		return nil, err
	}
	if lost, err = readBack(secrets, manifests, backups); err != nil {
		return nil, err
	}
	if err := askLostSecrets(ctx, secrets, lost); err != nil {
		return nil, err
	}

	for _, secret := range sealed {
		value := secret.In(secrets)
		if *value != "" || secret.OnlyIfSealed {
			continue
		}
		if *value, err = askSecretFn(ctx, secretTitle(secret)); err != nil {
			return nil, err
		}
	}
	return secretsYAML(secrets)
}

func secretTitle(secret parser.NeededSecret) string {
	if secret.Field == "acme.cloudflareApiToken" {
		return "Cloudflare API token, for the certificates' DNS check:"
	}
	return "netbird-backend client secret (from your external Keycloak):"
}

// sealedManifest is a value and the SealedSecrets in the file that kubeaid-config has it in.
type sealedManifest struct {
	parser.NeededSecret
	sealed []sealedSecretsV1Aplha1.SealedSecret
}

// mustOpen reports whether the operator can't be asked for the value instead.
func (m sealedManifest) mustOpen() bool { return m.MadeUp || m.OnlyIfSealed }

// sealedManifests reads the values' SealedSecrets from kubeaid-config, without the ones it lacks. lost
// are the values that should be there, but can't be read back.
func (r *Recovery) sealedManifests(
	ctx context.Context, sealed []parser.NeededSecret,
) (manifests []sealedManifest, lost []lostSecret, err error) {
	if len(sealed) == 0 {
		return nil, nil, nil
	}
	fork := config.ParsedGeneralConfig.Forks.KubeaidConfigFork
	repo := r.repo
	if repo == nil {
		progress.While(os.Stderr, "Reading the SealedSecrets in kubeaid-config", func() {
			repo, err = openOwnConfigRepoFn(ctx, fork.URL)
		})
		if err != nil {
			return nil, nil, fmt.Errorf("reading the SealedSecrets in %s: %w", fork.URL, err)
		}
	}

	for _, secret := range sealed {
		file := path.Join("k8s", fork.Directory, "sealed-secrets", secret.SealedIn+".yaml")
		contents, err := repo.File(file)
		if errors.Is(err, fs.ErrNotExist) {
			if secret.MadeUp {
				lost = append(lost, lostSecret{secret, "kubeaid-config doesn't have it sealed in k8s/" + fork.Directory + "."})
			}
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("reading %s from kubeaid-config: %w", file, err)
		}
		inFile, err := kubernetes.DecodeSealedSecrets(contents)
		if err != nil {
			return nil, nil, fmt.Errorf("parsing %s from kubeaid-config: %w", file, err)
		}
		for i := range inFile {
			inFile[i].Namespace = cmp.Or(inFile[i].Namespace, path.Dir(secret.SealedIn))
		}
		manifests = append(manifests, sealedManifest{secret, inFile})
	}

	recovery := config.ParsedGeneralConfig.Cloud.DisasterRecovery
	if recovery != nil && recovery.SealedSecretsBackups.BucketName != "" {
		return manifests, lost, nil
	}
	for _, manifest := range manifests {
		if manifest.mustOpen() {
			lost = append(lost, lostSecret{manifest.NeededSecret, "general.yaml has no sealed-secrets bucket, with the keys that open it."})
		}
	}
	return nil, lost, nil
}

// lostSecret is a value that can't be read back from kubeaid-config, and why.
type lostSecret struct {
	parser.NeededSecret
	why string
}

func askLostSecrets(ctx context.Context, secrets *config.SecretsConfig, lost []lostSecret) error {
	for _, secret := range lost {
		value, err := askLostSecretFn(ctx, secret)
		if err != nil {
			return err
		}
		*secret.In(secrets) = value
	}
	return nil
}

type lostSecretChoice int

const (
	lostSecretPaste lostSecretChoice = iota + 1
	lostSecretNew
	lostSecretStop
)

// askLostSecret has the operator paste the value, or makes a new one where that can work.
func askLostSecret(ctx context.Context, lost lostSecret) (string, error) {
	choice := lostSecretPaste
	if err := ui.NewForm(huh.NewGroup(lostSecretQuestion(lost, &choice))).RunWithContext(ctx); err != nil {
		return "", err
	}
	switch choice {
	case lostSecretNew:
		return lost.MakeNew()
	case lostSecretStop:
		return "", huh.ErrUserAborted
	case lostSecretPaste:
	}
	return askSecretFn(ctx, lost.Field+":")
}

func lostSecretQuestion(lost lostSecret, choice *lostSecretChoice) *huh.Select[lostSecretChoice] {
	options := []huh.Option[lostSecretChoice]{
		huh.NewOption("Paste it          from your copy of secrets.yaml, or your password store", lostSecretPaste),
	}
	if lost.MakeNew != nil {
		options = append(options, huh.NewOption("Make a new one    if you don't have it any more", lostSecretNew))
	}
	return huh.NewSelect[lostSecretChoice]().
		Title("Can't read " + lost.Field + " back from kubeaid-config.").
		Description(lost.why + "\n" + lost.IfNew).
		Options(append(options, huh.NewOption("Stop              nothing was changed", lostSecretStop))...).
		Value(choice)
}

// askLoginAndReadKeys asks for the login and the buckets' keys, again when they don't read the
// backups of the sealed-secrets keys.
func (r *Recovery) askLoginAndReadKeys(
	ctx context.Context, secrets *config.SecretsConfig, manifests []sealedManifest,
) ([]kubernetes.SealedSecretsKeyBackup, error) {
	problem := ""
	for {
		if err := askLoginFn(ctx, secrets, problem); err != nil {
			return nil, err
		}
		if len(manifests) == 0 {
			return nil, nil
		}
		onAWS := globals.CloudProviderName == constants.CloudProviderAWS
		if onAWS {
			useAWSLogin(secrets.AWS)
		}

		var backups []kubernetes.SealedSecretsKeyBackup
		var err error
		progress.While(os.Stderr, "Reading the backups of the sealed-secrets keys", func() {
			backups, err = r.ReadKeyBackups(ctx)
		})
		if err == nil && len(backups) > 0 {
			return backups, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !slices.ContainsFunc(manifests, sealedManifest.mustOpen) {
			return nil, nil
		}
		problem = fmt.Sprintf("Can't read the backups of the sealed-secrets keys in %s: %s",
			config.ParsedGeneralConfig.Cloud.DisasterRecovery.SealedSecretsBackups.BucketName,
			cmp.Or(err, errors.New("there are none")))
		// The keys read the bucket, so other keys won't help: general.yaml has to name the folder.
		if err == nil && r.KeyBackupsHint != nil {
			if hint := r.KeyBackupsHint(ctx); hint != "" {
				failure.MarkConfigMistake()
				return nil, errors.New(problem + "." + hint)
			}
		}
		// There may be nothing to ask again: a profile in ~/.aws is picked without a question.
		if onAWS {
			failure.MarkConfigMistake()
			return nil, errors.New(problem)
		}
	}
}

// useAWSLogin makes the AWS SDK use the typed keys, and the cluster's region.
func useAWSLogin(login *config.AWSCredentials) {
	utils.MustSetEnv(constants.EnvNameAWSRegion, config.ParsedGeneralConfig.Cloud.AWS.Region)
	if login.AWSAccessKeyID == "" {
		return
	}
	utils.MustSetEnv(constants.EnvNameAWSAccessKey, login.AWSAccessKeyID)
	utils.MustSetEnv(constants.EnvNameAWSSecretKey, login.AWSSecretAccessKey)
	utils.MustSetEnv(constants.EnvNameAWSSessionToken, login.AWSSessionToken)
}

// readBack puts the values in the manifests into secrets, and says which. lost are the ones it can't open.
func readBack(
	secrets *config.SecretsConfig, manifests []sealedManifest, backups []kubernetes.SealedSecretsKeyBackup,
) (lost []lostSecret, err error) {
	var names []string
	for _, manifest := range manifests {
		opened, _, err := kubernetes.OpenSealedSecrets(manifest.sealed, backups)
		if err != nil {
			return nil, err
		}
		value := ""
		for _, secret := range opened {
			if secret.Namespace+"/"+secret.Name == manifest.SealedIn {
				value = string(secret.Data[manifest.Key])
			}
		}
		if value != "" {
			*manifest.In(secrets) = value
			if !slices.Contains(names, manifest.Name) {
				names = append(names, manifest.Name)
			}
			continue
		}
		if manifest.mustOpen() {
			lost = append(lost, lostSecret{manifest.NeededSecret, "The backed-up sealed-secrets keys don't open it."})
		}
	}
	if len(names) > 0 {
		fmt.Fprintln(os.Stderr, "Read from kubeaid-config: "+strings.Join(names, ", "))
	}
	return lost, nil
}

// secretsYAML is secrets.yaml's contents, without what the cluster doesn't have.
func secretsYAML(secrets *config.SecretsConfig) ([]byte, error) {
	var root yaml.Node
	if err := root.Encode(secrets); err != nil {
		return nil, fmt.Errorf("writing secrets.yaml: %w", err)
	}
	dropEmpty(&root)
	return yaml.Marshal(&root)
}

func dropEmpty(mapping *yaml.Node) {
	var kept []*yaml.Node
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		value := mapping.Content[i+1]
		if value.Kind == yaml.MappingNode {
			dropEmpty(value)
		}
		if value.Tag == "!!null" || (value.Value == "" && len(value.Content) == 0) {
			continue
		}
		kept = append(kept, mapping.Content[i], value)
	}
	mapping.Content = kept
}
