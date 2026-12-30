// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"cmp"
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
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	repourl "github.com/Obmondo/clusteraid/pkg/repository/url"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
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
	configRepoAuthFn = configRepoAuth
	stdinIsTerminal  = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) } //nolint:gosec // G115: file descriptors fit an int.
	askSourceFn      = askSource

	openOwnConfigRepoFn = openOwnConfigRepo
	askClusterFolderFn  = askClusterFolder
	askKeyFileFn        = askKeyFile
)

// Recovery is what `cluster recover` needs to start on a machine without the cluster's config files:
// the laptop is gone, or another operator runs it.
type Recovery struct {
	Source KubeAidConfigSource

	// Yes is set when recover shouldn't ask.
	Yes bool

	// ReadKeyBackups reads the backups of the sealed-secrets keys, with the login in
	// config.ParsedSecretsConfig.
	ReadKeyBackups func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error)

	// KeyBackupsHint says where the key backups may be, when the bucket holds none at its top
	// level, or "".
	KeyBackupsHint func(context.Context) string

	// Check says, from general.yaml alone, why the recovery can't run, or what it can't do.
	Check func() (refusal, warning string)

	// repo is kubeaid-config, once general.yaml was fetched from it.
	repo configRepo
}

// PrepareRecover is Prepare for `cluster recover`. It fetches a missing general.yaml from
// kubeaid-config, and asks for a missing secrets.yaml.
func PrepareRecover(ctx context.Context, recovery Recovery) error {
	parser.NeverMakeUpSecrets = true
	return prepare(ctx, &recovery)
}

func (r *Recovery) checkBeforeAsking() error {
	if r.Check == nil {
		return nil
	}
	refusal, warning := r.Check()
	if refusal != "" {
		failure.MarkConfigMistake()
		return errors.New(refusal)
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, ui.Warning("⚠ "+warning))
	}
	return nil
}

// getGeneral finds general.yaml, or fetches the copy bootstrap committed to kubeaid-config.
func (r *Recovery) getGeneral(ctx context.Context) error {
	var ask func([]string) (string, error)
	if !r.Yes && stdinIsTerminal() {
		ask = func(folders []string) (string, error) { return askClusterFolderFn(ctx, folders) }
	}
	found, err := findGeneralConfig(r.Source.Folder, ask)
	if found || err != nil {
		return err
	}

	source := r.Source
	source.Folder = cmp.Or(source.Folder, defaultFolder())
	content, from, err := r.fetchGeneralConfig(ctx, source)
	if err != nil {
		return fmt.Errorf("fetching general.yaml from kubeaid-config: %w", err)
	}
	if err := writeFetched(content); err != nil {
		return err
	}
	slog.InfoContext(ctx, "Fetched general.yaml from kubeaid-config",
		slog.String("from", from), slog.String("to", globals.GeneralConfigFilePath()))
	fmt.Fprintf(os.Stderr, "Fetched %s from kubeaid-config into %s\n", from, globals.GeneralConfigFilePath())
	return nil
}

// writeFetched writes general.yaml to the configs directory, or to the cluster's own one when that's
// in a git checkout.
func writeFetched(content []byte) error {
	var general struct {
		Cluster struct {
			Name string `yaml:"name"`
		} `yaml:"cluster"`
	}
	if err := yaml.Unmarshal(content, &general); err != nil {
		return fmt.Errorf("parsing the general.yaml in kubeaid-config: %w", err)
	}
	directory, err := directoryForSecrets(general.Cluster.Name)
	if err != nil {
		return err
	}

	globals.ConfigsDirectory, globals.GeneralConfigFileName = directory, generalConfigName
	err = writeNewFile(globals.GeneralConfigFilePath(), content)
	if errors.Is(err, fs.ErrExist) {
		failure.MarkConfigMistake()
		return fmt.Errorf("%s has its own configs directory already. Run recover with --%s %s, without --%s",
			general.Cluster.Name, constants.FlagNameClusterName, general.Cluster.Name, constants.FlagNameConfigsDirectory)
	}
	return err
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
func (r *Recovery) fetchGeneralConfig(ctx context.Context, source KubeAidConfigSource) (content []byte, found string, err error) {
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

	// Without an SSH agent this asks for a key file, so it comes before the spinner.
	auth, err := configRepoAuthFn(source.RepoURL)
	if err != nil {
		return nil, "", fmt.Errorf("reading %s: %w", source.RepoURL, err)
	}
	var repo configRepo
	progress.While(os.Stderr, "Fetching general.yaml from kubeaid-config", func() {
		repo, err = openConfigRepoFn(ctx, source.RepoURL, auth)
	})
	if err != nil {
		return nil, "", fmt.Errorf("reading %s: %w", source.RepoURL, err)
	}

	r.repo = repo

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

// sourceDescription is the text above the questions: problem, or else what recover fetches, and what
// it doesn't.
func sourceDescription(problem string) string {
	description := cmp.Or(problem, "Recover fetches the copy bootstrap committed to kubeaid-config.")
	if _, err := os.Stat(globals.SecretsConfigFilePath()); !errors.Is(err, fs.ErrNotExist) {
		return description
	}
	return description + "\nYou also need your copy of secrets.yaml, or its values. Recover asks for them next."
}

// askSource asks for the repository and folder, filled in with what's known. problem, when set,
// says why it asks again.
func askSource(source KubeAidConfigSource, problem string) (KubeAidConfigSource, error) {
	err := ui.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title(fmt.Sprintf("No general.yaml for %s here. Fetch it from kubeaid-config?", clusterLabel(source))).
				Description(sourceDescription(problem)),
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

// openConfigRepo clones the newest commit of kubeaid-config's default branch into memory, with the
// login from configRepoAuth: nothing lands on disk. Over SSH it checks the host against the
// operator's known_hosts, as git does.
func openConfigRepo(ctx context.Context, repoURL string, auth transport.AuthMethod) (configRepo, error) {
	return cloneConfigRepo(ctx, repoURL, auth)
}

// openOwnConfigRepo is openConfigRepo with the login in the parsed general.yaml.
func openOwnConfigRepo(ctx context.Context, repoURL string) (configRepo, error) {
	endpoint, err := transport.NewEndpoint(repoURL)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", repoURL, err)
	}
	if endpoint.Protocol != "ssh" {
		return cloneConfigRepo(ctx, repoURL, nil)
	}
	// It writes a known_hosts file there.
	if err := utils.InitTempDir(ctx); err != nil {
		return nil, err
	}
	auth, err := git.GitAuthMethod(ctx)
	if err != nil {
		return nil, err
	}
	return cloneConfigRepo(ctx, repoURL, auth)
}

func cloneConfigRepo(ctx context.Context, repoURL string, auth transport.AuthMethod) (configRepo, error) {
	releaseTouch := func() {}
	if _, usesAgent := auth.(*gossh.PublicKeysCallback); usesAgent {
		releaseTouch = progress.FromCtx(ctx).RequestYubiKeyTouch("read " + repoShortName(repoURL))
	}
	repo, err := goGit.CloneContext(ctx, memory.NewStorage(), nil, &goGit.CloneOptions{
		URL:          repoURL,
		Auth:         auth,
		Depth:        1,
		SingleBranch: true,
		Tags:         goGit.NoTags,
	})
	releaseTouch()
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

// repoShortName is "owner/repo", or the whole URL when it has another shape.
func repoShortName(repoURL string) string {
	parsed, err := repourl.Parse(repoURL)
	if err != nil {
		return repoURL
	}
	return parsed.Owner + "/" + parsed.Repository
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
	if err == nil {
		return auth, nil
	}
	// No SSH agent: a key file works too, as it does for bootstrap.
	if !stdinIsTerminal() {
		failure.MarkConfigMistake()
		return nil, fmt.Errorf("reading kubeaid-config over SSH needs a key that can read it, and there's no SSH agent "+
			"(%w). Load the key with ssh-add, then run recover again", err)
	}
	keyFile, err := askKeyFileFn(repoShortName(repoURL))
	if err != nil {
		return nil, err
	}
	keyAuth, err := gossh.NewPublicKeysFromFile(user, keyFile, "")
	if err != nil {
		failure.MarkConfigMistake()
		return nil, fmt.Errorf("reading the key %s: %w. A key with a passphrase works from the SSH agent: load it "+
			"with ssh-add, then run recover again", keyFile, err)
	}
	fetchKeyFile = keyFile
	return keyAuth, nil
}

// fetchKeyFile is the key file that read kubeaid-config, when there was no SSH agent. If
// general.yaml's key for git isn't on this machine, it's this one, so it isn't asked for again.
var fetchKeyFile string

// askKeyFile asks for the private key that reads kubeaid-config, when there's no SSH agent. It
// returns the key's absolute path.
func askKeyFile(repo string) (string, error) {
	keyFile := parser.DefaultSSHPrivateKeyPath
	err := ui.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Private SSH key that can read " + repo).
			Description("There's no SSH agent. Give the key's file, or load it with ssh-add and run recover again.").
			Value(&keyFile).
			Validate(parser.ValidateSSHPrivateKeyAtPath),
	)).Run()
	if err != nil {
		return "", err
	}
	return utils.ToAbsolutePath(strings.TrimSpace(keyFile))
}
