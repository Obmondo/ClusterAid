// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	gitUtils "github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// drillCleanup deletes one drill: only what carries its name. It returns errors and never ends the
// run itself, since it also runs while a run is ending.
type drillCleanup struct {
	home    drillHome
	cloud   drillCloud
	consent consent
	once    sync.Once

	// err is what stopped a deletion the operator asked for.
	err error
}

func newDrillCleanup(home drillHome, provider drillCloud, c consent) *drillCleanup {
	// Ctrl+C at the question keeps the drill, and says how to delete it.
	c.cancel = func() {}
	return &drillCleanup{home: home, cloud: provider, consent: c}
}

// offerToDelete asks once per run, however often it's called: at the end, from a failure or on Ctrl+C.
func (c *drillCleanup) offerToDelete(ctx context.Context, ending drillEnding) error {
	c.once.Do(func() { c.offer(context.WithoutCancel(ctx), ending) })
	return c.err
}

func (c *drillCleanup) offer(ctx context.Context, ending drillEnding) {
	record := c.home.record
	// A drill that ran to its end just showed its result. A stopped one says what it left.
	if ending == drillStopped {
		fmt.Fprintln(os.Stderr, ui.RenderBox("Drill "+record.Name, ui.Accent, drillLeftLines(record, c.k3dName())...))
	}
	agreed, reason := c.consent.confirm(ctx, deletionPrompt{
		question:    "Delete the drill cluster now?",
		affirmative: "Yes, delete it",
		negative:    "No, keep it (Hetzner keeps billing)",
		// A copy that didn't come back is what shows why.
		defaultYes: ending == drillRestored,
	})
	if !agreed {
		c.printKept("Kept " + record.Name + withReason(reason) + ". Hetzner bills it until it's deleted.")
		return
	}
	if c.err = c.delete(ctx); c.err != nil {
		c.printKept("Couldn't delete all of " + record.Name + ": " + c.err.Error())
		return
	}
	fmt.Fprintln(os.Stderr, "  Deleted the drill "+record.Name)
}

func drillLeftLines(record drillRecord, k3dName string) []string {
	return []string{
		drillField("Started", utcLabel(record.Created)),
		drillField("Deletes", "its Hetzner servers, load balancer, network, disks,"),
		drillField("", "k3d cluster "+k3dName+", its git branch"),
		drillField("", "and its folder on this machine"),
		drillField("Keeps", record.Live+" and everything of it"),
	}
}

func (c *drillCleanup) printKept(note string) {
	fmt.Fprint(os.Stderr, ui.RenderNextStepsBox("Drill still there", noteLines([]string{
		note, "To delete it, run this on this machine:" + commandLine(rerunDrillCommand()),
	})))
}

func rerunDrillCommand() string {
	return "clusteraid cluster recover --" + constants.FlagNameKind + " " + string(recoverKindDrill)
}

func (c *drillCleanup) k3dName() string {
	return constants.ManagementClusterNamePrefix + c.home.record.Name
}

// delete goes on after a failed step only where the next one doesn't depend on it. The folder with the
// record goes last, so a run that stopped halfway can be finished by the next.
func (c *drillCleanup) delete(ctx context.Context) error {
	// The run adds its branch to the record once the cleanup is set up already.
	home, err := readDrillHome(c.home.dir)
	if err != nil {
		return fmt.Errorf("reading the drill's record: %w. Nothing was deleted", err)
	}
	c.home = home
	record := home.record

	// First, because Cluster API runs in it and would create the servers again.
	exists, err := k3dClusterExistsFn(ctx, c.k3dName())
	if err != nil {
		return fmt.Errorf("looking for k3d cluster %s: %w. Nothing on Hetzner was deleted, because it would be created again", c.k3dName(), err)
	}
	if exists {
		if err := deleteK3DClusterFn(ctx, c.k3dName()); err != nil {
			return fmt.Errorf("deleting k3d cluster %s: %w. Nothing on Hetzner was deleted, because it would be created again", c.k3dName(), err)
		}
		fmt.Fprintln(os.Stderr, "  Deleted k3d cluster "+c.k3dName())
	}

	deleted, cloudErr := c.cloud.DeleteDrillResources(ctx, record.Name, record.Live)
	for _, resource := range deleted {
		fmt.Fprintln(os.Stderr, "  Deleted "+resource)
	}
	if cloudErr != nil {
		cloudErr = fmt.Errorf("on Hetzner: %w", cloudErr)
	}
	if err := errors.Join(cloudErr, c.deleteBranch(ctx)); err != nil {
		return err
	}

	if err := removeAllFn(c.home.dir); err != nil {
		return fmt.Errorf("deleting %s: %w", c.home.dir, err)
	}
	return nil
}

func (c *drillCleanup) deleteBranch(ctx context.Context) error {
	branch := c.home.record.Branch
	if branch == "" {
		return nil
	}
	if branch != gitUtils.PRBranch(c.home.record.Name, "drill") {
		return fmt.Errorf("the record names branch %s, which isn't the drill's: it wasn't deleted", branch)
	}

	// Setting up git writes the known hosts file there.
	if err := os.MkdirAll(constants.TempDirectory, 0o700); err != nil {
		return err
	}
	auth, err := gitAuthMethodFn(ctx)
	if err != nil {
		return fmt.Errorf("deleting branch %s: %w", branch, err)
	}
	if err := deleteRemoteBranchFn(ctx, config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL, branch, auth); err != nil {
		return fmt.Errorf("deleting branch %s: %w", branch, err)
	}
	fmt.Fprintln(os.Stderr, "  Deleted branch "+strings.TrimSpace(branch))
	return nil
}
