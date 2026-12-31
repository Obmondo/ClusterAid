// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlV3 "gopkg.in/yaml.v3"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/keyutil"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/internal/sshagenttest"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// backedUpKey is a sealed-secrets key and its backup.
func backedUpKey(t *testing.T) (*rsa.PrivateKey, []kubernetes.SealedSecretsKeyBackup) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pem, err := keyutil.MarshalPrivateKeyToPEM(key)
	require.NoError(t, err)
	backup, err := json.Marshal(coreV1.Secret{
		TypeMeta: metaV1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		Data:     map[string][]byte{coreV1.TLSPrivateKeyKey: pem},
	})
	require.NoError(t, err)
	return key, []kubernetes.SealedSecretsKeyBackup{{Name: "keys.gz", Content: backup}}
}

// sealedRepo is kubeaid-config with every value this cluster has sealed, as "made up <field>".
func sealedRepo(t *testing.T, key *rsa.PrivateKey) mapRepo {
	t.Helper()
	secrets := map[string]map[string][]byte{}
	for _, secret := range parser.NeededSecrets() {
		if secret.SealedIn == "" {
			continue
		}
		if secrets[secret.SealedIn] == nil {
			secrets[secret.SealedIn] = map[string][]byte{}
		}
		secrets[secret.SealedIn][secret.Key] = []byte("made up " + secret.Field)
	}
	repo := mapRepo{}
	for name, data := range secrets {
		sealed, err := sealedSecretsV1Aplha1.NewSealedSecret(scheme.Codecs, &key.PublicKey, &coreV1.Secret{
			ObjectMeta: metaV1.ObjectMeta{Namespace: path.Dir(name), Name: path.Base(name)}, Data: data,
		})
		require.NoError(t, err)
		sealed.TypeMeta = metaV1.TypeMeta{APIVersion: "bitnami.com/v1alpha1", Kind: "SealedSecret"}
		contents, err := yaml.Marshal(sealed)
		require.NoError(t, err)
		repo["k8s/demo/sealed-secrets/"+name+".yaml"] = string(contents)
	}
	return repo
}

// typing is a recover of a cluster without a secrets.yaml, whose operator types it in.
type typing struct {
	Recovery
	configs string
	repo    mapRepo
	backups []kubernetes.SealedSecretsKeyBackup

	problems []string // Why it asked for the login, each time.
	asked    []string // The values it asked for one by one.
}

func startTyping(t *testing.T, keycloak string) *typing {
	t.Helper()
	home := useMachine(t)
	origSource, origFile, origLogin, origSecret, origOwnRepo := askSecretsSourceFn, askSecretsFileFn, askLoginFn, askSecretFn, openOwnConfigRepoFn
	origLost := askLostSecretFn
	t.Cleanup(func() {
		askSecretsSourceFn, askSecretsFileFn, askLoginFn, askSecretFn, openOwnConfigRepoFn = origSource, origFile, origLogin, origSecret, origOwnRepo
		askLostSecretFn = origLost
	})

	general := config.ParsedGeneralConfig
	general.Forks.KubeaidConfigFork.Directory = general.Cluster.Name
	general.Cluster.Type = constants.ClusterTypeVPN
	general.Cluster.Keycloak = &config.KeycloakConfig{Mode: keycloak}
	general.Cloud.DisasterRecovery = &config.DisasterRecoveryConfig{SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "demo-keys"}}

	run := &typing{configs: filepath.Join(home, "configs")}
	globals.ConfigsDirectory = run.configs
	key, backups := backedUpKey(t)
	run.repo, run.backups = sealedRepo(t, key), backups
	run.ReadKeyBackups = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) { return run.backups, nil }

	openOwnConfigRepoFn = func(context.Context, string) (configRepo, error) { return run.repo, nil }
	askLostSecretFn = func(_ context.Context, lost lostSecret) (string, error) {
		t.Fatal("asked for " + lost.Field)
		return "", nil
	}
	askSecretsSourceFn = func(context.Context, []string) (secretsSource, error) { return secretsTyped, nil }
	askLoginFn = func(_ context.Context, secrets *config.SecretsConfig, problem string) error {
		run.problems = append(run.problems, problem)
		for _, secret := range parser.NeededSecrets() {
			if secret.SealedIn == "" {
				*secret.In(secrets) = "typed " + secret.Field
			}
		}
		return nil
	}
	askSecretFn = func(_ context.Context, title string) (string, error) {
		run.asked = append(run.asked, title)
		return "typed one", nil
	}
	return run
}

func (run *typing) get(t *testing.T) (shown string, err error) {
	t.Helper()
	shown = sshagenttest.CaptureStderr(t, func() {
		err = getSecretsConfig(context.Background(), &run.Recovery, run.configs)
	})
	return shown, err
}

func (run *typing) wroteNothing(t *testing.T) {
	t.Helper()
	assert.NoDirExists(t, run.configs)
	assert.NoDirExists(t, filepath.Join(os.Getenv("HOME"), ".config"))
}

func TestTypedSecretsAreReadBack(t *testing.T) {
	run := startTyping(t, constants.KeycloakModeManaged)

	shown, err := run.get(t)
	require.NoError(t, err)
	assert.Contains(t, shown, "Read from kubeaid-config: Keycloak's admin password, NetBird's keys, NetBird's API token\n")
	assert.Contains(t, shown, "Using secrets.yaml from ~/configs\n")
	assert.NotContains(t, shown, "made up")
	assert.Empty(t, run.asked)

	file := filepath.Join(run.configs, "secrets.yaml")
	for name, want := range map[string]os.FileMode{file: 0o600, run.configs: 0o700} {
		info, err := os.Stat(name)
		require.NoError(t, err)
		assert.Equal(t, want, info.Mode().Perm(), name)
	}
	entries, err := os.ReadDir(run.configs)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp file stays")

	contents, err := parser.ReadSecretsFile(file)
	require.NoError(t, err)
	assert.NotContains(t, string(contents), "null")
	assert.NotContains(t, string(contents), "azure", "only what the cluster has")
	var written config.SecretsConfig
	require.NoError(t, yamlV3.Unmarshal(contents, &written))
	for _, secret := range parser.NeededSecrets() {
		from := "typed "
		if secret.SealedIn != "" {
			from = "made up "
		}
		assert.Equal(t, from+secret.Field, *secret.In(&written))
	}
}

func TestTypedSecretsAskForWhatIsntSealed(t *testing.T) {
	run := startTyping(t, constants.KeycloakModeManaged)
	config.ParsedGeneralConfig.Cluster.ACMEDNS01 = &config.ACMEDNS01Config{}
	delete(run.repo, "k8s/demo/sealed-secrets/netbird/netbird-mgmt-api-key.yaml")

	shown, err := run.get(t)
	require.NoError(t, err)
	assert.Equal(t, []string{"Cloudflare API token, for the certificates' DNS check:"}, run.asked)
	assert.Contains(t, shown, "Read from kubeaid-config: Keycloak's admin password, NetBird's keys\n")
	assert.Equal(t, "typed one", config.ParsedSecretsConfig.ACME.CloudflareAPIToken)
}

// A value that can't be read back is asked for, and the ones that are fine to make new say so.
func TestLostSecretsAreAskedFor(t *testing.T) {
	const field, sealedIn = "keycloak.adminPassword", "k8s/demo/sealed-secrets/keycloakx/keycloak-admin.yaml"
	everyKey := []string{
		"keycloak.adminPassword", "keycloak.netBirdBackendClientSecret", "netbird.datastoreEncryptionKey",
		"netbird.relayPassword", "netbird.turnPassword", "netbird.apiKey",
	}
	for name, test := range map[string]struct {
		change func(*testing.T, *typing)
		why    string
		want   []string
		typed  bool
	}{
		"a generated value isn't sealed": {
			change: func(_ *testing.T, run *typing) { delete(run.repo, sealedIn) },
			why:    "kubeaid-config doesn't have it sealed", want: []string{field},
		},
		"no bucket with the keys": {
			change: func(*testing.T, *typing) { config.ParsedGeneralConfig.Cloud.DisasterRecovery = nil },
			why:    "general.yaml has no sealed-secrets bucket", want: everyKey,
		},
		"the keys don't open them": {
			change: func(t *testing.T, run *typing) {
				t.Helper()
				_, run.backups = backedUpKey(t)
			},
			why: "keys don't open it", want: everyKey, typed: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := startTyping(t, constants.KeycloakModeManaged)
			test.change(t, run)
			var asked []string
			askLostSecretFn = func(_ context.Context, lost lostSecret) (string, error) {
				assert.Contains(t, lost.why, test.why)
				assert.Equal(t, test.typed, len(run.problems) > 0, "asks before the login is typed, when it can")
				asked = append(asked, lost.Field)
				return "given " + lost.Field, nil
			}

			_, err := run.get(t)
			require.NoError(t, err)
			assert.Equal(t, test.want, asked)

			contents, err := os.ReadFile(filepath.Join(run.configs, "secrets.yaml"))
			require.NoError(t, err)
			for _, field := range test.want {
				assert.Contains(t, string(contents), "given "+field)
			}
		})
	}

	t.Run("stopping there writes nothing", func(t *testing.T) {
		run := startTyping(t, constants.KeycloakModeManaged)
		delete(run.repo, sealedIn)
		askLostSecretFn = func(context.Context, lostSecret) (string, error) { return "", huh.ErrUserAborted }

		_, err := run.get(t)
		require.ErrorIs(t, err, huh.ErrUserAborted)
		run.wroteNothing(t)
	})
}

func TestLostSecretQuestion(t *testing.T) {
	startTyping(t, constants.KeycloakModeManaged)
	for _, secret := range parser.NeededSecrets() {
		if !secret.MadeUp {
			continue
		}
		t.Run(secret.Field, func(t *testing.T) {
			picked := lostSecretPaste
			view := lostSecretQuestion(lostSecret{secret, "the keys don't open it"}, &picked).View()

			assert.Contains(t, view, secret.Field)
			assert.Contains(t, view, "the keys don't open it")
			assert.Contains(t, view, "Paste it")
			assert.Contains(t, view, "Stop")
			canBeNew := secret.Field != "keycloak.adminPassword" && secret.Field != "keycloak.netBirdBackendClientSecret"
			assert.Equal(t, canBeNew, strings.Contains(view, "Make a new one"))
		})
	}
}

func TestTypedSecretsStopWithoutKubeAidConfig(t *testing.T) {
	run := startTyping(t, constants.KeycloakModeManaged)
	openOwnConfigRepoFn = func(context.Context, string) (configRepo, error) { return nil, errors.New("no route") }

	_, err := run.get(t)
	require.ErrorContains(t, err, "no route")
	assert.Empty(t, run.problems)
	run.wroteNothing(t)
}

func TestTypedSecretsAskAgainWhenTheKeysCantBeRead(t *testing.T) {
	run := startTyping(t, constants.KeycloakModeExternal)
	tries := 0
	run.ReadKeyBackups = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
		tries++
		if tries == 1 {
			return nil, errors.New("access denied")
		}
		if tries == 2 {
			return nil, nil
		}
		return run.backups, nil
	}

	_, err := run.get(t)
	require.NoError(t, err)
	require.Len(t, run.problems, 3)
	assert.Empty(t, run.problems[0])
	assert.Contains(t, run.problems[1], "demo-keys: access denied")
	assert.Contains(t, run.problems[2], "demo-keys: there are none")
}

// Keys that read the bucket but find no key backups, which are in a folder of it: other keys won't
// help, so it says to name the folder.
func TestTypedSecretsNameTheKeyBackupsFolder(t *testing.T) {
	run := startTyping(t, constants.KeycloakModeExternal)
	run.ReadKeyBackups = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) { return nil, nil }
	run.KeyBackupsHint = func(context.Context) string { return "\n  It has 1 folder: sealed-secret/." }

	_, err := run.get(t)
	require.EqualError(t, err, "Can't read the backups of the sealed-secrets keys in demo-keys: there are none.\n"+
		"  It has 1 folder: sealed-secret/.")
	assert.Len(t, run.problems, 1, "the keys aren't asked for again")
	run.wroteNothing(t)
}

func TestCancelledSecretsChangeNothing(t *testing.T) {
	cancelled := func(context.Context, *config.SecretsConfig, string) error { return huh.ErrUserAborted }
	for name, change := range map[string]func(){
		"stop": func() {
			askSecretsSourceFn = func(context.Context, []string) (secretsSource, error) { return secretsNone, nil }
		},
		"at the login": func() { askLoginFn = cancelled },
		"at the file": func() {
			askSecretsSourceFn = func(context.Context, []string) (secretsSource, error) { return secretsFromFile, nil }
			askSecretsFileFn = func(context.Context) ([]byte, error) { return nil, huh.ErrUserAborted }
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := startTyping(t, constants.KeycloakModeManaged)
			change()
			_, err := run.get(t)
			require.ErrorIs(t, err, huh.ErrUserAborted)
			run.wroteNothing(t)
		})
	}
}

func TestSecretsFromAFile(t *testing.T) {
	useFile := func(t *testing.T) string {
		t.Helper()
		home := useMachine(t)
		origSource, origFile := askSecretsSourceFn, askSecretsFileFn
		t.Cleanup(func() { askSecretsSourceFn, askSecretsFileFn = origSource, origFile })
		askSecretsSourceFn = func(context.Context, []string) (secretsSource, error) { return secretsFromFile, nil }
		askSecretsFileFn = func(context.Context) ([]byte, error) { return readSecretsCopy(" ~/copy.yaml ") }
		put(t, "# mine\n"+fits, home, "copy.yaml")
		return home
	}
	get := func(directory string) error {
		globals.ConfigsDirectory = directory
		return getSecretsConfig(context.Background(), &Recovery{}, directory)
	}

	t.Run("into the configs directory", func(t *testing.T) {
		home := useFile(t)
		require.NoError(t, get(filepath.Join(home, "configs")))
		contents, err := os.ReadFile(filepath.Join(home, "configs/secrets.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "# mine\n"+fits, string(contents))
		assert.Empty(t, globals.SecretsDirectory)
	})

	t.Run("not into a checkout", func(t *testing.T) {
		home := useFile(t)
		put(t, "", home, "repo/.git/HEAD")
		folder := filepath.Join(home, "repo/k8s/demo")
		require.NoError(t, get(folder))
		assert.NoFileExists(t, filepath.Join(folder, "secrets.yaml"))
		assert.FileExists(t, filepath.Join(home, inHome))
		assert.Equal(t, filepath.Join(home, inHome), globals.SecretsConfigFilePath())
	})

	t.Run("never over one that's there", func(t *testing.T) {
		home := useFile(t)
		put(t, "", home, "repo/.git/HEAD")
		file := put(t, unfit, home, inHome)
		err := get(filepath.Join(home, "repo/k8s/demo"))
		require.ErrorContains(t, err, "doesn't overwrite it")
		require.ErrorContains(t, err, "it has no hetzner.apiToken")
		contents, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, unfit, string(contents))
		require.ErrorIs(t, writeNewFile(file, []byte("x")), os.ErrExist)
	})
}

func TestMissingSecretsWithoutAsking(t *testing.T) {
	for name, terminal := range map[string]bool{"no terminal": false, "--yes": true} {
		t.Run(name, func(t *testing.T) {
			home := useMachine(t)
			stdinIsTerminal = func() bool { return terminal }
			globals.ConfigsDirectory = filepath.Join(home, "configs")

			err := getSecretsConfig(context.Background(), &Recovery{Yes: terminal}, globals.ConfigsDirectory)
			require.ErrorContains(t, err, filepath.Join(home, "configs/secrets.yaml")+" is missing: put your copy")
			require.ErrorContains(t, err, "Looked in:\n  ~/configs/secrets.yaml\n  ~/"+inHome)
		})
	}
}
