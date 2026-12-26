// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/charmbracelet/huh"
	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gossh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
	"golang.org/x/term"

	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// committedGeneralConfigNames are the names bootstrap commits general.yaml under in a cluster's
// kubeaid-config folder, newest first: clusters last bootstrapped before the rename to ClusterAid
// still have the second.
var committedGeneralConfigNames = []string{
	"clusteraid.general.yaml",
	"kubeaid-cli.general.yaml",
}

// KubeAidConfigSource says where to fetch a cluster's general.yaml from, from the recover flags.
// Either may be empty; what's missing is asked for on a terminal.
type KubeAidConfigSource struct {
	// RepoURL is the kubeaid-config repository.
	RepoURL string

	// Folder is the cluster's folder under k8s/. Defaults to the cluster's name.
	Folder string
}

// configRepo is kubeaid-config, as far as fetching general.yaml needs it.
type configRepo interface {
	// File returns the file's content, or fs.ErrNotExist.
	File(path string) ([]byte, error)

	// Folders lists the folders under k8s/ that hold a committed general.yaml.
	Folders() []string
}

var (
	openConfigRepoFn = openConfigRepo
	stdinIsTerminal  = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) } //nolint:gosec // G115: file descriptors fit an int.
	askSourceFn      = askSource
)

// FetchMissingGeneralConfig lets `cluster recover` start on a machine without the cluster's
// general.yaml: the laptop is gone, or another operator runs it. It fetches the copy bootstrap
// committed to kubeaid-config into the configs directory. It does nothing when general.yaml is
// already there.
func FetchMissingGeneralConfig(ctx context.Context, source KubeAidConfigSource) error {
	if err := parser.ResolveConfigsDirectory(ctx); err != nil {
		failure.MarkConfigMistake()
		return fmt.Errorf("resolving config source: %w", err)
	}

	generalPath := globals.GeneralConfigFilePath()
	_, err := os.Stat(generalPath)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("checking %s: %w", generalPath, err)
	}

	if source.Folder == "" {
		source.Folder = defaultFolder()
	}

	content, found, err := fetchGeneralConfig(ctx, source)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(globals.ConfigsDirectory, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", globals.ConfigsDirectory, err)
	}
	if err := os.WriteFile(generalPath, content, 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", generalPath, err)
	}

	slog.InfoContext(ctx, "Fetched general.yaml from kubeaid-config",
		slog.String("from", found), slog.String("to", generalPath))
	fmt.Fprintf(os.Stderr, "Fetched %s from kubeaid-config into %s\n", found, generalPath)

	return checkSecretsConfig()
}

// defaultFolder is the cluster's name: from --cluster-name, or from a configs directory under the
// per-user root.
func defaultFolder() string {
	if globals.ClusterName != "" {
		return globals.ClusterName
	}
	return clusterdir.OwnerOfConfigs(globals.ConfigsDirectory)
}

// fetchGeneralConfig returns the committed general.yaml and the path it was found at. Without a
// terminal, the repository and folder must come from the flags.
func fetchGeneralConfig(ctx context.Context, source KubeAidConfigSource) (content []byte, found string, err error) {
	terminal := stdinIsTerminal()
	if terminal {
		if source, err = askSourceFn(source, ""); err != nil {
			return nil, "", err
		}
	}
	if source.RepoURL == "" {
		failure.MarkConfigMistake()
		return nil, "", fmt.Errorf("no general.yaml in %s, and no kubeaid-config to fetch it from: "+
			"pass --%s (and --%s, when the cluster's folder isn't its name)",
			globals.ConfigsDirectory, constants.FlagNameKubeAidConfigURL, constants.FlagNameKubeAidConfigFolder)
	}

	repo, err := openConfigRepoFn(ctx, source.RepoURL)
	if err != nil {
		return nil, "", fmt.Errorf("reading %s: %w", source.RepoURL, err)
	}

	for {
		content, found, err := committedGeneralConfig(repo, source.Folder)
		if !errors.Is(err, fs.ErrNotExist) {
			return content, found, err
		}

		notFound := notFoundInRepoMessage(source, repo.Folders())
		if !terminal {
			return nil, "", errors.New(notFound)
		}
		if source, err = askSourceFn(source, notFound); err != nil {
			return nil, "", err
		}
	}
}

// committedGeneralConfig returns the first of committedGeneralConfigNames in the folder.
func committedGeneralConfig(repo configRepo, folder string) ([]byte, string, error) {
	if folder == "" {
		return nil, "", fs.ErrNotExist
	}

	for _, name := range committedGeneralConfigNames {
		filePath := path.Join("k8s", folder, name)
		content, err := repo.File(filePath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("reading %s: %w", filePath, err)
		}
		return content, filePath, nil
	}
	return nil, "", fs.ErrNotExist
}

func notFoundInRepoMessage(source KubeAidConfigSource, folders []string) string {
	message := fmt.Sprintf("%s has no k8s/%s/%s", source.RepoURL, source.Folder, committedGeneralConfigNames[0])
	if source.Folder == "" {
		message = fmt.Sprintf("which folder under k8s/ in %s is the cluster's?", source.RepoURL)
	}
	if len(folders) == 0 {
		return message + ", and no folder under k8s/ has one"
	}
	return message + ". Folders that have one: " + strings.Join(folders, ", ")
}

// askSource asks for the repository and folder, filled in with what's known. problem, when set,
// says why it asks again.
func askSource(source KubeAidConfigSource, problem string) (KubeAidConfigSource, error) {
	description := "Recover fetches the copy bootstrap committed to kubeaid-config."
	if problem != "" {
		description = problem
	}

	err := ui.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title(fmt.Sprintf("No general.yaml for %s here. Fetch it from kubeaid-config?", clusterLabel(source))).
				Description(description),
			huh.NewInput().
				Title("Repository").
				Value(&source.RepoURL).
				Validate(requireValue("the kubeaid-config repository")),
			huh.NewInput().
				Title("Folder under k8s/").
				Value(&source.Folder).
				Validate(requireValue("the cluster's folder")),
		),
	).Run()
	return source, err
}

func clusterLabel(source KubeAidConfigSource) string {
	if globals.ClusterName != "" {
		return globals.ClusterName
	}
	if source.Folder != "" {
		return source.Folder
	}
	return "this cluster"
}

func requireValue(what string) func(string) error {
	return func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("enter %s", what)
		}
		return nil
	}
}

// checkSecretsConfig stops when secrets.yaml is missing: recover never makes up the secrets
// bootstrap generated, because new ones wouldn't match the restored data.
func checkSecretsConfig() error {
	secretsPath := globals.SecretsConfigFilePath()
	_, err := os.Stat(secretsPath)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("checking %s: %w", secretsPath, err)
	}
	return fmt.Errorf("%s is missing: put your copy of the cluster's secrets.yaml there "+
		"(from your password store), then run recover again. Recover can't make up the secrets "+
		"bootstrap generated: new ones wouldn't match the restored data", secretsPath)
}

// gitRepo is kubeaid-config's newest commit on its default branch, held in memory.
type gitRepo struct {
	tree *object.Tree
}

func (r gitRepo) File(filePath string) ([]byte, error) {
	file, err := r.tree.File(filePath)
	if errors.Is(err, object.ErrFileNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}

	content, err := file.Contents()
	if err != nil {
		return nil, err
	}
	return []byte(content), nil
}

func (r gitRepo) Folders() []string {
	k8s, err := r.tree.Tree("k8s")
	if err != nil {
		return nil
	}

	folders := []string{}
	for _, entry := range k8s.Entries {
		if entry.Mode.IsFile() {
			continue
		}
		if _, _, err := committedGeneralConfig(r, entry.Name); err == nil {
			folders = append(folders, entry.Name)
		}
	}
	sort.Strings(folders)
	return folders
}

// openConfigRepo clones the newest commit of kubeaid-config's default branch into memory: nothing
// lands on disk. Over SSH it authenticates with the SSH agent and checks the host against the
// operator's known_hosts, as git does.
func openConfigRepo(ctx context.Context, repoURL string) (configRepo, error) {
	auth, err := configRepoAuth(repoURL)
	if err != nil {
		return nil, err
	}

	repo, err := goGit.CloneContext(ctx, memory.NewStorage(), nil, &goGit.CloneOptions{
		URL:          repoURL,
		Auth:         auth,
		Depth:        1,
		SingleBranch: true,
		Tags:         goGit.NoTags,
	})
	if err != nil {
		return nil, fmt.Errorf("cloning: %w", err)
	}

	head, err := repo.Head()
	if err != nil {
		return nil, fmt.Errorf("reading HEAD: %w", err)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, fmt.Errorf("reading commit %s: %w", head.Hash(), err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("reading commit %s: %w", head.Hash(), err)
	}
	return gitRepo{tree: tree}, nil
}

func configRepoAuth(repoURL string) (transport.AuthMethod, error) {
	endpoint, err := transport.NewEndpoint(repoURL)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", repoURL, err)
	}
	if endpoint.Protocol != "ssh" {
		return nil, nil
	}

	user := endpoint.User
	if user == "" {
		user = "git"
	}

	auth, err := gossh.NewSSHAgentAuth(user)
	if err != nil {
		return nil, fmt.Errorf("reading kubeaid-config over SSH needs a key that can read it, loaded in the SSH agent: %w", err)
	}
	return auth, nil
}
