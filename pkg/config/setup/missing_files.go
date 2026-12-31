// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/google/renameio"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/config/prompt"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
)

// Tests replace these.
var (
	askMissingFileFn = prompt.AskMissingFile
	newArgoCDKeyFn   = prompt.NewArgoCDKey
)

const (
	privateKeyField = "privateKeyFilePath"
	useAgentField   = "useSSHAgent"
	deployKeys      = "cluster.argoCD.deployKeys."
	yamlTrue        = "true"
	gitName         = "git"
)

// namedFiles are the files general.yaml names besides SSH keys.
var namedFiles = map[string]string{
	"git.caBundlePath": "The CA certificate for git",
	"obmondo.certPath": "The Obmondo certificate",
	"obmondo.keyPath":  "The Obmondo certificate's key",
	"cloud.azure.workloadIdentity.openIDProviderSSHKeyPair.publicKeyFilePath": "The OpenID provider's public key",
}

// missingFile is a file general.yaml names that isn't on this machine.
type missingFile struct {
	prompt.MissingFile

	// loginTo is what a login key is for. fork is the repo that Argo CD's key reads.
	loginTo []string
	fork    string

	// namedAt are the mappings in general.yaml that name it, under field.
	namedAt []*yaml.Node
	field   string
}

// findMissingFiles asks where the files are that general.yaml names and this machine doesn't have: a
// general.yaml from kubeaid-config names the ones on the computer that bootstrapped the cluster. The
// answers go into general.yaml, unless that's in a git checkout.
func (r *Recovery) findMissingFiles(ctx context.Context) error {
	var root yaml.Node
	if err := yaml.Unmarshal(config.GeneralConfigFileContents, &root); err != nil {
		return fmt.Errorf("parsing general.yaml: %w", err)
	}
	gitKeyChanged := fetchKeyFile != "" && useKeyFileForGit(&root, fetchKeyFile)
	var missing []*missingFile
	addMissing(&root, "", &missing)
	if len(missing) == 0 {
		if gitKeyChanged {
			return useAnswers(ctx, &root)
		}
		return nil
	}
	if r.Yes || !stdinIsTerminal() {
		return missingFilesError(missing)
	}

	for _, file := range missing {
		if fetchKeyFile != "" && slices.Equal(file.loginTo, []string{gitName}) {
			file.use(prompt.FoundFile{Path: fetchKeyFile})
			continue
		}
		found, err := askMissingFileFn(ctx, file.MissingFile)
		if err != nil {
			return err
		}
		if found.MakeNew {
			forks := config.ParsedGeneralConfig.Forks
			repoURL := forks.KubeaidConfigFork.URL
			if file.fork == "kubeaid" {
				repoURL = forks.KubeaidFork.URL
			}
			if found.Path, err = newArgoCDKeyFn(ctx, config.ParsedGeneralConfig.Cluster.Name, repoURL); err != nil {
				return err
			}
		}
		file.use(found)
	}
	return useAnswers(ctx, &root)
}

// useKeyFileForGit has git use keyFile, the key that fetched general.yaml, where general.yaml says
// to use the SSH agent: this machine has none, or the key wouldn't have been asked for. It reports
// whether it changed root.
func useKeyFileForGit(root *yaml.Node, keyFile string) bool {
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return false
	}
	git := valueOf(root.Content[0], gitName)
	if git == nil || git.Kind != yaml.MappingNode {
		return false
	}
	agent := valueOf(git, useAgentField)
	if agent == nil || agent.Value != yamlTrue {
		return false
	}
	agent.Value = "false"
	if key := valueOf(git, privateKeyField); key != nil {
		key.Kind, key.Tag, key.Value = yaml.ScalarNode, "!!str", keyFile
		return true
	}
	git.Content = append(git.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: privateKeyField},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: keyFile})
	return true
}

// addMissing adds the files that node, at path in general.yaml, names and this machine doesn't have.
func addMissing(node *yaml.Node, path string, missing *[]*missingFile) {
	if node.Kind != yaml.MappingNode {
		for _, child := range node.Content {
			addMissing(child, path, missing)
		}
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		field, value := node.Content[i].Value, node.Content[i+1]
		at := strings.TrimPrefix(path+"."+field, ".")
		if value.Kind != yaml.ScalarNode {
			addMissing(value, at, missing)
			continue
		}
		file := namedFile(node, at, field)
		if file == nil || value.Value == "" || onThisMachine(value.Value) {
			continue
		}
		file.Path, file.field, file.namedAt = value.Value, field, []*yaml.Node{node}
		*missing = merge(*missing, file)
	}
}

// namedFile is what the field at names, or nil when that isn't a file on the operator's machine.
func namedFile(mapping *yaml.Node, at, field string) *missingFile {
	if what := namedFiles[at]; what != "" {
		return &missingFile{MissingFile: prompt.MissingFile{What: what}}
	}
	if field != privateKeyField {
		return nil
	}
	if agent := valueOf(mapping, useAgentField); agent != nil && agent.Value == yamlTrue {
		return nil
	}
	if fork, ok := strings.CutPrefix(at, deployKeys); ok {
		fork = strings.TrimSuffix(fork, "."+field)
		repo := map[string]string{"kubeaid": "KubeAid", "kubeaidConfig": "kubeaid-config"}[fork]
		return &missingFile{
			MissingFile: prompt.MissingFile{What: "Argo CD's key for " + repo, Key: true, CanNew: true}, fork: fork,
		}
	}
	if strings.HasSuffix(at, "openIDProviderSSHKeyPair."+field) {
		return &missingFile{MissingFile: prompt.MissingFile{What: "The OpenID provider's private key", Key: true}}
	}
	use := "the servers"
	if at == "git."+field {
		use = gitName
	}
	return &missingFile{MissingFile: prompt.MissingFile{What: "The key for " + use, Key: true, CanAgent: true}, loginTo: []string{use}}
}

// merge adds file, or its place in general.yaml to the same login key, so that's asked for once.
func merge(missing []*missingFile, file *missingFile) []*missingFile {
	index := slices.IndexFunc(missing, func(other *missingFile) bool {
		return file.CanAgent && other.CanAgent && other.Path == file.Path
	})
	if index < 0 {
		return append(missing, file)
	}
	same := missing[index]
	same.namedAt = append(same.namedAt, file.namedAt...)
	if !slices.Contains(same.loginTo, file.loginTo[0]) {
		same.loginTo = append(same.loginTo, file.loginTo[0])
		same.What = "The key for " + strings.Join(same.loginTo, " and ")
	}
	return missing
}

func onThisMachine(name string) bool {
	file, err := utils.ToAbsolutePath(name)
	if err != nil {
		return false
	}
	_, err = os.Stat(file)
	return err == nil
}

// use puts the answer everywhere general.yaml names the file.
func (f *missingFile) use(found prompt.FoundFile) {
	for _, mapping := range f.namedAt {
		if !found.Agent {
			valueOf(mapping, f.field).SetString(found.Path)
			continue
		}
		index := slices.IndexFunc(mapping.Content, func(node *yaml.Node) bool { return node.Value == f.field })
		mapping.Content = slices.Delete(mapping.Content, index, index+2)
		agent := valueOf(mapping, useAgentField)
		if agent == nil {
			agent = &yaml.Node{}
			mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: useAgentField}, agent)
		}
		agent.Kind, agent.Tag, agent.Value = yaml.ScalarNode, "!!bool", yamlTrue
	}
}

func valueOf(mapping *yaml.Node, field string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == field {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func missingFilesError(missing []*missingFile) error {
	var lines []string
	for _, file := range missing {
		lines = append(lines, file.What+": "+file.Path)
	}
	failure.MarkConfigMistake()
	return fmt.Errorf("%s names files that aren't on this machine. Nothing was changed. Set their paths there, "+
		"or run recover in a terminal without --yes, and it asks for them:\n  %s",
		globals.GeneralConfigFilePath(), strings.Join(lines, "\n  "))
}

// indentOf is how far general.yaml indents its first section.
func indentOf(root *yaml.Node) int {
	for _, section := range root.Content[0].Content {
		if section.Kind == yaml.MappingNode && len(section.Content) > 0 && section.Style&yaml.FlowStyle == 0 {
			return section.Content[0].Column - 1
		}
	}
	return 2
}

// useAnswers has the rest of the run use the changed general.yaml, and saves it.
func useAnswers(ctx context.Context, root *yaml.Node) error {
	var contents bytes.Buffer
	encoder := yaml.NewEncoder(&contents)
	encoder.SetIndent(indentOf(root))
	if err := encoder.Encode(root); err != nil {
		return fmt.Errorf("writing general.yaml: %w", err)
	}

	file := globals.GeneralConfigFilePath()
	inCheckout, err := insideGitCheckout(globals.ConfigsDirectory)
	if err != nil {
		return err
	}
	if inCheckout {
		fmt.Fprintf(os.Stderr, "Using these files for this run only: %s is in a git checkout, so it stays as it is.\n",
			failure.DisplayPath(file))
	} else {
		if err := renameio.WriteFile(file, contents.Bytes(), 0o600); err != nil {
			return fmt.Errorf("writing %s: %w", file, err)
		}
		fmt.Fprintf(os.Stderr, "Saved where these files are in %s\n", failure.DisplayPath(file))
	}

	// What the answers took out of general.yaml mustn't stay.
	*config.ParsedGeneralConfig = config.GeneralConfig{}
	parser.UseGeneralConfig(ctx, contents.Bytes())
	return nil
}
