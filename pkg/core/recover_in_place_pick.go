// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/charmbracelet/huh"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// readAppDataFn finds the apps' databases for a restore in place. Tests replace it.
var readAppDataFn = func(ctx context.Context) (foundData, error) {
	auth, err := gitAuthMethodFn(ctx)
	if err != nil {
		return foundData{}, fmt.Errorf("setting up git: %w", err)
	}
	_ = git.CloneRepo(ctx, config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL, auth)
	// Without bootstrap's checks: this KubeAid already runs the cluster.
	cloneKubeAid(ctx, auth)
	return findData(ctx, clusterAppRepos())
}

func clusterAppRepos() appRepos {
	forks := config.ParsedGeneralConfig.Forks
	return appRepos{
		kubeAidURL: forks.KubeaidFork.URL, kubeAidDir: utils.GetKubeAidDir(),
		configURL: forks.KubeaidConfigFork.URL, configDir: utils.GetKubeAidConfigDir(),
		clusterDir: utils.GetClusterDir(),
	}
}

// inPlaceChoice is a database that can be restored on the running cluster.
type inPlaceChoice struct {
	inventory databaseInventory
	running   bool
	// earlier is the restore an unfinished run has planned for it, if any.
	earlier *databaseRestore
}

// inPlaceChoices reads the backups of every Postgres recover can restore. notListed are the
// databases it can't.
func inPlaceChoices(
	ctx context.Context, clusterClient client.Client, unfinished *recoveryPlan,
) (choices []inPlaceChoice, notListed []unrestoredDatabase, err error) {
	var databases []foundDatabase
	for _, database := range backedUpDatabases() {
		databases = append(databases, foundDatabase{database, databaseBackupValues(database.namespace, database.instance).Revision})
	}

	var data foundData
	progress.While(os.Stderr, readingClusterFolder, func() { data, err = readAppDataFn(ctx) })
	if err != nil {
		// ClusterAid's own databases don't need the apps' charts.
		slog.WarnContext(ctx, "Couldn't look for the apps' databases", logger.Error(err))
		fmt.Println(ui.Hang("  ", ui.Warning("Couldn't look for the apps' databases: "+err.Error()), ui.BoxContentWidth()) + "\n")
	}
	databases = append(databases, data.databases...)
	notListed = data.unrestored
	for _, dump := range data.dumps {
		notListed = append(notListed, dump.planned(""))
	}
	if unfinished != nil {
		databases = withUnfinished(databases, *unfinished)
	}

	for _, database := range databases {
		earlier := earlierRestore(unfinished, database.backedUpDatabase)
		cluster, err := getDatabaseCluster(ctx, clusterClient, database.backedUpDatabase)
		if err != nil {
			return nil, nil, err
		}
		inventory, err := readInventoryAsking(ctx, database.backedUpDatabase, database.revision, database.App != "")
		if isAborted(err) {
			return nil, nil, err
		}
		if err != nil && (database.App == "" || earlier != nil || errors.Is(err, errBucketUnreachable)) {
			return nil, nil, fmt.Errorf("reading %s's backups: %w", database.instance, err)
		}
		if err != nil {
			notListed = append(notListed, unreadableDatabase(database))
			continue
		}
		if earlier == nil && !inventory.Restorable() {
			notListed = append(notListed, unrestoredDatabase{name: database.instance, engine: enginePostgres})
			continue
		}
		choices = append(choices, inPlaceChoice{inventory: inventory, running: cluster != nil, earlier: earlier})
	}
	return choices, notListed, nil
}

// withUnfinished has each database of an unfinished plan read the folder its restore reads: git
// already has the new one.
func withUnfinished(databases []foundDatabase, unfinished recoveryPlan) []foundDatabase {
	for _, restore := range unfinished.Databases {
		planned := foundDatabase{restore.database, restore.OldRevision}
		index := slices.IndexFunc(databases, func(database foundDatabase) bool { return database.instance == restore.Instance })
		if index < 0 {
			databases = append(databases, planned)
			continue
		}
		databases[index] = planned
	}
	return databases
}

// pickDatabases asks which databases to restore. The ones an unfinished run already works on stay
// in, because it may have deleted them.
func pickDatabases(choices []inPlaceChoice, notListed []unrestoredDatabase) ([]inPlaceChoice, error) {
	var offered []inPlaceChoice
	for _, choice := range choices {
		if choice.earlier == nil {
			offered = append(offered, choice)
		}
	}
	if len(choices) == 0 {
		return nil, noDatabaseError(notListed)
	}
	var picked []string
	if len(offered) > 0 {
		var err error
		if picked, err = askWhichDatabases(offered, notListed); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(slices.Clone(choices), func(choice inPlaceChoice) bool {
		return choice.earlier == nil && !slices.Contains(picked, choice.inventory.instance)
	}), nil
}

func noDatabaseError(notListed []unrestoredDatabase) error {
	if names := notListedNames(notListed); names != "" {
		return errors.New("this cluster has no Postgres that recover can restore in place. It found " + names)
	}
	return errors.New("found no Postgres with backups on this cluster")
}

// askForBucketKeys asks for the keys an unfinished restore needs, which are never saved.
func askForBucketKeys(ctx context.Context, unfinished recoveryPlan) error {
	for _, restore := range unfinished.Databases {
		if restore.App == nil {
			continue
		}
		// Without keys the restore still goes on: only choosing another point needs them.
		if _, err := readInventoryAsking(ctx, restore.database, restore.OldRevision, true); isAborted(err) {
			return err
		}
	}
	return nil
}

// askWhichDatabases returns the names of the databases to restore. Tests replace it.
var askWhichDatabases = func(offered []inPlaceChoice, notListed []unrestoredDatabase) ([]string, error) {
	var picked []string
	err := ui.NewForm(whichDatabasesGroup(offered, notListed, &picked)).Run()
	return picked, err
}

func whichDatabasesGroup(offered []inPlaceChoice, notListed []unrestoredDatabase, picked *[]string) *huh.Group {
	fields := []huh.Field{whichDatabasesQuestion(offered, picked)}
	if names := notListedNames(notListed); names != "" {
		fields = append(fields, huh.NewNote().Description(ui.Hang("Not in this list: ", names, inPlaceBoxWidth)))
	}
	return huh.NewGroup(fields...)
}

// listedDatabases is how many databases the list shows before it scrolls.
const listedDatabases = 12

func whichDatabasesQuestion(offered []inPlaceChoice, picked *[]string) *huh.MultiSelect[string] {
	width := 0
	for _, choice := range offered {
		width = max(width, len(choice.inventory.instance))
	}
	var options []huh.Option[string]
	for _, choice := range offered {
		name := choice.inventory.instance
		options = append(options, huh.NewOption(fmt.Sprintf("%-*s  %s", width, name, choice.describe()), name))
	}
	question := huh.NewMultiSelect[string]().
		Title("Which databases do you want to restore?").
		Filterable(false).
		Options(options...).
		Value(picked)
	if len(options) > listedDatabases {
		// The title counts too.
		question.Height(listedDatabases + 1)
	}
	return question
}

func (c inPlaceChoice) describe() string {
	text := "backups up to " + shortTime(c.inventory.Latest) + " UTC"
	if !c.running {
		text += ", isn't running"
	}
	return text
}

// notListedNames are the databases that can't be picked, each with why.
func notListedNames(databases []unrestoredDatabase) string {
	var names []string
	for _, database := range databases {
		why := "no backup"
		switch {
		case database.unreadable:
			why = "its backups can't be read"
		case database.backedUp:
			why = "planned"
		}
		names = append(names, fmt.Sprintf("%s (%s%s)", database.name, database.label(), why))
	}
	return strings.Join(names, ", ")
}
