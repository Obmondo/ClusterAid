// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package k3d

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	k3dConfigTypes "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	k3dRuntimeErrors "github.com/k3d-io/k3d/v5/pkg/runtimes/errors"
	k3dTypes "github.com/k3d-io/k3d/v5/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

func overrideBuiltInK3sImages(t *testing.T, images map[string]parser.K3sImage, err error) {
	t.Helper()
	original := builtInK3sImagesFn
	builtInK3sImagesFn = func() (map[string]parser.K3sImage, error) { return images, err }
	t.Cleanup(func() { builtInK3sImagesFn = original })
}

var testBuiltInImages = map[string]parser.K3sImage{
	"1.35": {K8sVersion: "v1.35.11", Tag: "v1.35.11-k3s1", Tags: map[string]string{
		"v1.35.0": "v1.35.0-k3s3", "v1.35.11": "v1.35.11-k3s1",
	}},
	"1.36": {K8sVersion: "v1.36.7", Tag: "v1.36.7-k3s1", Tags: map[string]string{
		"v1.36.6": "v1.36.6-k3s1", "v1.36.7": "v1.36.7-k3s1",
	}},
	"1.37": {K8sVersion: "v1.37.3", Tag: "v1.37.3-k3s2", Tags: map[string]string{
		"v1.37.1": "v1.37.1-k3s1", "v1.37.3": "v1.37.3-k3s2",
	}},
}

const testMissingMinor = "this clusteraid runs Kubernetes v1.35.11, v1.36.7 or v1.37.3 on Local; " +
	"set cluster.k8sVersion to one of them, or update clusteraid"

func readFileContent(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err, "reading generated config file")
	return string(data)
}

type fakeK3DRuntime struct {
	clusters         []*k3dTypes.Cluster
	clusterListErr   error
	clusterCreateErr error
	clusterDeleteErr error

	clusterStartErr error
	stopped         bool
	state           createState

	createCalled     bool
	deleteCalled     bool
	startCalled      bool
	createConfigPath string
	deletedName      string

	writeKubeconfigCalled bool
	writeKubeconfigPath   string
	writeKubeconfigErr    error
}

func (f *fakeK3DRuntime) ClusterList(_ context.Context) ([]*k3dTypes.Cluster, error) {
	return f.clusters, f.clusterListErr
}

func (f *fakeK3DRuntime) ClusterCreate(configPath string) error {
	f.createCalled = true
	f.createConfigPath = configPath
	return f.clusterCreateErr
}

func (f *fakeK3DRuntime) ClusterDelete(_ context.Context, name string) error {
	f.deleteCalled = true
	f.deletedName = name
	return f.clusterDeleteErr
}

func (f *fakeK3DRuntime) CreateState(_ context.Context, _ string) (createState, error) {
	return f.state, nil
}

func (f *fakeK3DRuntime) ClusterStart(_ context.Context, _ string) (bool, error) {
	f.startCalled = true
	return f.stopped, f.clusterStartErr
}

func (f *fakeK3DRuntime) WriteKubeconfig(_ context.Context, clusterName string, outputPath string) error {
	f.writeKubeconfigCalled = true
	f.writeKubeconfigPath = outputPath
	if f.writeKubeconfigErr != nil {
		return f.writeKubeconfigErr
	}
	// Write a minimal valid kubeconfig so downstream code can load it.
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://0.0.0.0:12345
  name: k3d-%s
contexts:
- context:
    cluster: k3d-%s
    user: admin
  name: k3d-%s
current-context: k3d-%s
users:
- name: admin
  user:
    token: fake-token
`, clusterName, clusterName, clusterName, clusterName)
	return os.WriteFile(outputPath, []byte(content), 0o600)
}

func TestCreateK3DClusterWithParams(t *testing.T) {
	// Mutates globals — sequential only.

	tests := []struct {
		name               string
		cloudProvider      string
		k8sVersion         string
		clusters           []*k3dTypes.Cluster
		clusterListErr     error
		clusterCreateErr   error
		writeKubeconfigErr error
		clusterStartErr    error
		stopped            bool
		state              createState
		// terminal and recreate answer the question for a cluster without its load balancer.
		terminal, recreate bool
		wantDeleteCalled   bool
		configPathOverride string
		wantCreateCalled   bool
		wantStartCalled    bool
		wantErr            bool
		wantInConfig       []string
		wantNoConfigFile   bool
	}{
		{
			name:             "cluster list empty — creates cluster and renders config",
			clusters:         nil,
			wantCreateCalled: true,
			wantInConfig: []string{
				"name: test-cluster",
				"network: k3d-test-cluster",
				"rancher/k3s:v1.36.7-k3s1",
			},
		},
		{
			name: "cluster already exists — skips creation",
			clusters: []*k3dTypes.Cluster{
				{Name: "test-cluster"},
			},
			wantCreateCalled: false,
			wantStartCalled:  true,
		},
		{
			// An earlier run stopped while creating it: its nodes are started, not recreated.
			name:            "existing cluster with stopped nodes — starts them",
			clusters:        []*k3dTypes.Cluster{{Name: "test-cluster"}},
			stopped:         true,
			wantStartCalled: true,
		},
		{
			// A create stopped part way: no server, or a load balancer never configured.
			name:             "half-created cluster — deleted, then created",
			state:            createStopped,
			wantDeleteCalled: true,
			wantCreateCalled: true,
		},
		{
			// It may be a finished cluster whose load balancer container was removed.
			name:    "no load balancer, no terminal to ask on — kept",
			state:   createNoLoadBalancer,
			wantErr: true,
		},
		{
			name:     "no load balancer, the operator keeps it",
			state:    createNoLoadBalancer,
			terminal: true,
			wantErr:  true,
		},
		{
			name:             "no load balancer, the operator says delete it — deleted, then created",
			state:            createNoLoadBalancer,
			terminal:         true,
			recreate:         true,
			wantDeleteCalled: true,
			wantCreateCalled: true,
		},
		{
			name:            "existing cluster that won't start — error, nothing deleted",
			clusters:        []*k3dTypes.Cluster{{Name: "test-cluster"}},
			clusterStartErr: fmt.Errorf("server didn't come up"),
			wantStartCalled: true,
			wantErr:         true,
		},
		{
			name: "cluster exists among multiple — skips creation",
			clusters: []*k3dTypes.Cluster{
				{Name: "other-1"},
				{Name: "test-cluster"},
				{Name: "other-2"},
			},
			wantCreateCalled: false,
		},
		{
			name: "no matching cluster name — creates cluster",
			clusters: []*k3dTypes.Cluster{
				{Name: "other-cluster"},
			},
			wantCreateCalled: true,
		},
		{
			name:           "returns error when ClusterList fails",
			clusterListErr: fmt.Errorf("docker daemon not running"),
			wantErr:        true,
		},
		{
			name:             "returns error when ClusterCreate fails",
			clusters:         nil,
			clusterCreateErr: fmt.Errorf("port already in use"),
			wantCreateCalled: true,
			wantErr:          true,
		},
		{
			name:               "returns error when WriteKubeconfig fails",
			clusters:           nil,
			writeKubeconfigErr: fmt.Errorf("disk full"),
			wantCreateCalled:   true,
			wantErr:            true,
		},
		{
			name:             "renders the pinned management cluster K3s image for cloud providers",
			cloudProvider:    constants.CloudProviderAWS,
			wantCreateCalled: true,
			wantInConfig:     []string{"rancher/k3s:" + constants.ManagementClusterK3sVersion},
		},
		{
			name:       "stops when the minor isn't built in",
			k8sVersion: "v1.38.0",
			wantErr:    true,
		},
		{
			name:       "existing cluster whose minor isn't built in is reused",
			k8sVersion: "v1.38.0",
			clusters: []*k3dTypes.Cluster{
				{Name: "test-cluster"},
			},
			wantCreateCalled: false,
			wantNoConfigFile: true,
		},
		{
			name:               "returns error when config path is invalid",
			configPathOverride: "/nonexistent/deeply/nested/dir/k3d.yaml",
			wantErr:            true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origProvider := globals.CloudProviderName
			origConfig := *config.ParsedGeneralConfig
			t.Cleanup(func() {
				globals.CloudProviderName = origProvider
				*config.ParsedGeneralConfig = origConfig
			})

			k8sVersion := "v1.36.7"
			if tc.k8sVersion != "" {
				k8sVersion = tc.k8sVersion
			}
			globals.CloudProviderName = constants.CloudProviderLocal
			config.ParsedGeneralConfig.Cluster.K8sVersion = k8sVersion
			config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{}
			overrideBuiltInK3sImages(t, testBuiltInImages, nil)
			if tc.cloudProvider != "" {
				globals.CloudProviderName = tc.cloudProvider
			}

			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "k3d-config.yaml")
			if tc.configPathOverride != "" {
				configPath = tc.configPathOverride
			}
			hostKubeconfig := filepath.Join(tmpDir, "host", "kubeconfig")
			containerKubeconfig := filepath.Join(tmpDir, "container", "kubeconfig")

			rt := &fakeK3DRuntime{
				clusters:           tc.clusters,
				clusterListErr:     tc.clusterListErr,
				clusterCreateErr:   tc.clusterCreateErr,
				writeKubeconfigErr: tc.writeKubeconfigErr,
				clusterStartErr:    tc.clusterStartErr,
				stopped:            tc.stopped,
				state:              tc.state,
			}
			origTerminal, origAsk := stdinIsTerminal, askToRecreate
			t.Cleanup(func() { stdinIsTerminal, askToRecreate = origTerminal, origAsk })
			stdinIsTerminal = func() bool { return tc.terminal }
			askToRecreate = func(string) (bool, error) { return tc.recreate, nil }

			// Override fixControlPlaneNodeLabelsFn to avoid needing a real cluster.
			origFixFn := fixControlPlaneNodeLabelsFn
			fixControlPlaneNodeLabelsFn = func(_ context.Context, _ string) error { return nil }
			t.Cleanup(func() { fixControlPlaneNodeLabelsFn = origFixFn })

			params := &createK3DClusterParams{
				Runtime:                 rt,
				ConfigPath:              configPath,
				HostKubeconfigPath:      hostKubeconfig,
				ContainerKubeconfigPath: containerKubeconfig,
			}

			err := createK3DClusterWithParams(context.Background(), "test-cluster", params)
			assert.Equal(t, tc.wantCreateCalled, rt.createCalled)
			assert.Equal(t, tc.wantDeleteCalled, rt.deleteCalled, "only a half-created cluster is deleted")
			if tc.wantStartCalled {
				assert.True(t, rt.startCalled)
			}
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			require.True(t, rt.writeKubeconfigCalled)
			assert.Equal(t, hostKubeconfig, rt.writeKubeconfigPath)

			if tc.wantNoConfigFile {
				assert.NoFileExists(t, configPath)
			}
			if len(tc.wantInConfig) > 0 {
				content := readFileContent(t, configPath)
				for _, want := range tc.wantInConfig {
					assert.Contains(t, content, want)
				}
			}
		})
	}
}

func TestCreateK3DCluster(t *testing.T) {
	// Mutates package globals and shared config — sequential only.
	origRuntime := DockerRuntime
	origFixFn := fixControlPlaneNodeLabelsFn
	origProvider := globals.CloudProviderName
	origConfig := *config.ParsedGeneralConfig
	origK3DConfigPath := constants.OutputPathManagementClusterK3DConfig
	origHostKubeconfigPath := constants.OutputPathManagementClusterHostKubeconfig
	origContainerKubeconfigPath := constants.OutputPathManagementClusterContainerKubeconfig
	t.Cleanup(func() {
		DockerRuntime = origRuntime
		fixControlPlaneNodeLabelsFn = origFixFn
		globals.CloudProviderName = origProvider
		*config.ParsedGeneralConfig = origConfig
		constants.OutputPathManagementClusterK3DConfig = origK3DConfigPath
		constants.OutputPathManagementClusterHostKubeconfig = origHostKubeconfigPath
		constants.OutputPathManagementClusterContainerKubeconfig = origContainerKubeconfigPath
	})

	tmpDir := t.TempDir()
	constants.OutputPathManagementClusterK3DConfig = filepath.Join(tmpDir, "k3d.config.yaml")
	constants.OutputPathManagementClusterHostKubeconfig = filepath.Join(tmpDir, "kubeconfigs", "host.yaml")
	constants.OutputPathManagementClusterContainerKubeconfig = filepath.Join(tmpDir, "kubeconfigs", "container.yaml")

	rt := &fakeK3DRuntime{}
	DockerRuntime = rt
	fixControlPlaneNodeLabelsFn = func(_ context.Context, _ string) error { return nil }
	globals.CloudProviderName = constants.CloudProviderLocal
	config.ParsedGeneralConfig.Cluster.K8sVersion = "v1.36.7"
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{}
	overrideBuiltInK3sImages(t, testBuiltInImages, nil)

	err := CreateK3DCluster(context.Background(), "test-cluster")
	require.NoError(t, err)

	require.True(t, rt.createCalled)
	assert.Equal(t, constants.OutputPathManagementClusterK3DConfig, rt.createConfigPath)
	assert.Equal(t, constants.OutputPathManagementClusterHostKubeconfig, rt.writeKubeconfigPath)
	assert.Contains(t, readFileContent(t, constants.OutputPathManagementClusterK3DConfig), "name: test-cluster")
	assert.Contains(
		t,
		readFileContent(t, constants.OutputPathManagementClusterContainerKubeconfig),
		"server: https://k3d-test-cluster-server-0:6443",
	)
}

func TestDeleteK3DClusterWithRuntime(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		clusterDeleteErr error
		wantErr          bool
	}{
		{
			name: "deletes the named cluster",
		},
		{
			name:             "returns error when ClusterDelete fails",
			clusterDeleteErr: fmt.Errorf("cannot connect to the Docker daemon"),
			wantErr:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt := &fakeK3DRuntime{clusterDeleteErr: tc.clusterDeleteErr}
			err := deleteK3DClusterWithRuntime(context.Background(), "mgmt-acme", rt)
			require.True(t, rt.deleteCalled, "ClusterDelete should have been called")
			assert.Equal(t, "mgmt-acme", rt.deletedName)

			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestDeleteK3DCluster(t *testing.T) {
	// Mutates package globals — sequential only.
	origRuntime := DockerRuntime
	t.Cleanup(func() { DockerRuntime = origRuntime })

	rt := &fakeK3DRuntime{}
	DockerRuntime = rt

	err := DeleteK3DCluster(context.Background(), "mgmt-acme")
	require.NoError(t, err)

	require.True(t, rt.deleteCalled)
	assert.Equal(t, "mgmt-acme", rt.deletedName)
}

func TestK3DClusterExists(t *testing.T) {
	// Mutates package globals — sequential only.
	origRuntime := DockerRuntime
	t.Cleanup(func() { DockerRuntime = origRuntime })

	DockerRuntime = &fakeK3DRuntime{clusters: []*k3dTypes.Cluster{{Name: "mgmt-acme"}}}

	exists, err := K3DClusterExists(context.Background(), "mgmt-acme")
	require.NoError(t, err)
	assert.True(t, exists)

	exists, err = K3DClusterExists(context.Background(), "mgmt-other")
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestGenerateK3DClusterConfigFileRegistry(t *testing.T) {
	// Mutates globals — sequential only.
	origProvider := globals.CloudProviderName
	origConfig := *config.ParsedGeneralConfig
	t.Cleanup(func() {
		globals.CloudProviderName = origProvider
		*config.ParsedGeneralConfig = origConfig
	})
	globals.CloudProviderName = constants.CloudProviderLocal
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{}

	configPath := filepath.Join(t.TempDir(), "k3d.config.yaml")
	require.NoError(t, generateK3DClusterConfigFile(context.Background(), "test", configPath, "v1.36.6-k3s1"))

	contents, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Contains(t, string(contents), "image: rancher/k3s:v1.36.6-k3s1")

	var k3dConfig k3dConfigTypes.SimpleConfig
	require.NoError(t, yaml.Unmarshal(contents, &k3dConfig))

	registry := k3dConfig.Registries.Create
	require.NotNil(t, registry)
	assert.Equal(t, "127.0.0.1", registry.Host, "the registry shouldn't be open to the network")
	assert.NotContains(t, registry.Image, ":v0.8", "v0.8 can serve incomplete image layers")
}

func TestGenerateK3DClusterConfigFileKubeAPI(t *testing.T) {
	// Mutates globals — sequential only.
	origProvider := globals.CloudProviderName
	origConfig := *config.ParsedGeneralConfig
	t.Cleanup(func() {
		globals.CloudProviderName = origProvider
		*config.ParsedGeneralConfig = origConfig
	})

	tests := []struct {
		name, provider, lanAddress string
		wantHost, wantHostIP       string
	}{
		{name: "local, this machine only", provider: constants.CloudProviderLocal, wantHostIP: "127.0.0.1"},
		{
			name: "local, on the LAN", provider: constants.CloudProviderLocal, lanAddress: "192.168.1.251",
			wantHost: "192.168.1.251", wantHostIP: "0.0.0.0",
		},
		{name: "management cluster keeps k3d's defaults", provider: constants.CloudProviderHetzner},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			globals.CloudProviderName = tc.provider
			config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{LANAddress: tc.lanAddress}

			configPath := filepath.Join(t.TempDir(), "k3d.config.yaml")
			require.NoError(t, generateK3DClusterConfigFile(context.Background(), "test", configPath, "v1.36.6-k3s1"))

			contents, err := os.ReadFile(configPath)
			require.NoError(t, err)
			var k3dConfig k3dConfigTypes.SimpleConfig
			require.NoError(t, yaml.Unmarshal(contents, &k3dConfig))

			assert.Equal(t, tc.wantHost, k3dConfig.ExposeAPI.Host)
			assert.Equal(t, tc.wantHostIP, k3dConfig.ExposeAPI.HostIP)
		})
	}
}

func TestGetK3sImage(t *testing.T) {
	// Mutates globals and builtInK3sImagesFn, so it runs sequentially.
	notRead := errors.New("must not be read")

	tests := []struct {
		name, provider, k8sVersion string
		images                     map[string]parser.K3sImage
		imagesErr                  error
		wantTag, wantNote, wantErr string
	}{
		{
			name:       "runs the built-in image for the minor",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.36.7",
			images:     testBuiltInImages,
			wantTag:    "v1.36.7-k3s1",
		},
		{
			name:       "runs an older patch as it is",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.37.1",
			images:     testBuiltInImages,
			wantTag:    "v1.37.1-k3s1",
		},
		{
			name:       "runs a re-released patch's newest tag",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.35.0",
			images:     testBuiltInImages,
			wantTag:    "v1.35.0-k3s3",
		},
		{
			name:       "runs the newest built-in tag when it's a re-release",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.37.3",
			images:     testBuiltInImages,
			wantTag:    "v1.37.3-k3s2",
		},
		{
			name:       "runs the newest built-in patch for one K3s hasn't released",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.36.8",
			images:     testBuiltInImages,
			wantTag:    "v1.36.7-k3s1",
			wantNote:   "Running Kubernetes v1.36.7, the newest v1.36 patch built into clusteraid: K3s has no image for v1.36.8",
		},
		{
			name:       "runs the newest built-in patch for one K3s skipped",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.37.2",
			images:     testBuiltInImages,
			wantTag:    "v1.37.3-k3s2",
			wantNote:   "Running Kubernetes v1.37.3, the newest v1.37 patch built into clusteraid: K3s has no image for v1.37.2",
		},
		{
			name:       "stops for a minor that isn't built in",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.38.0",
			images:     testBuiltInImages,
			wantErr:    testMissingMinor,
		},
		{
			name:       "stops for a version without a patch",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.36",
			images:     testBuiltInImages,
			wantErr:    testMissingMinor,
		},
		{
			name:       "stops when the built-in images can't be read",
			provider:   constants.CloudProviderLocal,
			k8sVersion: "v1.36.7",
			imagesErr:  errors.New("broken table"),
			wantErr:    "broken table",
		},
		{
			name:      "AWS uses the management cluster pin",
			provider:  constants.CloudProviderAWS,
			imagesErr: notRead,
			wantTag:   constants.ManagementClusterK3sVersion,
		},
		{
			name:      "Hetzner uses the management cluster pin",
			provider:  constants.CloudProviderHetzner,
			imagesErr: notRead,
			wantTag:   constants.ManagementClusterK3sVersion,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origProvider, origK8s := globals.CloudProviderName, config.ParsedGeneralConfig.Cluster.K8sVersion
			t.Cleanup(func() {
				globals.CloudProviderName = origProvider
				config.ParsedGeneralConfig.Cluster.K8sVersion = origK8s
			})
			globals.CloudProviderName = tc.provider
			config.ParsedGeneralConfig.Cluster.K8sVersion = tc.k8sVersion
			overrideBuiltInK3sImages(t, tc.images, tc.imagesErr)

			tag, note, err := getK3sImage(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantTag, tag)
			assert.Equal(t, tc.wantNote, note)
		})
	}
}

func TestConfiguredClusterName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    string
		wantErr string
	}{
		{
			name: "the name under metadata, not the registry's",
			content: "apiVersion: k3d.io/v1alpha5\nkind: Simple\nmetadata:\n  name: mgmt-acme\n" +
				"network: k3d-mgmt-acme\nregistries:\n  create:\n    name: registry-acme\n",
			want: "mgmt-acme",
		},
		{
			name:    "no metadata.name",
			content: "apiVersion: k3d.io/v1alpha5\nkind: Simple\n",
			wantErr: "has no metadata.name",
		},
		{
			name:    "not YAML",
			content: "metadata: [\n",
			wantErr: "parsing k3d config",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "k3d.config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))

			got, err := ConfiguredClusterName(path)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("no config file", func(t *testing.T) {
		t.Parallel()

		got, err := ConfiguredClusterName(filepath.Join(t.TempDir(), "k3d.config.yaml"))
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

// BYOH hosts reach the management cluster's API on apiServerHost : it listens only there when
// that's an address of this machine, and on every address otherwise.
func TestAPIBindIP(t *testing.T) {
	original := localInterfaceAddrs
	t.Cleanup(func() { localInterfaceAddrs = original })
	localInterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.ParseIP("10.97.0.1"), Mask: net.CIDRMask(24, 32)},
		}, nil
	}

	for apiServerHost, want := range map[string]string{
		"10.97.0.1":        "10.97.0.1",
		"203.0.113.7":      "0.0.0.0", // NAT or a port forward maps it to this machine.
		"mgmt.example.com": "0.0.0.0",
		"fd00::1":          "0.0.0.0",
	} {
		assert.Equal(t, want, apiBindIP(context.Background(), apiServerHost), apiServerHost)
	}

	localInterfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("no netlink") }
	assert.Equal(t, "0.0.0.0", apiBindIP(context.Background(), "10.97.0.1"))
}

func TestGenerateK3DClusterConfigFileBindsTheBYOHAPI(t *testing.T) {
	// Mutates globals — sequential only.
	origProvider, origConfig := globals.CloudProviderName, config.ParsedGeneralConfig
	origAddrs := localInterfaceAddrs
	t.Cleanup(func() {
		globals.CloudProviderName, config.ParsedGeneralConfig = origProvider, origConfig
		localInterfaceAddrs = origAddrs
	})
	globals.CloudProviderName = constants.CloudProviderBYOH
	config.ParsedGeneralConfig = &config.GeneralConfig{Cloud: config.CloudConfig{BYOH: &config.BYOHConfig{
		ManagementCluster: config.BYOHManagementClusterConfig{APIServerHost: "10.97.0.1", APIServerPort: 6550},
	}}}
	localInterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("10.97.0.1"), Mask: net.CIDRMask(24, 32)}}, nil
	}

	configPath := filepath.Join(t.TempDir(), "k3d.config.yaml")
	require.NoError(t, generateK3DClusterConfigFile(context.Background(), "test", configPath, "v1.36.6-k3s1"))

	contents, err := os.ReadFile(configPath)
	require.NoError(t, err)
	var k3dConfig k3dConfigTypes.SimpleConfig
	require.NoError(t, yaml.Unmarshal(contents, &k3dConfig))
	assert.Equal(t, "10.97.0.1", k3dConfig.ExposeAPI.HostIP)
	assert.Equal(t, "6550", k3dConfig.ExposeAPI.HostPort)
}

// Only a create that never finished is deleted : on Local the cluster is the user's own.
func TestCreateStateOf(t *testing.T) {
	node := func(role k3dTypes.Role) *k3dTypes.Node { return &k3dTypes.Node{Role: role} }
	// As k3d returns it : the runtime's error, wrapped twice.
	lbNotWritten := fmt.Errorf("runtime failed to read loadbalancer config: %w",
		fmt.Errorf("could not find the file: %w", k3dRuntimeErrors.ErrRuntimeFileNotFound))

	serverAndLB := []*k3dTypes.Node{node(k3dTypes.ServerRole), node(k3dTypes.LoadBalancerRole)}
	tests := []struct {
		name     string
		nodes    []*k3dTypes.Node
		lbErr    error
		want     createState
		readsLBs int
	}{
		{name: "only k3d's helpers, no server", nodes: []*k3dTypes.Node{node(k3dTypes.RegistryRole), node("tools")}, want: createStopped},
		{name: "server, load balancer never configured", nodes: serverAndLB, lbErr: lbNotWritten, want: createStopped, readsLBs: 1},
		{name: "finished cluster", nodes: serverAndLB, readsLBs: 1},
		{name: "finished cluster, config read fails otherwise", nodes: serverAndLB, lbErr: errors.New("docker unreachable"), readsLBs: 1},
		{name: "server without a load balancer", nodes: []*k3dTypes.Node{node(k3dTypes.ServerRole), node(k3dTypes.AgentRole)}},
		{name: "load balancer named but not there", nodes: []*k3dTypes.Node{{
			Role: k3dTypes.ServerRole, RuntimeLabels: map[string]string{k3dTypes.LabelServerLoadBalancer: "k3d-acme-serverlb"},
		}}, want: createNoLoadBalancer},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			got := createStateOf(tc.nodes, func() error { reads++; return tc.lbErr })
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.readsLBs, reads, "the load balancer's config is read only when there's one")
		})
	}
}

func TestHasStoppedNodeAndOwnRegistries(t *testing.T) {
	running := &k3dTypes.Node{Role: k3dTypes.ServerRole, State: k3dTypes.NodeState{Running: true}}
	stopped := &k3dTypes.Node{Role: k3dTypes.AgentRole}
	registry := &k3dTypes.Node{Role: k3dTypes.RegistryRole, Name: "mgmt-acme"}

	assert.False(t, hasStoppedNode([]*k3dTypes.Node{running}))
	assert.True(t, hasStoppedNode([]*k3dTypes.Node{running, stopped}))

	assert.Empty(t, ownRegistries([]*k3dTypes.Node{running, stopped}, "mgmt-acme"))
	assert.Equal(t, []*k3dTypes.Node{registry}, ownRegistries([]*k3dTypes.Node{running, registry, stopped}, "mgmt-acme"))

	// Only the registry named after this cluster, and only while no other network uses it.
	ours := &k3dTypes.Node{Role: k3dTypes.RegistryRole, Name: "mgmt-acme", Networks: []string{"bridge", "k3d-mgmt-acme"}}
	shared := &k3dTypes.Node{Role: k3dTypes.RegistryRole, Name: "mgmt-acme", Networks: []string{"bridge", "k3d-other"}}
	someoneElses := &k3dTypes.Node{Role: k3dTypes.RegistryRole, Name: "registry.local", Networks: []string{"bridge"}}
	assert.Equal(t, []*k3dTypes.Node{ours}, ownRegistries([]*k3dTypes.Node{ours, someoneElses}, "mgmt-acme"))
	assert.Empty(t, ownRegistries([]*k3dTypes.Node{shared}, "mgmt-acme"))
}
