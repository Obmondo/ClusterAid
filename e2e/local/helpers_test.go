// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

//go:build e2e_local

// Package local runs the clusteraid binary against a real machine : the k0s tests install k0s on it,
// the K3D tests run K3D in its Docker. They need root through sudo without a password, Docker, and
// the Gitea and RustFS from e2e/compose, as on a GitHub Actions runner. Run them on a machine you
// can throw away, never on your own.
package local

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes/k0s"
)

// The Gitea from e2e/compose, with the admin it creates.
const (
	giteaAPI      = "https://localhost:3000/api/v1"
	giteaUser     = "e2e-admin"
	giteaPassword = "password" // betterleaks:allow : the throwaway Gitea in e2e/compose
	giteaSSHPort  = "2222"
)

// The RustFS S3 store from e2e/compose, with the buckets it creates. It runs outside the clusters
// and survives deleting them, so recovery tests keep their backups in it.
const (
	s3AccessKey          = "e2e-access-key"
	s3SecretKey          = "e2e-secret-key" // betterleaks:allow : the throwaway RustFS in e2e/compose
	s3Region             = "us-east-1"
	s3BackupsBucket      = "e2e-backups"
	s3SealedSecretBucket = "e2e-sealed-secrets"
)

// s3Port is the host port RustFS listens on : E2E_S3_PORT, as in e2e/compose, or 9000.
func s3Port() string {
	if port := os.Getenv("E2E_S3_PORT"); port != "" {
		return port
	}
	return "9000"
}

// s3Endpoint is RustFS's address from this machine.
func s3Endpoint() string {
	return "http://localhost:" + s3Port()
}

// s3EndpointForClusters is RustFS's address from a cluster's pods : the host's address, like
// Gitea's. S3 clients must use path-style addressing with it.
func s3EndpointForClusters(t *testing.T) string {
	t.Helper()
	return "http://" + env(t, "E2E_GIT_HOST") + ":" + s3Port()
}

// newS3Client returns an S3 client for RustFS at endpoint, with path-style addressing.
func newS3Client(endpoint string) *s3.Client {
	return s3.New(s3.Options{
		Region:       s3Region,
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: s3AccessKey, SecretAccessKey: s3SecretKey}, nil
		}),
	})
}

// env returns the environment variable name, or fails the test when it isn't set.
func env(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("%s isn't set: see .github/workflows/e2e-local.yaml", name)
	}
	return value
}

// cluster is one cluster under test : its configs directory and the binary that runs it.
type cluster struct {
	t          *testing.T
	binary     string
	dir        string
	name       string
	k8sVersion string
}

// newCluster writes general.yaml and secrets.yaml for a Local cluster on distribution, with its own
// kubeaid-config repo in Gitea : clusteraid pushes with one key, Argo CD reads with a deploy key.
func newCluster(t *testing.T, name, distribution, k8sVersion string) *cluster {
	t.Helper()
	c := &cluster{
		t:          t,
		binary:     env(t, "E2E_CLUSTERAID"),
		dir:        t.TempDir(),
		name:       name,
		k8sVersion: k8sVersion,
	}
	gitHost := env(t, "E2E_GIT_HOST")

	pushKey := writeKeyPair(t, filepath.Join(c.dir, "push-key"))
	argoCDKey := writeKeyPair(t, filepath.Join(c.dir, "argocd-key"))
	repo := name + "-kubeaid-config"
	gitea(t, http.MethodPost, "/user/repos", map[string]any{
		"name": repo, "auto_init": true, "default_branch": "main", "private": true,
	})
	gitea(t, http.MethodPost, "/user/keys", map[string]any{"title": repo + "-push", "key": pushKey})
	gitea(t, http.MethodPost, "/repos/"+giteaUser+"/"+repo+"/keys", map[string]any{
		"title": "argocd", "key": argoCDKey, "read_only": true,
	})

	// All host key types the server offers: Gitea's built-in SSH server does not offer every type.
	scanned, err := exec.Command("ssh-keyscan", "-p", giteaSSHPort, gitHost).Output()
	require.NoError(t, err, "ssh-keyscan of Gitea")
	// ssh-keyscan exits 0 with no output when it gets no host key.
	var hostKeys []string
	for line := range strings.Lines(string(scanned)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Quoted: a line for a non-22 port starts with "[host]:port", a flow sequence in YAML.
		hostKeys = append(hostKeys, strconv.Quote(line))
	}
	require.NotEmpty(t, hostKeys, "ssh-keyscan -p %s %s returned no host keys: is Gitea's SSH server up?", giteaSSHPort, gitHost)
	knownHosts := strings.Join(hostKeys, "\n")

	general := fmt.Sprintf(`git:
  sshUsername: git
  privateKeyFilePath: %s
  disableGitHubApp: true
  knownHosts:
%s
forkURLs:
  kubeaid:
    url: https://github.com/Obmondo/kubeaid.git
    version: %s
  kubeaidConfig:
    url: ssh://git@%s:%s/%s/%s.git

cluster:
  name: %s
  k8sVersion: %s
  argoCD:
    deployKeys:
      kubeaidConfig:
        privateKeyFilePath: %s

cloud:
  local:
    distribution: %s
`, filepath.Join(c.dir, "push-key"), indentLines(knownHosts, "    - "),
		env(t, "E2E_KUBEAID_VERSION"), gitHost, giteaSSHPort, giteaUser, repo,
		name, k8sVersion, filepath.Join(c.dir, "argocd-key"), distribution)
	require.NoError(t, os.WriteFile(filepath.Join(c.dir, "general.yaml"), []byte(general), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(c.dir, "secrets.yaml"), nil, 0o600))
	t.Logf("configs directory: %s", c.dir)
	return c
}

// setK8sVersion changes cluster.k8sVersion in general.yaml.
func (c *cluster) setK8sVersion(version string) {
	path := filepath.Join(c.dir, "general.yaml")
	content, err := os.ReadFile(path)
	require.NoError(c.t, err)
	updated := strings.Replace(string(content), "k8sVersion: "+c.k8sVersion, "k8sVersion: "+version, 1)
	require.NoError(c.t, os.WriteFile(path, []byte(updated), 0o600))
	c.k8sVersion = version
}

// run runs clusteraid with the cluster's configs directory, without a terminal, and returns its
// output. It never takes longer than timeout.
func (c *cluster) run(timeout time.Duration, args ...string) (string, error) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	args = append(args, "--configs-directory", c.dir)
	command := exec.CommandContext(ctx, c.binary, args...)
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	start := time.Now()
	err := command.Run()
	c.t.Logf("clusteraid %s : %s, %v\n%s", strings.Join(args, " "), time.Since(start).Round(time.Second), err, output.String())
	return output.String(), err
}

// mustRun is run, failing the test when clusteraid fails.
func (c *cluster) mustRun(timeout time.Duration, args ...string) string {
	c.t.Helper()
	output, err := c.run(timeout, args...)
	require.NoError(c.t, err, "clusteraid %s", strings.Join(args, " "))
	return output
}

// kubeconfig is the kubeconfig clusteraid wrote for this machine.
func (c *cluster) kubeconfig() string {
	return filepath.Join(c.dir, "kubeconfigs", "management", "host.yaml")
}

// kubectl runs kubectl against the cluster.
func (c *cluster) kubectl(args ...string) string {
	c.t.Helper()
	args = append([]string{"--kubeconfig", c.kubeconfig(), "--request-timeout", "30s"}, args...)
	output, err := exec.Command("kubectl", args...).CombinedOutput()
	require.NoError(c.t, err, "kubectl %s: %s", strings.Join(args, " "), output)
	return string(output)
}

// requireHealthy checks the node is Ready, and that Argo CD and Sealed Secrets run.
func (c *cluster) requireHealthy() {
	c.t.Helper()
	c.kubectl("wait", "--for=condition=Ready", "node", "--all", "--timeout=5m")
	c.kubectl("-n", "argocd", "wait", "--for=condition=Available", "deployment", "--all", "--timeout=10m")
	c.kubectl("-n", "sealed-secrets", "wait", "--for=condition=Available", "deployment", "--all", "--timeout=5m")
}

// sudo runs a command as root.
func sudo(t *testing.T, args ...string) string {
	t.Helper()
	output, err := exec.Command("sudo", append([]string{"-n"}, args...)...).CombinedOutput()
	require.NoError(t, err, "sudo %s: %s", strings.Join(args, " "), output)
	return string(output)
}

// gitea calls Gitea's API as its admin.
func gitea(t *testing.T, method, path string, body any) {
	t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(context.Background(), method, giteaAPI+path, bytes.NewReader(payload))
	require.NoError(t, err)
	request.SetBasicAuth(giteaUser, giteaPassword)
	request.Header.Set("Content-Type", "application/json")
	// e2e/compose's Gitea has a self-signed certificate, for localhost.
	giteaCert, err := os.ReadFile("../compose/configs/certs/gitea/gitea.crt")
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(giteaCert))
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
	}
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	reply, _ := io.ReadAll(response.Body)
	require.Less(t, response.StatusCode, 300, "Gitea %s %s: %s", method, path, reply)
}

// writeKeyPair writes a new ed25519 private key to path, and returns its public key line.
func writeKeyPair(t *testing.T, path string) string {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(private, "")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0o600))
	sshPublic, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublic)))
}

func indentLines(text, prefix string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}

// k8sVersions returns the newest patches of the two newest Kubernetes minor versions clusteraid has
// K3s images for, oldest first : a cluster installs the first and upgrades to the second. For k0s,
// each is the newest patch k0s has released.
func k8sVersions(t *testing.T, forK0s bool) (older, newer string) {
	t.Helper()
	images, err := parser.BuiltInK3sImages()
	require.NoError(t, err)
	compat, err := compatibility.Load()
	require.NoError(t, err)
	minors := make([]string, 0, len(images))
	for minor := range images {
		// Bootstrap refuses a minor version no kube-prometheus release supports.
		if len(compat.KubePrometheusFor("v"+minor)) > 0 {
			minors = append(minors, minor)
		}
	}
	sort.Slice(minors, func(i, j int) bool { return minorNumber(minors[i]) < minorNumber(minors[j]) })
	require.GreaterOrEqual(t, len(minors), 2, "built-in K3s images")
	older, newer = images[minors[len(minors)-2]].K8sVersion, images[minors[len(minors)-1]].K8sVersion
	if forK0s {
		ctx := context.Background()
		older, newer = newestK0sPatch(ctx, t, older), newestK0sPatch(ctx, t, newer)
	}
	t.Logf("Kubernetes versions: %s, then %s", older, newer)
	return older, newer
}

// newestK0sPatch is the newest patch of k8sVersion's minor version k0s has released, or
// k8sVersion when GitHub can't say.
func newestK0sPatch(ctx context.Context, t *testing.T, k8sVersion string) string {
	t.Helper()
	newest, found, err := k0s.NewestRelease(ctx, k8sVersion)
	if err != nil || !found {
		t.Logf("Couldn't find k0s's newest %s patch, using it as is: %v", k8sVersion, err)
		return k8sVersion
	}
	return newest
}

// minorNumber is the minor version of a "1.36" key.
func minorNumber(minor string) int {
	var major, number int
	_, _ = fmt.Sscanf(minor, "%d.%d", &major, &number)
	return number
}

// step runs a scenario, and stops the test when it fails : each one builds on the one before.
func step(t *testing.T, name string, scenario func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, scenario) {
		t.FailNow()
	}
}
