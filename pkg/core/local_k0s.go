// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/k0sproject/k0sctl/action"
	"github.com/k0sproject/k0sctl/phase"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	log "github.com/sirupsen/logrus"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/assert"
	"github.com/Obmondo/clusteraid/pkg/utils/kernel"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes/k0s"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// Seams for the tests.
var (
	applyLocalK0sFn = applyLocalK0s
	resetLocalK0sFn = resetLocalK0s
	k0sInstalledFn  = func() bool { return installedK0sBinary() != "" && k0sServiceInstalled() }
)

// k0sBinaryPaths are where k0sctl installs k0s : /opt/bin on Flatcar, /usr/local/bin elsewhere.
var k0sBinaryPaths = []string{"/usr/local/bin/k0s", "/opt/bin/k0s"}

// k0sServicePaths are where k0s installs its controller's service, with systemd or OpenRC. 'k0s
// reset' removes it, with the cluster, and leaves the binary.
var k0sServicePaths = []string{"/etc/systemd/system/k0scontroller.service", "/etc/init.d/k0scontroller"}

func k0sServiceInstalled() bool {
	return slices.ContainsFunc(k0sServicePaths, func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

// installedK0sBinary is the k0s binary k0sctl installed on this machine, or "" when there's none.
func installedK0sBinary() string {
	for _, path := range k0sBinaryPaths {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// Tests replace these.
var (
	staleLocalKernelFn    = kernel.StaleLocal
	localNodeReadyFn      = localNodeReady
	installedK0sVersionFn = installedK0sVersion
)

// checkLocalKernel stops when the running kernel's modules are gone, unless k0s runs here already,
// its node is Ready, and k0sVersion is the version installed. That node goes on with the modules it
// has loaded, so a rerun only warns. A new install, or a node that isn't Ready, would never get
// Ready. An upgrade restarts the network, which may need a module the node can't load, and on the
// only node that takes the cluster down.
func checkLocalKernel(ctx context.Context, k0sVersion string) error {
	running, err := staleLocalKernelFn(ctx)
	switch {
	case err != nil:
		return err
	case running == "":
		return nil
	case !k0sInstalledFn() || !localNodeReadyFn(ctx):
		return errors.New("this machine " + kernel.StaleProblem(running))
	case installedK0sVersionFn(ctx) != k0sVersion:
		return errors.New("this machine " + kernel.StaleUpgradeProblem(running))
	}
	printWarning(ctx, "This machine "+kernel.StaleWarning(running), "")
	return nil
}

// localNodeReady reports whether the API of the k0s cluster on this machine answers, and its node
// is Ready.
func localNodeReady(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	clusterClient, err := localK0sClient(ctx)
	if err != nil {
		return false
	}
	return kubernetes.AllNodesReady(ctx, clusterClient)
}

// applyLocalK0s installs k0s k0sVersion, the k0s release of cluster.k8sVersion, on this machine
// with k0sctl, or upgrades it to that, then writes the kubeconfigs. Rerunning it converges the install.
func applyLocalK0s(ctx context.Context, k0sVersion string) error {
	if err := checkK0sIsOurs(ctx); err != nil {
		return err
	}
	if err := checkLocalKernel(ctx, k0sVersion); err != nil {
		return err
	}
	if pending := kernel.PendingUpdates(); len(pending) > 0 {
		printWarning(ctx, "A kernel update is waiting for a reboot: reboot first if you can, so k0s starts on the new kernel",
			"waiting: "+strings.Join(pending, ", "))
	}
	// Once k0s runs, it holds these ports itself.
	if !k0sInstalledFn() {
		if err := k0s.CheckPortsFree(); err != nil {
			return err
		}
	}
	if err := k0s.EnsureSudo(ctx); err != nil {
		return err
	}
	raised, err := k0s.EnsureInotifyLimits(ctx)
	if err != nil {
		return err
	}
	if raised {
		progress.FromCtx(ctx).Substep("Raised the inotify limits containerd needs, in " + k0s.SysctlConfPath)
	}
	// A rerun of bootstrap with a newer cluster.k8sVersion upgrades k0s too : one minor version at a
	// time, like 'cluster upgrade'.
	if current, _ := runningK0sVersion(ctx); current != "" {
		if err := validateK8sVersionHop(current, k0sVersion); err != nil && !errors.Is(err, errK8sVersionAlreadyAtTarget) {
			return err
		}
	}

	cluster, err := k0s.WriteConfig(ctx, k0sVersion, k0sInstalledFn())
	if err != nil {
		return err
	}
	manager, err := newK0sctlManager(cluster)
	if err != nil {
		return err
	}

	var kubeconfig bytes.Buffer
	apply := action.NewApply(action.ApplyOptions{
		Manager:              manager,
		KubeconfigOut:        &kubeconfig,
		KubeconfigAPIAddress: k0s.APIAddress,
		KubeconfigCluster:    config.ParsedGeneralConfig.Cluster.Name,
	})
	if err := runK0sctl(ctx, "apply", apply.Run); err != nil {
		return fmt.Errorf("installing k0s %s with k0sctl: %w", k0sVersion, err)
	}
	// k0sctl may have restarted the kubelet : once it's back, it renews its Lease after this.
	applied := time.Now()
	progress.FromCtx(ctx).Substep("k0s " + k0sVersion + " is installed")
	if err := k0s.WriteKubeconfigs(kubeconfig.Bytes()); err != nil {
		return err
	}

	// k0sctl can be done before the API answers, as it restarts k0s, even on a rerun. The node
	// keeps showing Ready while its kubelet restarts, and turns Ready only once its network is up.
	release := progress.FromCtx(ctx).InProgress("Waiting for the node to be Ready (up to 10m)")
	clusterClient, err := kubernetes.WaitForNodesReady(ctx, constants.OutputPathManagementClusterHostKubeconfig, applied, 10*time.Minute,
		kubernetes.NodeWaitHints{
			NotRegistered: "no node yet: 'sudo journalctl -u k0scontroller' shows why",
			NotReady:      "node not Ready yet, often images still pulling: 'kubectl describe node' shows why",
		})
	release()
	if err != nil {
		return err
	}
	progress.FromCtx(ctx).Substep("The node is Ready")
	return kubernetes.UseVanillaControlPlaneLabel(ctx, clusterClient)
}

// Tests replace it.
var isInstalledK0sClusterFn = k0s.IsInstalledCluster

// checkK0sIsOurs stops when this machine runs a k0s this config didn't install : another
// clusteraid config's cluster, or one installed by hand, also after this config's was reset.
// Installing, upgrading or deleting would take it over.
func checkK0sIsOurs(ctx context.Context) error {
	if !k0sInstalledFn() {
		return nil
	}
	const deleteIt = "Delete it with 'clusteraid cluster delete main' and that config's --configs-directory, " +
		"or with 'sudo k0s reset'"
	cluster, err := k0s.ReadConfig()
	if err != nil {
		return err
	}
	if cluster == nil {
		return fmt.Errorf("k0s on this machine wasn't installed by this config, as %s isn't there: it's another "+
			"clusteraid config's cluster, or one installed by hand. %s", constants.OutputPathLocalK0sctlConfig, deleteIt)
	}
	same, known, err := isInstalledK0sClusterFn(ctx)
	if err != nil {
		return err
	}
	if known && !same {
		return fmt.Errorf("k0s on this machine isn't the cluster this config installed, as its CA %s isn't the one "+
			"kept in %s: this config's cluster was reset, and another clusteraid config or a hand install put k0s "+
			"here since. %s", k0s.CAPath, constants.OutputPathLocalK0sCA, deleteIt)
	}
	return nil
}

// resetLocalK0s removes k0s from this machine with k0sctl, with everything stored in the cluster.
func resetLocalK0s(ctx context.Context) error {
	if err := k0s.EnsureSudo(ctx); err != nil {
		return err
	}

	cluster, err := k0s.ReadConfig()
	if err != nil {
		return err
	}
	if cluster == nil {
		return fmt.Errorf("no k0sctl config at %s to reset k0s with", constants.OutputPathLocalK0sctlConfig)
	}
	manager, err := newK0sctlManager(cluster)
	if err != nil {
		return err
	}

	// The operator agreed already, so k0sctl doesn't ask again.
	phase.Force = true
	defer func() { phase.Force = false }()
	return runK0sctl(ctx, "reset", action.Reset{Manager: manager, Stdout: os.Stdout}.Run)
}

// newK0sctlManager sets up a k0sctl phase manager the way 'k0sctl apply' does.
func newK0sctlManager(cluster *v1beta1.Cluster) (*phase.Manager, error) {
	manager, err := phase.NewManager(cluster)
	if err != nil {
		return nil, fmt.Errorf("creating k0sctl phase manager: %w", err)
	}
	manager.Concurrency = cluster.Spec.Options.Concurrency.Limit
	manager.ConcurrentUploads = cluster.Spec.Options.Concurrency.Uploads
	return manager, nil
}

// runK0sctl runs a k0sctl action, its output tamed by streamToolOutput : the spinner shows the
// phase, the terminal keeps warnings and errors. --debug shows all of k0sctl's output instead.
func runK0sctl(ctx context.Context, logLabel string, run func(context.Context) error) error {
	keepSudo, stopKeepingSudo := context.WithCancel(ctx)
	defer stopKeepingSudo()
	k0s.KeepSudo(keepSudo)

	// logrus is global : put back what the rest of the run, like Argo CD's client, logs with.
	logger := log.StandardLogger()
	formatter, level := logger.Formatter, logger.GetLevel()
	defer func() {
		log.SetFormatter(formatter)
		log.SetLevel(level)
		log.SetOutput(os.Stderr)
	}()
	log.SetFormatter(k0sctlLogFormatter{})

	if globals.IsDebugModeEnabled {
		log.SetLevel(log.DebugLevel)
		log.SetOutput(os.Stderr)
		return run(ctx)
	}

	log.SetLevel(log.InfoLevel)
	return streamToolOutput(ctx, "k0sctl", "k0sctl "+logLabel, parseK0sctlLogLine, func() error {
		// os.Stderr is streamToolOutput's pipe while this runs.
		log.SetOutput(os.Stderr)
		return run(ctx)
	})
}

// k0sctlLogFormatter writes k0sctl's log lines as 'INFO message', for parseK0sctlLogLine.
type k0sctlLogFormatter struct{}

func (k0sctlLogFormatter) Format(entry *log.Entry) ([]byte, error) {
	level := strings.ToUpper(entry.Level.String())
	if len(level) > 4 {
		level = level[:4]
	}
	return []byte(level + " " + entry.Message + "\n"), nil
}

// k0sctlPhasePrefix starts the line k0sctl logs as each phase begins.
const k0sctlPhasePrefix = "==> Running phase: "

// parseK0sctlLogLine shows the phase each k0sctl line starts, the k0s download, and warnings and
// errors. The rest, like the commands it runs on the host, goes to the log file only.
func parseK0sctlLogLine(line string) (level, message string, ok bool) {
	level, message, found := strings.Cut(line, " ")
	if !found {
		return "", "", false
	}
	switch level {
	case "WARN", "ERRO", "FATA", "PANI":
		// Reset resets the leader twice, as a controller, then as the leader : k0s is gone by then.
		if strings.Contains(message, "k0s reported failure") && strings.Contains(message, "No such file or directory") {
			return "", "", false
		}
		return level, message, true
	case "INFO":
		// The download is most of a first install on a slow line : say what's going on.
		if rest, ok := strings.CutPrefix(message, "downloading k0s "); ok {
			return level, "Downloading k0s " + strings.Replace(rest, " binary for ", " for ", 1) + ", about 250 MB", true
		}
		title, isPhase := strings.CutPrefix(message, k0sctlPhasePrefix)
		return level, title, isPhase
	}
	return "", "", false
}

// deleteLocalK0sCluster removes k0s from this machine, after asking, then offers to delete the
// files only the cluster used.
func deleteLocalK0sCluster(ctx context.Context, c consent) {
	bar := progress.FromCtx(ctx)

	if !k0sInstalledFn() {
		stop(ctx, "k0s isn't installed on this machine, so there's no "+clusterName()+" to delete. Nothing was deleted.")
		return
	}

	assert.AssertErrNil(ctx, checkK0sIsOurs(ctx), "Didn't delete anything")

	agreed, reason := c.confirm(ctx, deletionPrompt{
		title: "Delete the k0s cluster",
		description: fmt.Sprintf("%s is k0s on this machine. Deleting it removes k0s, with the cluster's "+
			"data under /var/lib/k0s. Volumes under /var/openebs/local stay.", clusterName()),
		question:    "Delete " + clusterName() + "?",
		affirmative: "Yes, delete it",
	})
	if !agreed {
		stopWithoutReport(ctx, "Didn't delete "+clusterName()+withReason(reason)+". Nothing was deleted.")
		return
	}

	bar.Describe("Deleting " + clusterName())
	assert.AssertErrNil(ctx, resetLocalK0sFn(ctx), "Failed removing k0s from this machine")
	bar.Substep("Deleted " + clusterName())

	notes := offerToDeleteFiles(ctx, c,
		clusterName()+" is deleted, so its kubeconfigs and k0sctl config aren't needed any more.",
		constants.OutputPathManagementClusterHostKubeconfig,
		constants.OutputPathManagementClusterLANKubeconfig,
		constants.OutputPathLocalK0sctlConfig,
		constants.OutputPathLocalK0sCA,
	)

	notes = append(notes, "Left on this machine, for you to remove when you don't need them:\n"+
		"  volumes:              sudo rm -rf /var/openebs/local\n"+
		"  inotify limits:       sudo rm "+k0s.SysctlConfPath+"\n"+
		"  k0s downloads cache:  rm -rf ~/.cache/k0sctl")

	bar.Finish()
	printDeleteNotes("Deleted "+clusterName(), notes)
}

// UpgradeLocalK0sCluster upgrades the k0s on this machine to cluster.k8sVersion. Like every
// Kubernetes upgrade, it goes one minor version at a time. Rerunning it converges the install.
func UpgradeLocalK0sCluster(ctx context.Context) {
	bar := progress.New("Upgrading cluster")
	defer bar.Finish()
	ctx = progress.WithBar(ctx, bar)

	assert.Assert(ctx, k0sInstalledFn(), "k0s isn't installed on this machine: run 'clusteraid cluster bootstrap' first")

	k0sVersion, err := k0s.Release(ctx, installedK0sVersionFn(ctx))
	assert.AssertErrNil(ctx, err, "No k0s release for cluster.k8sVersion")
	bar.Describe(fmt.Sprintf("Upgrading %s to k0s %s", clusterName(), k0sVersion))

	// A cluster that doesn't answer is applied again, to converge it.
	if current, live := runningK0sVersion(ctx); current != "" {
		err := validateK8sVersionHop(current, k0sVersion)
		if errors.Is(err, errK8sVersionAlreadyAtTarget) && live && installedK0sVersionFn(ctx) == k0sVersion {
			bar.Substep(clusterName() + " already runs k0s " + k0sVersion + ": nothing to upgrade")
			return
		}
		if !errors.Is(err, errK8sVersionAlreadyAtTarget) {
			assert.AssertErrNil(ctx, err, "Kubernetes version upgrade rejected")
		}
	}

	assert.AssertErrNil(ctx, applyLocalK0sFn(ctx, k0sVersion), "Failed upgrading k0s on this machine")
	bar.Substep("Upgraded " + clusterName() + " to k0s " + k0sVersion)
}

// installedK0sVersion is the version of the k0s binary on this machine, like v1.36.8+k0s.1 : the
// kubelet's version doesn't tell k0s builds apart, and the k0sctl config, written before k0sctl
// runs, names the version a failed upgrade didn't install.
func installedK0sVersion(ctx context.Context) string {
	binary := installedK0sBinary()
	if binary == "" {
		return ""
	}
	output, err := exec.CommandContext(ctx, binary, "version").Output() //nolint:gosec // one of k0sBinaryPaths
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// runningK0sVersion is the Kubernetes version the k0s on this machine runs, for the one minor
// version at a time check : the kubelet's, with live set, or when the cluster doesn't answer, the
// binary's. It's "" when k0s isn't installed.
func runningK0sVersion(ctx context.Context) (current string, live bool) {
	if !k0sInstalledFn() {
		return "", false
	}
	if current, found := liveLocalK0sVersionFn(ctx); found {
		return current, true
	}
	return installedK0sVersionFn(ctx), false
}

// Tests replace it.
var liveLocalK0sVersionFn = liveLocalK0sVersion

// liveLocalK0sVersion is the kubelet version of the k0s cluster on this machine, like v1.36.8+k0s,
// which compares equal to the k0s version v1.36.8+k0s.0.
func liveLocalK0sVersion(ctx context.Context) (string, bool) {
	clusterClient, err := localK0sClient(ctx)
	if err != nil {
		return "", false
	}
	return lowestNodeKubeletVersion(ctx, clusterClient)
}

// localK0sClient is a client for the k0s cluster on this machine. The kubeconfig it reads is a K3D
// cluster's after a switch from K3D, until k0sctl writes its own : k0s's names k0s.APIAddress.
func localK0sClient(ctx context.Context) (client.Client, error) {
	path := constants.OutputPathManagementClusterHostKubeconfig
	kubeConfig, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading kubeconfig %s: %w", path, err)
	}
	for _, cluster := range kubeConfig.Clusters {
		if cluster.Server != k0s.APIAddress {
			return nil, fmt.Errorf("kubeconfig %s is for %s, not k0s on this machine", path, cluster.Server)
		}
	}
	return kubernetes.CreateKubernetesClient(ctx, path)
}
