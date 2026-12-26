// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package k3d

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/k3d-io/k3d/v5/cmd/cluster"
	k3dClient "github.com/k3d-io/k3d/v5/pkg/client"
	"github.com/k3d-io/k3d/v5/pkg/runtimes"
	k3dRuntimeErrors "github.com/k3d-io/k3d/v5/pkg/runtimes/errors"
	k3dTypes "github.com/k3d-io/k3d/v5/pkg/types"
	"golang.org/x/term"
	coreV1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/cloud/azure"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	templateUtils "github.com/Obmondo/clusteraid/pkg/utils/templates"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

//go:embed templates/*
var templates embed.FS

type (
	K3DConfigTemplateValues struct {
		Name,
		K8sVersion,
		K3sVersion string

		ControlPlaneHostname,
		ControlPlaneLBBootstrapPublicIP string

		// Empty keeps k3d's defaults.
		APIHostIP,
		APIHost string

		WorkloadIdentity *WorkloadIdentity

		// ExternalAPIServer publishes the Kubernetes API on a fixed port, with the given address in
		// its certificate, for machines outside this one to reach (BYOH hosts).
		ExternalAPIServer *ExternalAPIServer
	}

	ExternalAPIServer struct {
		Host string
		Port uint
		// BindIP is the address of this machine the API listens on.
		BindIP string
	}

	WorkloadIdentity struct {
		ServiceAccountIssuerURL,

		SSHPublicKeyFilePath,
		SSHPrivateKeyFilePath string
	}
)

type K3DRuntime interface {
	ClusterList(ctx context.Context) ([]*k3dTypes.Cluster, error)
	ClusterCreate(configPath string) error
	ClusterDelete(ctx context.Context, name string) error
	// ClusterStart starts the cluster's nodes that aren't running, and says whether there were any.
	ClusterStart(ctx context.Context, name string) (bool, error)
	// CreateState says whether an earlier create stopped part way. 'k3d cluster list' may not show such
	// a cluster, 'k3d cluster create' refuses it, and starting it fails.
	CreateState(ctx context.Context, name string) (createState, error)
	WriteKubeconfig(ctx context.Context, clusterName, outputPath string) error
}

type dockerK3DRuntime struct{}

func (dockerK3DRuntime) ClusterList(ctx context.Context) ([]*k3dTypes.Cluster, error) {
	return k3dClient.ClusterList(ctx, runtimes.Docker)
}

func (dockerK3DRuntime) ClusterCreate(configPath string) error {
	cmd := cluster.NewCmdClusterCreate()
	cmd.SetArgs([]string{"--config", configPath})

	// k3d's cluster create command prints help text (e.g. "kubectl cluster-info")
	// directly to stdout via fmt.Println, bypassing logrus. Temporarily redirect
	// stdout to suppress this output.
	origStdout := os.Stdout
	os.Stdout, _ = os.Open(os.DevNull)
	err := cmd.Execute()
	os.Stdout = origStdout
	return err
}

// Through k3d's library: its delete command exits the process on any error.
func (dockerK3DRuntime) ClusterDelete(ctx context.Context, name string) error {
	k3dCluster, err := k3dClient.ClusterGet(ctx, runtimes.Docker, &k3dTypes.Cluster{Name: name})
	if errors.Is(err, k3dClient.ClusterGetNoNodesFoundError) {
		return nil
	}
	if err != nil {
		return err
	}

	err = k3dClient.ClusterDelete(ctx, runtimes.Docker, k3dCluster, k3dTypes.ClusterDeleteOpts{SkipRegistryCheck: false})
	if err != nil {
		return err
	}

	if err := deleteRegistryLeftBehind(ctx, name); err != nil {
		return err
	}

	// Creating it added it to the default kubeconfig, as k3d does unless told not to.
	if err := k3dClient.KubeconfigRemoveClusterFromDefaultConfig(ctx, k3dCluster); err != nil {
		slog.WarnContext(ctx, "Failed removing the k3d cluster from the default kubeconfig", logger.Error(err))
	}
	return nil
}

// createState is what an earlier create left of a k3d cluster.
type createState int

const (
	// No cluster, or a finished one.
	createDone createState = iota
	// A create that stopped part way, holding nothing yet : no server, or a load balancer whose config
	// k3d never wrote.
	createStopped
	// Servers, but not the load balancer they name : a create that stopped before making it, or a
	// finished cluster whose load balancer container was removed.
	createNoLoadBalancer
)

func (dockerK3DRuntime) CreateState(ctx context.Context, name string) (createState, error) {
	k3dCluster, err := k3dClient.ClusterGet(ctx, runtimes.Docker, &k3dTypes.Cluster{Name: name})
	if errors.Is(err, k3dClient.ClusterGetNoNodesFoundError) {
		return createDone, nil
	}
	if err != nil {
		return createDone, err
	}
	return createStateOf(k3dCluster.Nodes, func() error {
		_, err := k3dClient.GetLoadbalancerConfig(ctx, runtimes.Docker, k3dCluster)
		return err
	}), nil
}

// createStateOf decides CreateState from the cluster's nodes. readLBConfig is only called when there's
// a load balancer : k3d writes its config near the end of a create. Any other error reading it isn't
// taken as a stopped create, since a finished cluster is never deleted unasked.
func createStateOf(nodes []*k3dTypes.Node, readLBConfig func() error) createState {
	if !hasRole(nodes, k3dTypes.ServerRole) {
		return createStopped
	}
	if hasRole(nodes, k3dTypes.LoadBalancerRole) {
		if errors.Is(readLBConfig(), k3dRuntimeErrors.ErrRuntimeFileNotFound) {
			return createStopped
		}
		return createDone
	}
	// k3d makes the load balancer after the servers and agents, and labels each node with its name.
	if slices.ContainsFunc(nodes, func(node *k3dTypes.Node) bool {
		return node.RuntimeLabels[k3dTypes.LabelServerLoadBalancer] != ""
	}) {
		return createNoLoadBalancer
	}
	return createDone
}

func hasRole(nodes []*k3dTypes.Node, role k3dTypes.Role) bool {
	return slices.ContainsFunc(nodes, func(node *k3dTypes.Node) bool { return node.Role == role })
}

// hasStoppedNode reports whether any of the nodes isn't running.
func hasStoppedNode(nodes []*k3dTypes.Node) bool {
	return slices.ContainsFunc(nodes, func(node *k3dTypes.Node) bool { return !node.State.Running })
}

// ownRegistries are the registries among nodes that are clusterName's alone : named after it, as
// the K3D config names its registry, and on no network but Docker's bridge and the cluster's own.
// One another k3d cluster pulls through is left alone.
func ownRegistries(nodes []*k3dTypes.Node, clusterName string) []*k3dTypes.Node {
	var registries []*k3dTypes.Node
	for _, node := range nodes {
		if node.Role != k3dTypes.RegistryRole || node.Name != clusterName {
			continue
		}
		shared := slices.ContainsFunc(node.Networks, func(network string) bool {
			return network != "bridge" && network != "k3d-"+clusterName
		})
		if shared {
			slog.Info("Keeping the k3d registry : another network uses it",
				slog.String("registry", node.Name), slog.Any("networks", node.Networks))
			continue
		}
		registries = append(registries, node)
	}
	return registries
}

// Through k3d's library, the way 'k3d cluster start' does it: that command exits the process on any
// error.
func (dockerK3DRuntime) ClusterStart(ctx context.Context, name string) (bool, error) {
	k3dCluster, err := k3dClient.ClusterGet(ctx, runtimes.Docker, &k3dTypes.Cluster{Name: name})
	if err != nil {
		return false, err
	}
	if !hasStoppedNode(k3dCluster.Nodes) {
		return false, nil
	}

	environment, err := k3dClient.GatherEnvironmentInfo(ctx, runtimes.Docker, k3dCluster)
	if err != nil {
		return false, err
	}
	fromLabels, err := k3dClient.GetClusterStartOptsFromLabels(k3dCluster)
	if err != nil {
		return false, err
	}
	return true, k3dClient.ClusterStart(ctx, runtimes.Docker, k3dCluster, k3dTypes.ClusterStartOpts{
		WaitForServer:   true,
		Timeout:         5 * time.Minute,
		Intent:          k3dTypes.IntentClusterStart,
		EnvironmentInfo: environment,
		HostAliases:     fromLabels.HostAliases,
	})
}

// deleteRegistryLeftBehind deletes the cluster's registry when k3d's delete kept it : k3d keeps a
// registry that's on another network too, and Docker's bridge is one, so the next create of the
// cluster refuses, one with that name exists. Only a registry this cluster has alone goes (see
// ownRegistries). The images it pulled stay in Docker.
func deleteRegistryLeftBehind(ctx context.Context, name string) error {
	remaining, err := k3dClient.ClusterGet(ctx, runtimes.Docker, &k3dTypes.Cluster{Name: name})
	if errors.Is(err, k3dClient.ClusterGetNoNodesFoundError) {
		return nil
	}
	if err != nil {
		return err
	}
	registries := ownRegistries(remaining.Nodes, name)
	if len(registries) == 0 {
		return nil
	}
	for _, node := range registries {
		if err := k3dClient.NodeDelete(ctx, runtimes.Docker, node, k3dTypes.NodeDeleteOpts{SkipLBUpdate: true}); err != nil {
			return fmt.Errorf("deleting registry %s: %w", node.Name, err)
		}
	}

	// k3d kept the network too, since the registry was on it. The K3D config names it.
	network := "k3d-" + name
	if err := runtimes.Docker.DeleteNetwork(ctx, network); err != nil {
		slog.WarnContext(ctx, "Failed deleting the k3d cluster's network", slog.String("network", network), logger.Error(err))
	}
	return nil
}

func (dockerK3DRuntime) WriteKubeconfig(ctx context.Context, clusterName, outputPath string) error {
	_, err := k3dClient.KubeconfigGetWrite(ctx, runtimes.Docker,
		&k3dTypes.Cluster{Name: clusterName},
		outputPath,
		&k3dClient.WriteKubeConfigOptions{OverwriteExisting: true},
	)
	return err
}

// DockerRuntime is the singleton production K3DRuntime.
var DockerRuntime K3DRuntime = dockerK3DRuntime{}

type createK3DClusterParams struct {
	Runtime                 K3DRuntime
	ConfigPath              string
	HostKubeconfigPath      string
	ContainerKubeconfigPath string
	// Empty unless the cluster can have a LAN address.
	LANKubeconfigPath string
}

/*
Does the following :

	(1) Creates a K3D cluster with the given name, if it doesn't already exist.

	(2) Creates 2 kubeconfig files, which can be used to access the cluster, from inside the
	    KubeAid Bootstrap Script container, or from the user's host machine.

	(3) Ensures that each master node has the node-role.kubernetes.io/control-plane= label,
	    just like it is for a Vanilla Kubernetes cluster.

Keep in mind :

	The created K3D cluster and the KubeAid core container, must be running in the same network.
	Otherwise, access to the K3D cluster will break.

	(1) From inside the container, we can access the K3D cluster's API server using
	    https://k3d-management-cluster-server-0:6443.

	(2) And from outside the container, we can use the address in the host kubeconfig.
*/
func CreateK3DCluster(ctx context.Context, name string) error {
	params := &createK3DClusterParams{
		Runtime:                 DockerRuntime,
		ConfigPath:              constants.OutputPathManagementClusterK3DConfig,
		HostKubeconfigPath:      constants.OutputPathManagementClusterHostKubeconfig,
		ContainerKubeconfigPath: constants.OutputPathManagementClusterContainerKubeconfig,
	}
	if globals.CloudProviderName == constants.CloudProviderLocal {
		params.LANKubeconfigPath = constants.OutputPathManagementClusterLANKubeconfig
	}
	return createK3DClusterWithParams(ctx, name, params)
}

func createK3DClusterWithParams(ctx context.Context, name string, params *createK3DClusterParams) error {
	ctx = logger.AppendSlogAttributesToCtx(ctx, []slog.Attr{
		slog.String("cluster-name", name),
	})

	// Ensure that the K3D cluster is created.
	if err := createK3DCluster(ctx, name, params.ConfigPath, params.Runtime); err != nil {
		return fmt.Errorf("creating k3d cluster: %w", err)
	}

	// Ensure existence of the directory which'll contain the kubeconfig file.
	if err := utils.CreateIntermediateDirsForFile(params.HostKubeconfigPath); err != nil {
		return fmt.Errorf("creating intermediate dirs for k3d kubeconfig: %w", err)
	}

	// Create the K3D cluster's host kubeconfig.
	// Its API server address is where the API is published : 127.0.0.1 or lanAddress on Local,
	// BYOH's apiServerHost:apiServerPort, or else https://0.0.0.0:<random port>.
	if err := params.Runtime.WriteKubeconfig(ctx, name, params.HostKubeconfigPath); err != nil {
		return fmt.Errorf("writing k3d cluster kubeconfig: %w", err)
	}

	if err := splitLANKubeconfig(params.HostKubeconfigPath, params.LANKubeconfigPath, name); err != nil {
		return fmt.Errorf("writing LAN kubeconfig: %w", err)
	}

	// For management cluster's in-container kubeconfig, copy and modify the
	// server address to use the container-accessible endpoint.
	if err := writeContainerKubeconfig(params.HostKubeconfigPath, params.ContainerKubeconfigPath, name); err != nil {
		return fmt.Errorf("writing container kubeconfig: %w", err)
	}

	// Fix control-plane node labels: K3D sets
	// node-role.kubernetes.io/control-plane=true, but vanilla Kubernetes uses
	// an empty value. Some ArgoCD Apps rely on this label to get scheduled.
	if err := fixControlPlaneNodeLabelsFn(ctx, params.HostKubeconfigPath); err != nil {
		return fmt.Errorf("fixing control-plane node labels: %w", err)
	}

	return nil
}

// The CLI uses 127.0.0.1, so it keeps working if the LAN address changes or stops resolving.
func splitLANKubeconfig(hostPath, lanPath, clusterName string) error {
	if lanPath == "" {
		return nil
	}

	kubeConfig, err := clientcmd.LoadFromFile(hostPath)
	if err != nil {
		return fmt.Errorf("loading host kubeconfig %q: %w", hostPath, err)
	}
	cluster, ok := kubeConfig.Clusters["k3d-"+clusterName]
	if !ok {
		return nil
	}
	serverURL, err := url.Parse(cluster.Server)
	if err != nil {
		return fmt.Errorf("parsing server %q: %w", cluster.Server, err)
	}
	if !IsLANHost(serverURL.Hostname()) {
		if err := os.Remove(lanPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing old LAN kubeconfig: %w", err)
		}
		return nil
	}

	if err := utils.CreateIntermediateDirsForFile(lanPath); err != nil {
		return fmt.Errorf("creating intermediate dirs for LAN kubeconfig: %w", err)
	}
	if err := clientcmd.WriteToFile(*kubeConfig, lanPath); err != nil {
		return fmt.Errorf("writing LAN kubeconfig to %q: %w", lanPath, err)
	}

	cluster.Server = "https://" + net.JoinHostPort("127.0.0.1", serverURL.Port())
	return clientcmd.WriteToFile(*kubeConfig, hostPath)
}

// 0.0.0.0 counts as local: older clusters have it, and it only works on this machine.
func IsLANHost(host string) bool {
	switch host {
	case "", "0.0.0.0", "localhost":
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// writeContainerKubeconfig copies the host kubeconfig to a container-accessible
// path and rewrites the cluster server to the K3D internal address.
func writeContainerKubeconfig(hostPath, containerPath, clusterName string) error {
	kubeConfig, err := clientcmd.LoadFromFile(hostPath)
	if err != nil {
		return fmt.Errorf("loading host kubeconfig %q: %w", hostPath, err)
	}

	clusterKey := "k3d-" + clusterName
	if cluster, ok := kubeConfig.Clusters[clusterKey]; ok {
		cluster.Server = fmt.Sprintf("https://k3d-%s-server-0:6443", clusterName)
	}

	if err := utils.CreateIntermediateDirsForFile(containerPath); err != nil {
		return fmt.Errorf("creating intermediate dirs for container kubeconfig: %w", err)
	}

	if err := clientcmd.WriteToFile(*kubeConfig, containerPath); err != nil {
		return fmt.Errorf("writing container kubeconfig to %q: %w", containerPath, err)
	}
	return nil
}

// fixControlPlaneNodeLabelsFn relabels control-plane nodes from
// "control-plane=true" (K3D default) to "control-plane=" (vanilla K8s).
var fixControlPlaneNodeLabelsFn = fixControlPlaneNodeLabels

func fixControlPlaneNodeLabels(ctx context.Context, kubeconfigPath string) error {
	kubeconfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return fmt.Errorf("building config: %w", err)
	}

	s := runtime.NewScheme()
	_ = coreV1.AddToScheme(s)

	clusterClient, err := client.New(kubeconfig, client.Options{Scheme: s})
	if err != nil {
		return fmt.Errorf("creating client: %w", err)
	}

	return kubernetes.UseVanillaControlPlaneLabel(ctx, clusterClient)
}

// generateK3DClusterConfigFile writes the config of a K3D cluster running rancher/k3s:<k3sVersion>
// to configPath.
func generateK3DClusterConfigFile(ctx context.Context, clusterName, configPath, k3sVersion string) error {
	k3dConfigTemplateValues := &K3DConfigTemplateValues{
		Name:       clusterName,
		K3sVersion: k3sVersion,

		ControlPlaneHostname:            globals.ControlPlaneHostname,
		ControlPlaneLBBootstrapPublicIP: globals.ControlPlaneLBBootstrapPublicIP,
	}
	// On Local, only this machine reaches the API unless there's a LAN address.
	if globals.CloudProviderName == constants.CloudProviderLocal {
		k3dConfigTemplateValues.APIHostIP = "127.0.0.1"
		if lanAddress := config.ParsedGeneralConfig.Cloud.Local.LANAddress; lanAddress != "" {
			k3dConfigTemplateValues.APIHostIP = "0.0.0.0"
			k3dConfigTemplateValues.APIHost = lanAddress
		}
	}
	// AKS clusters skip the workload-identity mounts : CAPZ authenticates with
	// the AAD service principal directly, so the management cluster hosts no
	// service-account issuer.
	if globals.CloudProviderName == constants.CloudProviderAzure && !config.AKSEnabled() {
		workloadIdentityConfig := config.ParsedGeneralConfig.Cloud.Azure.WorkloadIdentity

		sshKeys := workloadIdentityConfig.OpenIDProviderSSHKeyPair
		pubKeyPath, err := utils.ToAbsolutePath(sshKeys.PublicKeyFilePath)
		if err != nil {
			return fmt.Errorf("canonicalizing OpenID provider SSH public key path: %w", err)
		}
		privKeyPath, err := utils.ToAbsolutePath(sshKeys.PrivateKeyFilePath)
		if err != nil {
			return fmt.Errorf("canonicalizing OpenID provider SSH private key path: %w", err)
		}

		saIssuerURL, err := azure.GetServiceAccountIssuerURL()
		if err != nil {
			return fmt.Errorf("getting Azure ServiceAccount issuer URL: %w", err)
		}

		k3dConfigTemplateValues.WorkloadIdentity = &WorkloadIdentity{
			ServiceAccountIssuerURL: saIssuerURL,

			SSHPublicKeyFilePath:  pubKeyPath,
			SSHPrivateKeyFilePath: privKeyPath,
		}
	}

	// The BYOH agent on every host talks to the management cluster's Kubernetes API.
	if byohConfig := config.ParsedGeneralConfig.Cloud.BYOH; byohConfig != nil {
		k3dConfigTemplateValues.ExternalAPIServer = &ExternalAPIServer{
			Host:   byohConfig.ManagementCluster.APIServerHost,
			Port:   byohConfig.ManagementCluster.APIServerPort,
			BindIP: apiBindIP(ctx, byohConfig.ManagementCluster.APIServerHost),
		}
	}

	k3dConfigAsBytes := templateUtils.ParseAndExecuteTemplate(ctx,
		&templates, constants.TemplateNameK3DConfig, k3dConfigTemplateValues,
	)

	k3dConfigFile, err := os.OpenFile(configPath,
		os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600,
	)
	if err != nil {
		return fmt.Errorf("opening k3d config file %s: %w", configPath, err)
	}
	defer k3dConfigFile.Close()

	if _, err = k3dConfigFile.Write(k3dConfigAsBytes); err != nil {
		return fmt.Errorf("writing k3d config to file: %w", err)
	}

	return nil
}

// apiBindIP is the address the management cluster's API listens on : only apiServerHost, the one
// the hosts use, when it's an address of this machine. Otherwise (a host name, or an address that
// NAT or a port forward maps to this machine), every address, as before.
func apiBindIP(ctx context.Context, apiServerHost string) string {
	const everyAddress = "0.0.0.0"

	ip := net.ParseIP(apiServerHost)
	if ip == nil || ip.To4() == nil { // k3d publishes the API on IPv4.
		return everyAddress
	}
	addrs, err := localInterfaceAddrs()
	if err != nil {
		slog.WarnContext(ctx, "Couldn't list this machine's addresses : the management cluster's API listens on all of them",
			logger.Error(err))
		return everyAddress
	}
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.Equal(ip) {
			return apiServerHost
		}
	}
	return everyAddress
}

// localInterfaceAddrs is a variable so tests can fake this machine's addresses.
var localInterfaceAddrs = net.InterfaceAddrs

// createK3DCluster writes the K3D config to configPath and creates the cluster, unless it exists.
// An existing cluster is reused as it is: its K3s image isn't looked up, and its config isn't
// rewritten.
func createK3DCluster(ctx context.Context, name, configPath string, rt K3DRuntime) error {
	bar := progress.FromCtx(ctx)

	// k3d can't finish a create that stopped part way: start over. One that left nothing worth keeping
	// is deleted right away.
	state, err := rt.CreateState(ctx, name)
	if err != nil {
		return fmt.Errorf("checking for a k3d cluster an earlier run left half created: %w", err)
	}
	if state == createNoLoadBalancer {
		if err := confirmRecreate(ctx, name); err != nil {
			return err
		}
	}
	if state != createDone {
		slog.WarnContext(ctx, "Deleting the k3d cluster an earlier run left half created, to create it again")
		bar.Substep("Deleted the k3d cluster an earlier run left half created")
		if err := rt.ClusterDelete(ctx, name); err != nil {
			return fmt.Errorf("deleting the k3d cluster an earlier run left half created: %w", err)
		}
	}

	exists, err := doesK3dClusterExist(ctx, name, rt)
	if err != nil {
		return fmt.Errorf("checking if k3d cluster exists: %w", err)
	}

	if exists {
		// An earlier run stopped while creating it, or Docker stopped it: what isn't running is started.
		started, err := rt.ClusterStart(ctx, name)
		if err != nil {
			return fmt.Errorf("starting the existing k3d cluster %s: %w. If an earlier run stopped while "+
				"creating it, 'k3d cluster delete %s' deletes it with everything on it (on Local, that's your "+
				"cluster and its data), then run this again", name, err, name)
		}
		if started {
			bar.Substep("Started the stopped nodes of k3d cluster " + name)
		}
		slog.InfoContext(ctx, "Skipped creating the K3D cluster, since it exists")
		bar.Substep("Using the existing k3d cluster " + name)
		return nil
	}

	k3sImage, imageNote, err := getK3sImage(ctx)
	if err != nil {
		return err
	}
	if err := generateK3DClusterConfigFile(ctx, name, configPath, k3sImage); err != nil {
		return fmt.Errorf("generating k3d cluster config file: %w", err)
	}

	slog.InfoContext(ctx, "Creating the K3D cluster", slog.String("k3sImage", k3sImage))

	if imageNote != "" {
		bar.Substep(imageNote)
	}
	release := bar.InProgress("Creating k3d cluster " + name + " (the first run downloads its images)")
	err = rt.ClusterCreate(configPath)
	release()
	if err != nil {
		return fmt.Errorf("creating k3d cluster: %w", err)
	}

	bar.Substep("Created k3d cluster " + name)
	return nil
}

// stdinIsTerminal and askToRecreate are variables so tests can answer for the operator.
var (
	stdinIsTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) } //nolint:gosec // G115: file descriptors fit an int.
	askToRecreate   = askToRecreateCluster
)

// confirmRecreate asks the operator whether k3d cluster name, with servers but no load balancer, may
// be deleted and created again. It may be a finished cluster whose load balancer container was
// removed : on Local that's the operator's cluster, elsewhere the management cluster, with the Cluster
// API objects of the cluster being built. Without a terminal to ask on, the answer is no.
func confirmRecreate(ctx context.Context, name string) error {
	keep := fmt.Errorf("k3d cluster %s has no load balancer, though its servers name one : an earlier run "+
		"stopped while creating it, or the load balancer container was removed. 'k3d cluster delete %s' "+
		"deletes it with everything on it (on Local, that's your cluster and its data), then run this again",
		name, name)
	if !stdinIsTerminal() {
		failure.MarkNotAFailure()
		return keep
	}

	bar := progress.FromCtx(ctx)
	bar.PauseForInput()
	defer bar.Resume()
	recreate, err := askToRecreate(name)
	if err != nil {
		return fmt.Errorf("asking whether to delete k3d cluster %s: %w", name, err)
	}
	if !recreate {
		failure.MarkNotAFailure()
		return keep
	}
	return nil
}

// Defaults to no.
func askToRecreateCluster(name string) (bool, error) {
	recreate := false
	err := ui.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title("k3d cluster "+name+" has no load balancer").
				Description("Its servers name one, but it isn't there : an earlier run stopped while creating "+
					"the cluster, or the load balancer container was removed.\n"+
					"Creating the cluster again deletes everything on it. On Local, that's your cluster and its data."),
			ui.NewConfirm().
				Title("Delete k3d cluster "+name+" and create it again?").
				Affirmative("Yes, delete it").
				Negative("No, keep it").
				Value(&recreate),
		),
	).Run()
	return recreate, err
}

// doesK3dClusterExist returns whether the given K3D cluster exists.
func doesK3dClusterExist(ctx context.Context, name string, rt K3DRuntime) (bool, error) {
	clusters, err := rt.ClusterList(ctx)
	if err != nil {
		return false, fmt.Errorf("listing k3d clusters: %w", err)
	}

	for _, c := range clusters {
		if c.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// K3DClusterExists returns whether the named K3D cluster exists.
func K3DClusterExists(ctx context.Context, name string) (bool, error) {
	return doesK3dClusterExist(ctx, name, DockerRuntime)
}

// DeleteK3DCluster deletes the named K3D management cluster.
func DeleteK3DCluster(ctx context.Context, name string) error {
	return deleteK3DClusterWithRuntime(ctx, name, DockerRuntime)
}

// ConfiguredClusterName returns the k3d cluster's name in the k3d config file at configPath, or ""
// when there's no such file.
func ConfiguredClusterName(configPath string) (string, error) {
	content, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading k3d config %s: %w", configPath, err)
	}

	var k3dConfig struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(content, &k3dConfig); err != nil {
		return "", fmt.Errorf("parsing k3d config %s: %w", configPath, err)
	}
	if k3dConfig.Metadata.Name == "" {
		return "", fmt.Errorf("k3d config %s has no metadata.name", configPath)
	}
	return k3dConfig.Metadata.Name, nil
}

func deleteK3DClusterWithRuntime(ctx context.Context, name string, rt K3DRuntime) error {
	slog.InfoContext(ctx, "Deleting the K3D management cluster", slog.String("name", name))

	if err := rt.ClusterDelete(ctx, name); err != nil {
		return fmt.Errorf("deleting k3d cluster %s: %w", name, err)
	}

	return nil
}

// builtInK3sImagesFn returns the K3s images built into clusteraid. Tests replace it.
var builtInK3sImagesFn = parser.BuiltInK3sImages

// k8sVersionPattern matches K8s versions like v1.36.7, capturing the minor version, 1.36.
var k8sVersionPattern = regexp.MustCompile(`^v(\d+\.\d+)\.\d+$`)

// getK3sImage returns the rancher/k3s tag the K3D cluster runs. On Local, that's the image of
// cluster.k8sVersion itself, so the cluster runs the version the prompt showed. A patch K3s has no
// image for, because it's newer than clusteraid knows or K3s skipped it, runs the newest built-in
// patch of its minor version, with a note saying so. A minor version without built-in images is an
// error listing the versions this clusteraid runs. Elsewhere the K3D cluster is the temporary
// management cluster, with its pinned image.
func getK3sImage(ctx context.Context) (tag, note string, err error) {
	if globals.CloudProviderName != constants.CloudProviderLocal {
		return constants.ManagementClusterK3sVersion, "", nil
	}

	images, err := builtInK3sImagesFn()
	if err != nil {
		return "", "", err
	}

	k8sVersion := config.ParsedGeneralConfig.Cluster.K8sVersion
	minorVersion := ""
	if parts := k8sVersionPattern.FindStringSubmatch(k8sVersion); parts != nil {
		minorVersion = parts[1]
	}
	image, ok := images[minorVersion]
	if !ok {
		return "", "", fmt.Errorf("this clusteraid runs Kubernetes %s on Local; "+
			"set cluster.k8sVersion to one of them, or update clusteraid", joinK8sVersions(images))
	}
	if tag, ok := image.Tags[k8sVersion]; ok {
		return tag, "", nil
	}

	note = fmt.Sprintf("Running Kubernetes %s, the newest %s patch built into clusteraid: K3s has no image for %s",
		image.K8sVersion, "v"+minorVersion, k8sVersion)
	slog.InfoContext(ctx, "K3s has no image for the K8s version general.yaml asks for, running the newest built-in patch",
		slog.String("k8sVersion", k8sVersion), slog.String("k3sImage", image.Tag))
	return image.Tag, note, nil
}

// joinK8sVersions lists the K8s versions the given K3s images run, oldest first, like
// "v1.35.11, v1.36.7 or v1.37.3".
func joinK8sVersions(images map[string]parser.K3sImage) string {
	versions := make([]string, 0, len(images))
	for _, image := range images {
		versions = append(versions, image.K8sVersion)
	}
	sort.Slice(versions, func(i, j int) bool {
		return version.MustParseSemantic(versions[i]).LessThan(version.MustParseSemantic(versions[j]))
	})

	if len(versions) < 2 {
		return strings.Join(versions, "")
	}
	return strings.Join(versions[:len(versions)-1], ", ") + " or " + versions[len(versions)-1]
}
