// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	coreV1 "k8s.io/api/core/v1"
	k8sYAML "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/keyutil"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// sealedSecretKindLine tells a SealedSecret's manifest from a file that only mentions one.
var sealedSecretKindLine = regexp.MustCompile(`(?m)^\s*"?kind"?:\s*["']?SealedSecret\b`)

// ReadSealedSecrets reads every SealedSecret in dir and the folders below it.
func ReadSealedSecrets(dir string) ([]sealedSecretsV1Aplha1.SealedSecret, error) {
	var files []string
	err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() && slices.Contains([]string{".yaml", ".yml", ".json"}, filepath.Ext(file)) {
			files = append(files, file)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var found []sealedSecretsV1Aplha1.SealedSecret
	for _, file := range files {
		contents, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if !sealedSecretKindLine.Match(contents) {
			continue
		}
		inFile, err := DecodeSealedSecrets(contents)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", file, err)
		}
		for i := range inFile {
			// kubeaid-config keeps them in a folder per namespace.
			if inFile[i].Namespace == "" {
				inFile[i].Namespace = filepath.Base(filepath.Dir(file))
			}
		}
		found = append(found, inFile...)
	}
	return found, nil
}

// SealedSecretNamespaces returns the namespaces that sealed targets, sorted and without
// repeats, leaving out the ones in alreadyCreated. ReadSealedSecrets gives a SealedSecret
// in a folder without a namespace the folder's name, so every entry has one unless the file
// sits at the top of the cluster folder.
func SealedSecretNamespaces(sealed []sealedSecretsV1Aplha1.SealedSecret, alreadyCreated []string) []string {
	skip := make(map[string]bool, len(alreadyCreated)+len(sealed))
	for _, namespace := range alreadyCreated {
		skip[namespace] = true
	}
	var namespaces []string
	for i := range sealed {
		namespace := sealed[i].Namespace
		if namespace == "" || skip[namespace] {
			continue
		}
		skip[namespace] = true
		namespaces = append(namespaces, namespace)
	}
	slices.Sort(namespaces)
	return namespaces
}

// EnsureSealedSecretNamespaces creates the namespaces that the SealedSecrets in dir
// target, skipping the namespaces already created.
func EnsureSealedSecretNamespaces(ctx context.Context, dir string, clusterClient client.Client, alreadyCreated []string) error {
	sealed, err := ReadSealedSecrets(dir)
	if err != nil {
		return fmt.Errorf("reading SealedSecrets: %w", err)
	}
	for _, namespace := range SealedSecretNamespaces(sealed, alreadyCreated) {
		if err := CreateNamespace(ctx, namespace, clusterClient); err != nil {
			return fmt.Errorf("creating namespace %q: %w", namespace, err)
		}
	}
	return nil
}

// DecodeSealedSecrets reads the SealedSecrets in a manifest.
func DecodeSealedSecrets(contents []byte) ([]sealedSecretsV1Aplha1.SealedSecret, error) {
	var found []sealedSecretsV1Aplha1.SealedSecret
	decoder := k8sYAML.NewYAMLOrJSONDecoder(bytes.NewReader(contents), 4096)
	for {
		var sealed sealedSecretsV1Aplha1.SealedSecret
		err := decoder.Decode(&sealed)
		if errors.Is(err, io.EOF) {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
		if sealed.Kind == "SealedSecret" {
			found = append(found, sealed)
		}
	}
}

// SealedSecretsThatDontOpen names the SealedSecrets no key in the backups decrypts, as
// namespace/name. What it decrypts is dropped at once.
func SealedSecretsThatDontOpen(sealed []sealedSecretsV1Aplha1.SealedSecret, backups []SealedSecretsKeyBackup) ([]string, error) {
	keys := map[string]*rsa.PrivateKey{}
	for _, backup := range backups {
		if err := addPrivateKeys(keys, backup.Content); err != nil {
			return nil, fmt.Errorf("reading the keys in %s: %w", backup.Name, err)
		}
	}

	var closed []string
	for i := range sealed {
		secret := sealed[i].DeepCopy()
		// Only whether the values decrypt matters, not what a template makes of them.
		secret.Spec.Template.Data = nil
		if _, err := secret.Unseal(scheme.Codecs, keys); err != nil {
			closed = append(closed, secret.Namespace+"/"+secret.Name)
		}
	}
	slices.Sort(closed)
	return closed, nil
}

// addPrivateKeys adds the keys of one backup. Each backup holds every key, so most are there already.
func addPrivateKeys(keys map[string]*rsa.PrivateKey, content []byte) error {
	decoder := k8sYAML.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
	for {
		var secret coreV1.Secret
		err := decoder.Decode(&secret)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		pem, found := secret.Data[coreV1.TLSPrivateKeyKey]
		if !found {
			continue
		}
		parsed, err := keyutil.ParsePrivateKeyPEM(pem)
		if err != nil {
			return fmt.Errorf("the key in %s: %w", secret.Name, err)
		}
		key, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return fmt.Errorf("the key in %s isn't an RSA key", secret.Name)
		}
		keys[key.N.String()] = key
	}
}
