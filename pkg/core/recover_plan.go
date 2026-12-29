// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/types"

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

	// For a restore in place: the folder the running database backs up to, the UID of the Cluster to
	// delete, unset when there was none, and whether its App synced automatically.
	OldRevision   int       `yaml:"oldRevision,omitempty"`
	ClusterUID    types.UID `yaml:"clusterUID,omitempty"`
	AutomaticSync bool      `yaml:"automaticSync,omitempty"`

	// App is set for the database of an app ClusterAid doesn't set up itself.
	App *appDatabase `yaml:"app,omitempty"`

	database  backedUpDatabase
	latest    time.Time
	beforeGap bool
	leaveOut  bool
}

// recoveryPlan is what recover will do, as recovery-plan.yaml records it.
type recoveryPlan struct {
	Cluster   string            `yaml:"cluster"`
	Kind      string            `yaml:"kind"`
	Created   time.Time         `yaml:"created"`
	Databases []databaseRestore `yaml:"databases"`

	// Volumes is unset when there was no Velero backup to pick.
	Volumes *volumeRestore `yaml:"volumes,omitempty"`

	// Dumps names the databases a rebuild loads from a dump or a snapshot. A rerun picks one from
	// before Created again.
	Dumps []string `yaml:"dumps,omitempty"`
}

// hasSettings reports whether the plan is saved in kubeaid-config, for a rerun to follow.
func (p recoveryPlan) hasSettings() bool {
	return len(p.Databases) > 0 || p.Volumes != nil || len(p.Dumps) > 0
}

// began is when an unfinished recovery started, or zero without one. Dumps from after it are the new
// cluster's own.
func (p *recoveryPlan) began() time.Time {
	if p == nil {
		return time.Time{}
	}
	return p.Created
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
		if r.latest.IsZero() {
			// A plan read back from kubeaid-config.
			return "its latest point"
		}
		if r.beforeGap {
			return "before the gap, " + shortTime(r.latest) + " UTC"
		}
		return "latest, " + shortTime(r.latest) + " UTC"
	case restoreAtTime:
		return "back to " + exactTime(*r.TargetTime) + " UTC"
	case restoreEmpty:
	}
	if r.leaveOut {
		return "left out"
	}
	return "starts empty: its data is lost"
}

func utcLabel(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05") + " UTC"
}

// defaultRestore is what --yes and "all to the latest" pick: the latest point when there's a backup, else empty.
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
		beforeGap:   inventory.Gap,
		leaveOut:    inventory.LeaveOut,
	}
	if restore.pointInTime() {
		restore.FromRevision = inventory.Revision
	}
	if inventory.App != "" {
		app := inventory.appDatabase
		restore.App = &app
	}
	return restore
}

// parseTargetTime reads a time the operator typed, in UTC, and checks the backups reach it.
func parseTargetTime(typed string, inventory databaseInventory) (time.Time, error) {
	target, err := time.ParseInLocation(targetTimeLayout, strings.TrimSpace(typed), time.UTC)
	if err != nil {
		return time.Time{}, errors.New("write it as YYYY-MM-DD HH:MM:SS, in UTC")
	}
	if !inventory.reaches(target) {
		return time.Time{}, errors.New("the backups reach " + inventory.reachNote(utcLabel))
	}
	return target, nil
}

// listedBackups is how many base backups the picker lists: the newest ones. Older ones are
// reached by typing a time.
const listedBackups = 7

// restorePoint is one line of the picker. A restoreAtTime without a time asks for one.
type restorePoint struct {
	kind restoreKind
	at   time.Time
}

// restorePointOption is one line of the picker, its columns lined up with the others'.
func restorePointOption(name, when, detail string, point restorePoint) huh.Option[restorePoint] {
	if when == "" {
		return huh.NewOption(fmt.Sprintf("%-15s %s", name, detail), point)
	}
	return huh.NewOption(fmt.Sprintf("%-15s %-14s %s", name, when, detail), point)
}

// restorePointOptions lists what the database can be restored to, newest first.
func restorePointOptions(inventory databaseInventory, now time.Time) []huh.Option[restorePoint] {
	empty := restorePointOption("Start empty", "", "its data is lost", restorePoint{kind: restoreEmpty})
	if inventory.LeaveOut {
		empty = restorePointOption("Leave out", "", "don't test this one", restorePoint{kind: restoreEmpty})
	}
	if !inventory.restoresFromBackups() {
		return []huh.Option[restorePoint]{empty}
	}

	latest, name := restorePoint{kind: restoreLatest}, "Latest"
	if inventory.Gap {
		name = "Before the gap"
	}
	if inventory.NewestUnusable {
		// Without a time, CNPG would take the newest base backup.
		latest = restorePoint{kind: restoreAtTime, at: inventory.Latest.Truncate(time.Second)}
	}
	options := []huh.Option[restorePoint]{
		restorePointOption(name, shortTime(inventory.Latest), ago(now.Sub(inventory.Latest)), latest),
	}
	for _, end := range inventory.BaseBackups[:min(listedBackups, len(inventory.BaseBackups))] {
		options = append(options,
			restorePointOption("Backup", shortTime(end), ago(now.Sub(end)), restorePoint{kind: restoreAtTime, at: end}))
	}
	reach := "any second since " + shortTime(inventory.Earliest)
	if inventory.Gap || len(inventory.Holes) > 0 {
		reach = "any second " + inventory.reachNote(shortTime)
	}
	return append(options,
		restorePointOption("Another time…", "", reach, restorePoint{kind: restoreAtTime}),
		empty)
}

func shortTime(t time.Time) string {
	return t.UTC().Format("02 Jan 15:04")
}

// exactTime has the seconds too, unless they're zero.
func exactTime(t time.Time) string {
	if t.UTC().Second() == 0 {
		return shortTime(t)
	}
	return t.UTC().Format("02 Jan 15:04:05")
}

// ago is a rough age, in the largest unit that fits.
func ago(age time.Duration) string {
	unit, count := "minute", int(age.Minutes())
	switch {
	case age >= 24*time.Hour:
		unit, count = "day", int(age.Hours()/24)
	case age >= time.Hour:
		unit, count = "hour", int(age.Hours())
	case count < 1:
		return "just now"
	}
	if count > 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s ago", count, unit)
}

// backupsNote says what the list of restore points leaves out, or "".
func backupsNote(inventory databaseInventory) string {
	count := len(inventory.BaseBackups)
	if note := oldKubeAidNote(); note != "" && count > 0 {
		return note
	}
	folder := strings.TrimSuffix(inventory.backupFolder(inventory.Revision), "/")
	if count == 0 && inventory.Unusable > 0 {
		return fmt.Sprintf("No backup in %s has all the log files it needs.", folder)
	}
	if count == 0 {
		return fmt.Sprintf("There's no finished backup in %s.", folder)
	}
	if inventory.Gap {
		return "Log files are missing after " + shortTime(inventory.Latest) + ": what was written later can't be restored."
	}
	if count > listedBackups {
		return fmt.Sprintf("The %d newest of %d backups. \"Another time…\" reaches the rest.", listedBackups, count)
	}
	return ""
}

// databaseHeading stands above a database's question, so its name isn't lost in the text.
func databaseHeading(database backedUpDatabase, number, total int) string {
	return fmt.Sprintf("Database %d of %d\n\n  %s  %s\n", number, total,
		ui.Heading(fmt.Sprintf("%-10s", strings.ToUpper(database.instance))), database.holds())
}

// holds is what's in the database, in a few words.
func (d backedUpDatabase) holds() string {
	switch d.instance {
	case constants.PostgresInstanceKeycloak:
		return "logins and users"
	case constants.PostgresInstanceNetBird:
		return "VPN devices and access rules"
	}
	return ""
}

// restorePointQuestion is the list a database's restore is picked from.
func restorePointQuestion(inventory databaseInventory, now time.Time, picked *restorePoint) *huh.Select[restorePoint] {
	return restorePointList(inventory, restorePointOptions(inventory, now), picked)
}

func restorePointList(inventory databaseInventory, options []huh.Option[restorePoint], picked *restorePoint) *huh.Select[restorePoint] {
	return huh.NewSelect[restorePoint]().
		Title("Restore it to which point?   (times in UTC)").
		Description(backupsNote(inventory)).
		Options(options...).
		Value(picked)
}

// askDatabaseRestore is the per-database screen. Tests replace it.
var askDatabaseRestore = func(inventory databaseInventory, number, total int) (databaseRestore, error) {
	fmt.Println(databaseHeading(inventory.backedUpDatabase, number, total))

	var picked restorePoint
	question := restorePointQuestion(inventory, time.Now(), &picked)
	if err := ui.NewForm(huh.NewGroup(question)).Run(); err != nil {
		return databaseRestore{}, err
	}
	restore, err := restoreTo(inventory, picked)
	if err != nil {
		return databaseRestore{}, err
	}
	fmt.Println("  ✓ " + restore.describe() + "\n")
	return restore, nil
}

// restoreTo is the restore for what was picked in the list. It asks for the time when that's not in it.
func restoreTo(inventory databaseInventory, picked restorePoint) (databaseRestore, error) {
	restore := newDatabaseRestore(inventory, picked.kind)
	if picked.kind != restoreAtTime {
		return restore, nil
	}
	if picked.at.IsZero() {
		var err error
		if picked.at, err = askTargetTime(inventory); err != nil {
			return databaseRestore{}, err
		}
	}
	restore.TargetTime = &picked.at
	return restore, nil
}

// latestPointLines is the table of each database's latest restore point.
func latestPointLines(inventories []databaseInventory, now time.Time) []string {
	lines := []string{ui.Label(fmt.Sprintf("  %-11s %s", "DATABASE", "LATEST POINT (UTC)"))}
	for _, inventory := range inventories {
		latest := "no backup: starts empty"
		if inventory.LeaveOut {
			latest = "no backup: left out"
		}
		if len(inventory.BaseBackups) > 0 && !kubeAidRestoresToAPoint() {
			latest = "starts empty: this KubeAid can't restore it"
		}
		if inventory.restoresFromBackups() {
			latest = fmt.Sprintf("%-14s %s", shortTime(inventory.Latest), ago(now.Sub(inventory.Latest)))
		}
		lines = append(lines, fmt.Sprintf("  %-11s %s", inventory.instance, latest))
	}
	return lines
}

// latestChoice answers whether every database goes to its latest point. The first option is the zero
// value: huh hides the options above that one.
type latestChoice int

const (
	restoreAllToLatest latestChoice = iota
	chooseForEach
)

// latestQuestion asks for all databases at once. At least one of them has a backup.
func latestQuestion(inventories []databaseInventory, choice *latestChoice) *huh.Select[latestChoice] {
	title, latest, choose := "Restore both to their latest point?", "Yes, both to the latest", "No, choose for each database"
	switch {
	case slices.ContainsFunc(inventories, func(inventory databaseInventory) bool { return !inventory.Restorable() }):
		title, latest = "Restore what has a backup to its latest point?", "Yes, and start the rest empty"
		if inventories[0].LeaveOut {
			latest = "Yes, and leave the rest out"
		}
	case len(inventories) == 1:
		title, latest, choose = "Restore it to its latest point?", "Yes, to the latest", "No, choose a point"
	case len(inventories) > 2:
		title, latest = "Restore all to their latest point?", "Yes, all to the latest"
	}
	return huh.NewSelect[latestChoice]().
		Title(title).
		Options(huh.NewOption(latest, restoreAllToLatest), huh.NewOption(choose, chooseForEach)).
		Value(choice)
}

// askAllToLatest asks for all databases at once, below a list of their latest points. Tests replace it.
var askAllToLatest = func(inventories []databaseInventory) (bool, error) {
	var choice latestChoice
	if err := ui.NewForm(huh.NewGroup(latestQuestion(inventories, &choice))).Run(); err != nil {
		return false, err
	}
	return choice == restoreAllToLatest, nil
}

func askTargetTime(inventory databaseInventory) (time.Time, error) {
	var typed string
	if err := ui.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Restore " + inventory.instance + " to (UTC, YYYY-MM-DD HH:MM:SS)").
			Description("The backups reach " + inventory.reachNote(utcLabel)).
			Placeholder(inventory.Latest.UTC().Format(targetTimeLayout)).
			Value(&typed).
			Validate(func(value string) error {
				_, err := parseTargetTime(value, inventory)
				return err
			}),
	)).Run(); err != nil {
		return time.Time{}, err
	}
	return parseTargetTime(typed, inventory)
}

// askTypedClusterName is the confirm before a recovery starts. Tests replace it.
var askTypedClusterName = func(clusterName string) error {
	input := typedClusterNameInput(clusterName, "Type "+clusterName+" to start")
	if warning := rebuildWarning(); warning != "" {
		input = input.Description(warning)
	}
	return ui.NewForm(huh.NewGroup(input)).Run()
}

// rebuildWarning is what the operator must know before typing the cluster's name.
func rebuildWarning() string {
	if config.UsingHetznerBareMetal() {
		return "This wipes the disks of the bare-metal servers listed above."
	}
	if oldClusterChecked() {
		return ""
	}
	return "The old cluster must be off: both writing to the same buckets would spoil the backups."
}

// typedClusterNameInput accepts only the cluster's name.
func typedClusterNameInput(clusterName, title string) *huh.Input {
	return huh.NewInput().
		Title(title).
		Validate(func(value string) error {
			if strings.TrimSpace(value) != clusterName {
				return errors.New("that isn't " + clusterName)
			}
			return nil
		})
}

// newRecoveryPlan builds the plan from each database's inventory: by asking, or with --yes,
// with the default for each.
func newRecoveryPlan(inventories []databaseInventory, yes bool) (recoveryPlan, error) {
	plan := recoveryPlan{
		Cluster: config.ParsedGeneralConfig.Cluster.Name,
		Kind:    string(recoverKindDisasterRecovery),
		Created: time.Now().UTC().Truncate(time.Second),
	}

	useDefaults := yes
	// With a gap, the latest point misses what was written after it, so each database is asked about.
	// So is each one when none can come back from its backups: on an old KubeAid, starting one empty
	// is picked by hand, not as the shortcut for "the latest".
	if !yes && !anyGap(inventories) && slices.ContainsFunc(inventories, databaseInventory.restoresFromBackups) {
		var err error
		if useDefaults, err = askAllToLatest(inventories); err != nil {
			return recoveryPlan{}, err
		}
	}

	for i, inventory := range inventories {
		if useDefaults {
			plan.Databases = append(plan.Databases, defaultRestore(inventory))
			continue
		}
		restore, err := askDatabaseRestore(inventory, i+1, len(inventories))
		if err != nil {
			return recoveryPlan{}, err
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

	return oldKubeAidRefusal(", or pick \"Start empty\" for every database")
}

// oldKubeAidRefusal says why this cluster's KubeAid can't restore a database from its backups, or "".
// orElse is the other way out, if there is one.
func oldKubeAidRefusal(orElse string) string {
	if kubeAidRestoresToAPoint() {
		return ""
	}
	kubeAidVersion := config.ParsedGeneralConfig.Forks.KubeaidFork.Version
	return fmt.Sprintf("this cluster runs KubeAid %s (forkURLs.kubeaid.version), older than %s, the first "+
		"release whose kubeaid-addons restores a database to a point in time and gives it the owner its app "+
		"logs in with. Nothing was changed. Move the cluster to KubeAid %s or newer in a reviewed pull request "+
		"to kubeaid-config%s, then run recover again",
		kubeAidVersion, constants.OldestDatabaseRecoveryKubeAidVersion, constants.OldestDatabaseRecoveryKubeAidVersion, orElse)
}
