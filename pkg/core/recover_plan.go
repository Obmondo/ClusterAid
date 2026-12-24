// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// restoreKind is what a database comes back as.
type restoreKind string

const (
	// restoreLatest replays the WAL to its end, with no target time.
	restoreLatest restoreKind = "point-in-time-latest"
	restoreAtTime restoreKind = "point-in-time"
	restoreEmpty  restoreKind = "empty"
)

// recoveryPlanFile is the plan's name in the cluster's folder in kubeaid-config. Commit 1 adds
// it, so the pull request shows what will be restored; commit 2 removes it.
const recoveryPlanFile = "recovery-plan.yaml"

// targetTimeLayout is how the picker asks for a time, always in UTC.
const targetTimeLayout = "2006-01-02 15:04:05"

// databaseRestore is the restore picked for one database.
type databaseRestore struct {
	Instance string      `yaml:"instance"`
	Restore  restoreKind `yaml:"restore"`
	// TargetTime is set only for restoreAtTime.
	TargetTime *time.Time `yaml:"targetTime,omitempty"`
	// FromRevision is the folder the restore reads, unset when the database starts empty.
	FromRevision int `yaml:"fromRevision,omitempty"`
	// NewRevision is the empty folder the database backs up to afterwards: a new database
	// refuses to archive into a folder that holds backups.
	NewRevision int `yaml:"newRevision"`

	database backedUpDatabase
	latest   time.Time
}

// recoveryPlan is what recover will do, as recovery-plan.yaml records it.
type recoveryPlan struct {
	Cluster   string            `yaml:"cluster"`
	Kind      string            `yaml:"kind"`
	Created   time.Time         `yaml:"created"`
	Databases []databaseRestore `yaml:"databases"`
}

func (p recoveryPlan) render() ([]byte, error) {
	return yaml.Marshal(p)
}

// pointInTime reports whether the database is restored from its backups.
func (r databaseRestore) pointInTime() bool {
	return r.Restore == restoreLatest || r.Restore == restoreAtTime
}

// describe is the restore in the plan box's words.
func (r databaseRestore) describe() string {
	switch r.Restore {
	case restoreLatest:
		return "point in time, latest (WAL to " + utcLabel(r.latest) + ")"
	case restoreAtTime:
		return "point in time, as of " + utcLabel(*r.TargetTime)
	case restoreEmpty:
	}
	return "starts empty: its data is lost"
}

func utcLabel(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05") + " UTC"
}

// defaultRestore is what --yes picks: the latest point when there's a backup, else empty.
func defaultRestore(inventory databaseInventory) databaseRestore {
	restore := newDatabaseRestore(inventory, restoreEmpty)
	if inventory.Restorable() {
		restore = newDatabaseRestore(inventory, restoreLatest)
	}
	return restore
}

func newDatabaseRestore(inventory databaseInventory, kind restoreKind) databaseRestore {
	restore := databaseRestore{
		Instance:    inventory.instance,
		Restore:     kind,
		NewRevision: inventory.Revision + 1,
		database:    inventory.backedUpDatabase,
		latest:      inventory.Latest,
	}
	if restore.pointInTime() {
		restore.FromRevision = inventory.Revision
	}
	return restore
}

// parseTargetTime reads a time the operator typed, in UTC, and checks the backups reach it.
func parseTargetTime(typed string, inventory databaseInventory) (time.Time, error) {
	target, err := time.ParseInLocation(targetTimeLayout, strings.TrimSpace(typed), time.UTC)
	if err != nil {
		return time.Time{}, errors.New("write it as YYYY-MM-DD HH:MM:SS, in UTC")
	}
	if target.Before(inventory.Earliest) || target.After(inventory.Latest) {
		return time.Time{}, fmt.Errorf("the backups reach from %s to %s",
			utcLabel(inventory.Earliest), utcLabel(inventory.Latest))
	}
	return target, nil
}

// windowLabel says what the backups bucket holds for the database.
func windowLabel(inventory databaseInventory) string {
	if !inventory.Restorable() {
		return fmt.Sprintf("no finished base backup in cnpg/%s/revision-%d", inventory.instance, inventory.Revision)
	}
	return fmt.Sprintf("%d base backups, restorable from %s to %s",
		inventory.BaseBackups, utcLabel(inventory.Earliest), utcLabel(inventory.Latest))
}

// askDatabaseRestore is the per-database screen. Tests replace it.
var askDatabaseRestore = func(inventory databaseInventory) (databaseRestore, error) {
	kind := restoreEmpty
	options := []huh.Option[restoreKind]{
		huh.NewOption("Start empty (its data is lost)", restoreEmpty),
	}
	if inventory.Restorable() {
		kind = restoreLatest
		options = []huh.Option[restoreKind]{
			huh.NewOption("Point in time, latest", restoreLatest),
			huh.NewOption("Point in time, pick a time…", restoreAtTime),
			huh.NewOption("Start empty (its data is lost)", restoreEmpty),
		}
	}

	if err := ui.NewForm(huh.NewGroup(
		huh.NewSelect[restoreKind]().
			Title("Restore the " + inventory.instance + " database").
			Description(windowLabel(inventory)).
			Options(options...).
			Value(&kind),
	)).Run(); err != nil {
		return databaseRestore{}, err
	}

	restore := newDatabaseRestore(inventory, kind)
	if kind != restoreAtTime {
		return restore, nil
	}

	typed := utcLabel(inventory.Latest)[:len(targetTimeLayout)]
	if err := ui.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Restore " + inventory.instance + " as of (UTC, YYYY-MM-DD HH:MM:SS)").
			Description(windowLabel(inventory)).
			Value(&typed).
			Validate(func(value string) error {
				_, err := parseTargetTime(value, inventory)
				return err
			}),
	)).Run(); err != nil {
		return databaseRestore{}, err
	}
	target, err := parseTargetTime(typed, inventory)
	if err != nil {
		return databaseRestore{}, err
	}
	restore.TargetTime = &target
	return restore, nil
}

// planBoxLines is the plan, as the box before the confirm shows it.
func planBoxLines(plan recoveryPlan) []string {
	lines := []string{
		ui.Field("Kind", 10, "disaster recovery: a new cluster, from the backups"),
	}
	for _, restore := range plan.Databases {
		lines = append(lines, ui.Field(restore.Instance, 10,
			fmt.Sprintf("%s · new backups: revision %d", restore.describe(), restore.NewRevision)))
	}
	lines = append(lines,
		ui.Field("Merges", 10, "2: recovery settings now, then back to normal once the apps are up"),
		ui.Field("Plan file", 10, "k8s/"+config.ParsedGeneralConfig.Forks.KubeaidConfigFork.Directory+"/"+recoveryPlanFile),
	)
	return lines
}

// askTypedClusterName is the confirm before a recovery starts. Tests replace it.
var askTypedClusterName = func(clusterName string) error {
	var typed string
	return ui.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Type the cluster's name, " + clusterName + ", to start the recovery").
			Description("It builds a new cluster from the backups. The old one must be gone: both writing to the same buckets would spoil the backups.").
			Value(&typed).
			Validate(func(value string) error {
				if strings.TrimSpace(value) != clusterName {
					return errors.New("that isn't " + clusterName)
				}
				return nil
			}),
	)).Run()
}

// newRecoveryPlan builds the plan from each database's inventory: by asking, or with --yes,
// with the default for each.
func newRecoveryPlan(inventories []databaseInventory, yes bool) (recoveryPlan, error) {
	plan := recoveryPlan{
		Cluster: config.ParsedGeneralConfig.Cluster.Name,
		Kind:    "disaster-recovery",
		Created: time.Now().UTC().Truncate(time.Second),
	}
	for _, inventory := range inventories {
		restore := defaultRestore(inventory)
		if !yes {
			var err error
			restore, err = askDatabaseRestore(inventory)
			if err != nil {
				return recoveryPlan{}, err
			}
		}
		plan.Databases = append(plan.Databases, restore)
	}
	return plan, nil
}

// databaseRecoveryRefusal says why this cluster's KubeAid can't restore its databases, or "".
func databaseRecoveryRefusal(plan recoveryPlan) string {
	restores := false
	for _, restore := range plan.Databases {
		restores = restores || restore.pointInTime()
	}
	if !restores {
		return ""
	}

	kubeAidVersion := config.ParsedGeneralConfig.Forks.KubeaidFork.Version
	older, known := kubeAidVersionOlderThan(kubeAidVersion, constants.OldestDatabaseRecoveryKubeAidVersion)
	if !known || !older {
		return ""
	}
	return fmt.Sprintf("this cluster runs KubeAid %s (forkURLs.kubeaid.version), older than %s, the first "+
		"release whose kubeaid-addons restores a database to a point in time and gives it the owner its app "+
		"logs in with. Nothing was changed. Move the cluster to KubeAid %s or newer in a reviewed pull request "+
		"to kubeaid-config, or pick \"Start empty\" for every database, then run recover again",
		kubeAidVersion, constants.OldestDatabaseRecoveryKubeAidVersion, constants.OldestDatabaseRecoveryKubeAidVersion)
}
