// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/keyutil"
	"sigs.k8s.io/yaml"
)

func sealingKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pem, err := keyutil.MarshalPrivateKeyToPEM(key)
	require.NoError(t, err)
	backup, err := json.Marshal(coreV1.Secret{
		TypeMeta:   metaV1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metaV1.ObjectMeta{Name: "sealed-secrets-key"},
		Data:       map[string][]byte{coreV1.TLSPrivateKeyKey: pem},
	})
	require.NoError(t, err)
	return key, backup
}

// sealTo writes a SealedSecret to dir/namespace/name.yaml.
func sealTo(t *testing.T, dir string, key *rsa.PrivateKey, namespace, name string, keepNamespace bool) {
	t.Helper()
	sealed, err := sealedSecretsV1Aplha1.NewSealedSecret(scheme.Codecs, &key.PublicKey, &coreV1.Secret{
		ObjectMeta: metaV1.ObjectMeta{Namespace: namespace, Name: name},
		Data:       map[string][]byte{"password": []byte("made up")},
	})
	require.NoError(t, err)
	sealed.TypeMeta = metaV1.TypeMeta{APIVersion: "bitnami.com/v1alpha1", Kind: "SealedSecret"}
	if !keepNamespace {
		sealed.Namespace = ""
	}
	contents, err := yaml.Marshal(sealed)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, namespace), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, namespace, name+".yaml"), contents, 0o600))
}

func TestSealedSecretsThatDontOpen(t *testing.T) {
	dir := t.TempDir()
	oldKey, oldBackup := sealingKey(t)
	newKey, newBackup := sealingKey(t)
	sealTo(t, dir, oldKey, "netbird", "netbird", true)
	sealTo(t, dir, oldKey, "keycloak", "admin", false)
	sealTo(t, dir, newKey, "harbor", "core", true)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "values.yaml"), []byte("# a SealedSecret holds it\n{{ broken"), 0o600))

	sealed, err := ReadSealedSecrets(dir)
	require.NoError(t, err)
	require.Len(t, sealed, 3)

	backups := []SealedSecretsKeyBackup{{Name: "1.gz", Content: append(oldBackup, '\n')}}
	closed, err := SealedSecretsThatDontOpen(sealed, backups)
	require.NoError(t, err)
	assert.Equal(t, []string{"harbor/core"}, closed)

	backups = append(backups, SealedSecretsKeyBackup{Name: "2.gz", Content: append(append(oldBackup, '\n'), newBackup...)})
	closed, err = SealedSecretsThatDontOpen(sealed, backups)
	require.NoError(t, err)
	assert.Empty(t, closed)

	_, err = SealedSecretsThatDontOpen(sealed, []SealedSecretsKeyBackup{{Name: "bad.gz", Content: []byte("{not json")}})
	require.ErrorContains(t, err, "bad.gz")
}

func TestReadSealedSecretsRefusesABrokenOne(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "x.yaml"), []byte("kind: SealedSecret\n  spec: ["), 0o600))
	_, err := ReadSealedSecrets(dir)
	require.ErrorContains(t, err, "x.yaml")
}

func TestSealedSecretNamespaces(t *testing.T) {
	dir := t.TempDir()
	key, _ := sealingKey(t)
	// kubeaid-config keeps a SealedSecret for an app of the user's own in a folder
	// named after the namespace, and the namespace isn't there on a fresh cluster.
	sealTo(t, dir, key, "home-assistant", "admin", false)
	sealTo(t, dir, key, "monitoring", "obmondo-clientcert", true)
	sealTo(t, dir, key, "home-assistant", "backup", true)

	sealed, err := ReadSealedSecrets(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"home-assistant"},
		SealedSecretNamespaces(sealed, []string{"crossplane", "monitoring", "sealed-secrets"}))
	assert.Equal(t, []string{"home-assistant", "monitoring"}, SealedSecretNamespaces(sealed, nil))
	assert.Empty(t, SealedSecretNamespaces(nil, []string{"monitoring"}))
}
