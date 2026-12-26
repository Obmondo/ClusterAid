// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/Obmondo/clusteraid/pkg/cloud"
	"github.com/Obmondo/clusteraid/pkg/cloud/hetzner"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	gitUtils "github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// drillArgs are the flags of `cluster recover` a drill looks at.
type drillArgs struct {
	// managementClusterName is --management-cluster-name, which a drill refuses: its k3d cluster is
	// always named after the drill.
	managementClusterName string

	// yes deletes the drill at the end without asking. It answers no other question.
	yes bool
}

// drillCloud is what a drill does in the cloud itself. Cluster API creates the rest.
type drillCloud interface {
	DrillNameTaken(ctx context.Context, drill string) ([]string, error)
	DeleteDrillResources(ctx context.Context, drill, live string) ([]string, error)
	CreateHCloudSSHKey(ctx context.Context, name string, sshKeyPair config.SSHKeyPairConfig) error
	GetVMSpecs(ctx context.Context, machineType string) (*cloud.VMSpec, error)
}

// Tests replace these.
var (
	drillCloudFn = func() (drillCloud, error) {
		provider, ok := globals.CloudProvider.(*hetzner.Hetzner)
		if !ok {
			return nil, errors.New("the cloud provider isn't Hetzner")
		}
		return provider, nil
	}
	drillCancelledFn               = exitCancelled
	checkArgoCDKeyReadOnlyFn       = checkArgoCDKeyReadOnly
	createDevEnvFn                 = CreateDevEnv
	provisionAndSetupMainClusterFn = provisionAndSetupMainCluster
	restoreDrillDatabasesFn        = (*drillRun).restoreDatabases
	prepareDrillFilesFn            = (*drillRun).prepareFiles
	remoteBranchExistsFn           = gitUtils.RemoteBranchExists
	deleteRemoteBranchFn           = gitUtils.DeleteRemoteBranch
)

// drillRun is one drill: a throwaway copy of a cluster, with only its databases restored.
type drillRun struct {
	plan  drillPlan
	home  drillHome
	cloud drillCloud

	// live is the live cluster's config. The drill reads it and never changes it.
	live *config.GeneralConfig

	databases []drillDatabase

	// published is set once the drill's files are on its branch.
	published bool
}

// runDrill builds a throwaway copy of the cluster beside the live one, restores its databases from
// their backups, reports which came back, and offers to delete the copy. The copy has its own name,
// folder, git branch, servers and network, and writes no backups. However the run ends, it offers to
// delete what it created.
func runDrill(ctx context.Context, args drillArgs) {
	for _, refusal := range []string{drillRefusal(), drillFlagsRefusal(args)} {
		if refusal != "" {
			stopWithoutReport(ctx, refusal)
			return
		}
	}
	provider, err := drillCloudFn()
	if err != nil {
		stop(ctx, "Couldn't reach Hetzner: "+err.Error()+". Nothing was created.")
		return
	}

	live := config.ParsedGeneralConfig
	fmt.Println(ui.Heading("Drill · throwaway copy") + ": prove " + live.Cluster.Name + "'s backups restore\n")

	homes, err := findDrillHomes(constants.OutputsDirectory)
	if err != nil {
		stop(ctx, "Couldn't look for an earlier drill: "+err.Error()+". Nothing was created.")
		return
	}
	if len(homes) > 0 {
		if left := homes[0].record; left.Live != live.Cluster.Name {
			stop(ctx, fmt.Sprintf("%s is a drill of %s, not of %s. Nothing was changed.", homes[0].dir, left.Live, live.Cluster.Name))
			return
		}
		if err := newDrillCleanup(homes[0], provider, newConsent(args.yes)).offerToDelete(ctx, drillStopped); err != nil {
			stop(ctx, "Part of the earlier drill is still there: "+err.Error())
		}
		return
	}

	plan, refusal := planDrill(ctx, provider)
	if refusal != "" {
		stop(ctx, refusal+" Nothing was created.")
		return
	}

	home, err := createDrillHome(constants.OutputsDirectory, plan)
	if err != nil {
		stop(ctx, "Couldn't write the drill's folder: "+err.Error()+". Nothing else was created.")
		return
	}
	run := &drillRun{plan: plan, home: home, cloud: provider, live: live}

	// Ctrl+C ends the run's own work before the cleanup asks. The cleanup keeps its own context.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cleanup := newDrillCleanup(home, provider, newConsent(args.yes))
	offerToDelete := func() { _ = cleanup.offerToDelete(ctx, drillStopped) }
	failure.BeforeExit(offerToDelete)
	stopListening := onInterruptFn(func() {
		failure.MarkNotAFailure()
		cancel()
		progress.StopActive()
		offerToDelete()
	})
	defer stopListening()

	results, err := run.build(runCtx)
	if err != nil {
		stop(ctx, "The drill stopped: "+err.Error())
		return
	}
	fmt.Println(ui.RenderBox(drillResultTitle(results), drillResultColour(results), drillResultLines(plan, results)...))
	fmt.Println("  To look into the drill: " + ui.Command("export KUBECONFIG="+constants.OutputPathMainClusterKubeconfig))
	cleanupErr := cleanup.offerToDelete(ctx, endingOf(results))

	if failed := failedDatabases(results); len(failed) > 0 {
		stop(ctx, "The drill couldn't restore "+strings.Join(failed, " and ")+" from "+live.Cluster.Name+"'s backups. "+
			live.Cluster.Name+" wasn't changed.")
		return
	}
	if cleanupErr != nil {
		stop(ctx, "The backups restore, but part of the drill is still there: "+cleanupErr.Error())
	}
}

// drillRefusal says why this cluster can't be drilled, or "".
func drillRefusal() string {
	if refusal := drillClusterRefusal(); refusal != "" {
		return refusal + " Nothing was created."
	}
	return ""
}

func drillClusterRefusal() string {
	if globals.CloudProviderName != constants.CloudProviderHetzner || hetznerMode() != constants.HetznerModeHCloud {
		provider := globals.CloudProviderName
		if provider == constants.CloudProviderHetzner {
			provider += " " + hetznerMode()
		}
		return fmt.Sprintf("A drill can copy only Hetzner cloud (hcloud) clusters yet, and %s is a %s cluster.",
			config.ParsedGeneralConfig.Cluster.Name, provider)
	}
	if !config.VPNClusterEnabled() {
		return "A drill restores the Keycloak and NetBird databases of a VPN cluster, and " +
			config.ParsedGeneralConfig.Cluster.Name + " isn't one (cluster.type)."
	}
	if len(backedUpDatabases()) == 0 {
		return config.ParsedGeneralConfig.Cluster.Name + " has no database backups to restore " +
			"(cloud.disasterRecovery.databaseBackups in general.yaml)."
	}
	if keys := config.ParsedSecretsConfig.DisasterRecovery; keys == nil || keys.DatabaseBackups == nil {
		return "secrets.yaml has no disasterRecovery.databaseBackups keys to read the database backups with."
	}
	if hetznerConfig := config.ParsedGeneralConfig.Cloud.Hetzner; hetznerConfig == nil || hetznerConfig.ControlPlane.HCloud == nil {
		return "general.yaml has no cloud.hetzner.controlPlane.hcloud to copy."
	}

	// The checks on what the copy leaves out hold for released charts only.
	version := config.ParsedGeneralConfig.Forks.KubeaidFork.Version
	if older, known := kubeAidVersionOlderThan(version, constants.OldestDatabaseRecoveryKubeAidVersion); older || !known {
		return fmt.Sprintf("A drill needs a KubeAid release, %s or newer, and %s runs %q (forkURLs.kubeaid.version).",
			constants.OldestDatabaseRecoveryKubeAidVersion, config.ParsedGeneralConfig.Cluster.Name, version)
	}
	return ""
}

// drillFlagsRefusal says why a drill can't run the way it was started, or "".
func drillFlagsRefusal(args drillArgs) string {
	if args.managementClusterName != "" {
		return "A drill's k3d cluster is named after the drill, so --" + constants.FlagNameManagementClusterName + " can't be set. Nothing was created."
	}
	if !stdinIsTerminal() {
		return "A drill asks what to restore and before it spends money, and there's no terminal to ask on. " +
			"--yes only answers whether to delete the drill at the end. Nothing was created."
	}
	return ""
}

// planDrill asks for the drill's name, restore points and bucket keys, then shows the plan and asks
// to go on. It only reads: a refusal or a cancel leaves nothing behind.
func planDrill(ctx context.Context, provider drillCloud) (drillPlan, string) {
	refuse := func(what string, err error) (drillPlan, string) {
		if errors.Is(err, huh.ErrUserAborted) {
			drillCancelledFn()
			return drillPlan{}, "Cancelled."
		}
		return drillPlan{}, what + ": " + err.Error() + "."
	}
	live := config.ParsedGeneralConfig.Cluster.Name

	var refusal string
	progress.While(os.Stderr, "Checking that ArgoCD's key can only read kubeaid-config", func() {
		refusal = checkArgoCDKeyReadOnlyFn(ctx)
	})
	if refusal != "" {
		return drillPlan{}, refusal
	}

	name, err := askDrillName(live)
	if err != nil {
		return refuse("Couldn't ask for the drill's name", err)
	}
	if err := checkDrillName(name, live); err != nil {
		return refuse("The drill can't be named "+name, err)
	}
	var taken []string
	progress.While(os.Stderr, "Checking that the name is free on Hetzner", func() { taken, err = provider.DrillNameTaken(ctx, name) })
	if err != nil {
		return refuse("Couldn't check that the name is free on Hetzner", err)
	}
	if len(taken) > 0 {
		return drillPlan{}, fmt.Sprintf("The Hetzner project already has %s. A drill named %s would delete by that name, "+
			"so pick another name.", strings.Join(taken, ", "), name)
	}
	k3dName := constants.ManagementClusterNamePrefix + name
	exists, err := k3dClusterExistsFn(ctx, k3dName)
	if err != nil {
		return refuse("Couldn't check for a k3d cluster named "+k3dName, err)
	}
	if exists {
		return drillPlan{}, "A k3d cluster named " + k3dName + " already runs on this machine. Pick another name."
	}

	var inventories []databaseInventory
	progress.While(os.Stderr, readingDatabaseBackups, func() { inventories, err = takeDatabaseInventoryFn(ctx) })
	if err != nil {
		return refuse("Couldn't read the database backups", err)
	}
	checkBackupsForDrill(ctx, inventories)
	if !slices.ContainsFunc(inventories, databaseInventory.Restorable) {
		return drillPlan{}, "No database has a finished backup, so there's nothing to test."
	}
	for i := range inventories {
		inventories[i].LeaveOut = true
	}
	fmt.Println(strings.Join(latestPointLines(inventories, time.Now()), "\n") + "\n")
	picked, err := newRecoveryPlan(inventories, false)
	if err != nil {
		return refuse("Couldn't ask how to restore the databases", err)
	}
	plan := drillPlan{Name: name, Live: live, Branch: gitUtils.PRBranch(name, "drill"), Databases: picked.Databases}
	if len(plan.restores()) == 0 {
		return drillPlan{}, "No database is left to restore, so the drill would prove nothing."
	}

	if plan.keys, err = askDrillBucketKeys(); err != nil {
		return refuse("Couldn't ask for the bucket keys", err)
	}
	if plan.keys == nil {
		if err := askToUseLiveKeys(live); err != nil {
			return refuse("Couldn't ask about the live bucket keys", err)
		}
		plan.keys, plan.liveKeys = config.ParsedSecretsConfig.DisasterRecovery.DatabaseBackups, true
	}
	progress.While(os.Stderr, "Checking that the keys can read the database backups", func() { err = checkDrillBucketKeys(ctx, plan) })
	if err != nil {
		return refuse("Those keys can't read the database backups", err)
	}

	progress.While(os.Stderr, "Picking the size of the drill's worker", func() {
		plan.worker, err = drillWorker(ctx, provider, config.ParsedGeneralConfig.Cloud.Hetzner)
	})
	if err != nil {
		return refuse("Couldn't size the drill's worker", err)
	}
	fmt.Println(ui.RenderBox("Drill plan", ui.Accent, drillPlanLines(plan)...))
	agreed, err := askToStartDrill(name)
	if err != nil {
		return refuse("Couldn't ask to start the drill", err)
	}
	if !agreed {
		failure.MarkNotAFailure()
		return drillPlan{}, "The drill wasn't started."
	}
	plan.Created = time.Now().UTC().Truncate(time.Second)
	return plan, ""
}

// build creates the copy and restores its databases. It switches the process to the drill's own
// config, outputs and workspace first, so nothing after that can use the live cluster's.
func (r *drillRun) build(ctx context.Context) ([]drillResult, error) {
	bar := progress.New("Drill")
	defer bar.Finish()
	bar.SetTotalSteps(5)
	ctx = progress.WithBar(ctx, bar)

	if err := r.switchToDrill(); err != nil {
		return nil, err
	}

	bar.Describe("Checking git and the databases' settings")
	auth, err := gitAuthMethodFn(ctx)
	if err != nil {
		return nil, fmt.Errorf("setting up git: %w", err)
	}
	if err := prepareDrillFilesFn(r, ctx, auth); err != nil {
		return nil, err
	}

	// A key the live cluster registered is used as it is. Only a new one is named after the drill.
	keyPair := config.ParsedGeneralConfig.Cloud.Hetzner.SSHKeyPair
	if err := r.cloud.CreateHCloudSSHKey(ctx, r.plan.Name, keyPair.SSHKeyPairConfig); err != nil {
		return nil, fmt.Errorf("registering the SSH key on Hetzner: %w", err)
	}

	args := &CreateDevEnvArgs{
		ManagementClusterName: r.plan.k3dName(),
		SkipMonitoringSetup:   true,
		GitAccessChecked:      true,
		Drill:                 r,
	}
	bar.Describe("Creating the drill's management cluster")
	createDevEnvFn(ctx, args)

	bar.Describe("Provisioning the drill cluster")
	r.provision(ctx, args, auth)

	bar.Describe("Restoring the databases")
	return restoreDrillDatabasesFn(r, ctx)
}

// provision never pivots: Cluster API stays in k3d, so deleting k3d first stops it from creating
// again what the cleanup deletes.
func (r *drillRun) provision(ctx context.Context, args *CreateDevEnvArgs, auth transport.AuthMethod) {
	provisionAndSetupMainClusterFn(ctx, ProvisionAndSetupMainClusterArgs{
		BootstrapClusterArgs: &BootstrapClusterArgs{CreateDevEnvArgs: args, SkipClusterctlMove: true},
		GitAuthMethod:        auth,
	})
}

// switchToDrill makes the rest of the process work on the copy.
func (r *drillRun) switchToDrill() error {
	drill := drillConfig(r.live, r.plan)
	if drill.Cluster.Name == r.live.Cluster.Name || drill.Forks.KubeaidConfigFork.Directory == r.live.Forks.KubeaidConfigFork.Directory {
		return errors.New("the drill has the live cluster's name or folder")
	}
	if err := os.MkdirAll(r.home.workspace(), 0o700); err != nil {
		return fmt.Errorf("creating the drill's workspace: %w", err)
	}

	config.ParsedGeneralConfig = drill
	config.ParsedSecretsConfig = &config.SecretsConfig{
		Hetzner: &config.HetznerCredentials{APIToken: config.ParsedSecretsConfig.Hetzner.APIToken},
	}
	constants.UseOutputsHome(r.home.dir)
	constants.UseTemporaryDirectory(r.home.workspace())
	return nil
}
