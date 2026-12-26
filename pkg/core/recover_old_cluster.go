// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Obmondo/clusteraid/pkg/cloud/hetzner"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// runningClusterServersFn names the cluster's servers that run on Hetzner. Tests replace it.
var runningClusterServersFn = func(ctx context.Context, cluster string) ([]string, error) {
	provider, ok := globals.CloudProvider.(*hetzner.Hetzner)
	if !ok {
		return nil, errors.New("the cloud provider isn't Hetzner")
	}
	return provider.RunningClusterServers(ctx, cluster)
}

// listedServers is how many servers a refusal names.
const listedServers = 5

// oldServersRefusal says why the rebuild can't start while servers of the old cluster run, or "".
// It checks only on Hetzner.
func oldServersRefusal(ctx context.Context) string {
	if globals.CloudProviderName != constants.CloudProviderHetzner {
		return ""
	}
	cluster := config.ParsedGeneralConfig.Cluster.Name
	running, err := runningClusterServersFn(ctx, cluster)
	if err != nil {
		return "Couldn't check on Hetzner that the old cluster is off: " + err.Error() + ". Nothing was changed."
	}
	if len(running) == 0 {
		return ""
	}

	names := running
	if len(names) > listedServers {
		names = append(names[:listedServers:listedServers], fmt.Sprintf("and %d more", len(running)-listedServers))
	}
	return fmt.Sprintf("%s still has %s running on Hetzner: %s. The old and the new cluster would write to the same "+
		"buckets and spoil the backups. Nothing was changed. If the old cluster is gone for good, power them off in the "+
		"Hetzner console, then run recover again. If an earlier recovery made them, delete them there instead. To restore "+
		"databases on the running cluster, use --%s %s.",
		cluster, pluralize(len(running), "server"), strings.Join(names, ", "), constants.FlagNameKind, recoverKindRestoreInPlace)
}

// unfinishedRebuild returns the plan of a rebuild that stopped after its recovery settings were
// merged, or nil. The databases' backup folders are raised by then, so only that plan still says
// where the backups are. It refuses the plan once the rebuilt databases have backups of their own:
// following it again would lose what was written since.
func unfinishedRebuild(ctx context.Context) (*recoveryPlan, string) {
	if len(backedUpDatabases()) == 0 {
		return nil, ""
	}
	plan, err := readUnfinishedPlanFn(ctx, recoverKindDisasterRecovery)
	if err != nil {
		return nil, "Couldn't check kubeaid-config for an unfinished recovery: " + err.Error() + ". Nothing was changed."
	}
	if plan == nil {
		return nil, ""
	}

	for _, restore := range plan.Databases {
		inventory, err := readDatabaseInventoryFn(ctx, restore.database, restore.NewRevision)
		if err != nil {
			return nil, "Couldn't read the database backups: " + err.Error() + ". Nothing was changed."
		}
		if inventory.Restorable() {
			return nil, fmt.Sprintf("The recovery planned on %s UTC already brought %s back, and it has new backups since. "+
				"Nothing was changed. Finish that recovery first: merge its last pull request, or remove %s and the "+
				"global.postgresql.recover settings from kubeaid-config in one of your own. Then run recover again.",
				shortTime(plan.Created), restore.Instance, recoveryPlanFile)
		}
	}
	return plan, ""
}
