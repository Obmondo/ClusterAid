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
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// recoveryReport is the last screen of a recovery: what came back, what didn't, and what to do now.
type recoveryReport struct {
	title string
	// complete is false when something is still to be brought back.
	complete bool

	rows        []scopeRow
	notRestored []scopeRow
	steps       []ui.Step
}

func (r recoveryReport) render(width int) string {
	lines := renderRows(slices.Concat(r.rows, r.notRestored), "", width)
	if len(r.notRestored) > 0 {
		lines = slices.Insert(lines, len(r.rows), "", ui.Label("Not restored"))
	}

	box := ui.RenderDoneBox(r.title, lines...)
	if !r.complete {
		title := lipgloss.NewStyle().Bold(true).Foreground(ui.ErrorColour).Render("✗ " + r.title)
		box = ui.RenderBox(title, ui.ErrorColour, lines...)
	}
	return "\n" + box + "\n\n" + ui.RenderSteps(r.steps)
}

// showReport prints a report and saves a copy next to the run's log. build gets the Keycloak admin
// password for the screen, and "" for the copy, which says how to read it instead.
func showReport(ctx context.Context, keycloakAdminPassword string, build func(keycloakAdminPassword string) recoveryReport) {
	fmt.Print(build(keycloakAdminPassword).render(ui.BoxContentWidth()))

	if globals.LogFilePath == "" {
		return
	}
	file := strings.TrimSuffix(globals.LogFilePath, ".log") + "-recovery-report.txt"
	if err := os.WriteFile(file, []byte(plainReport(build(""))), 0o600); err != nil {
		slog.WarnContext(ctx, "Couldn't save the recovery report", logger.Error(err))
		return
	}
	fmt.Println(ui.Label("This report is saved in "+file) + "\n")
}

// plainReport is a report without colours, for a file.
func plainReport(report recoveryReport) string {
	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.Ascii)
	defer lipgloss.SetColorProfile(profile)
	return report.render(ui.BoxContentWidth())
}

// reportDuration leaves out the seconds of anything longer than a minute.
func reportDuration(took time.Duration) string {
	if took < time.Minute {
		return progress.FormatDuration(took)
	}
	return strings.TrimSuffix(progress.FormatDuration(took.Truncate(time.Minute)), " 0s")
}

// tookTitle is done, with how long the recovery took. A run that carried on knows only its own time.
func tookTitle(done, in string, took time.Duration, carriesOn bool) string {
	if carriesOn {
		return done + ". Carrying on took " + reportDuration(took)
	}
	return done + in + reportDuration(took)
}

func clusterCommand(command string) string {
	return clusterdir.Command(command, globals.ConfigsDirectory, config.ParsedGeneralConfig.Cluster.Name)
}

// rebuildReport is for a rebuilt cluster.
func rebuildReport(
	scope recoveryScope, run *databaseRestores, took time.Duration, keycloakAdminPassword string,
) recoveryReport {
	report := recoveryReport{
		title:    tookTitle(clusterName()+" is back", ", in ", took, run.carriesOn),
		complete: len(run.left) == 0 && len(scope.secrets.closed) == 0 && !scope.dumpsLeft(),
		rows:     []scopeRow{{"Servers", scope.serversText()}, scope.secrets.reportRow()},
	}
	if !report.complete {
		report.title = clusterName() + " is rebuilt, but not everything is back"
	}

	for _, restore := range run.plan.Databases {
		if run.startedEmpty(restore) {
			report.notRestored = append(report.notRestored, scopeRow{restore.Instance, startedEmptyText})
			continue
		}
		report.rows = append(report.rows, run.reportRow(restore, ""))
	}
	for i := range scope.dumps {
		report.rows = append(report.rows, scope.dumpRow(&scope.dumps[i]))
	}
	for _, database := range scope.unrestored {
		report.notRestored = append(report.notRestored, scopeRow{database.name, database.reportText(scope.volumes)})
	}
	report.addDisks(scope, run.plan)

	if len(run.left) > 0 {
		report.steps = append(run.restoreLeftSteps(), scope.leftDumpSteps()...)
		report.steps = append(report.steps, ui.Step{
			Text:     "Finish the setup. Until then, the cluster's API can be reached from the internet:",
			Commands: []string{clusterCommand("cluster bootstrap")},
		})
		report.steps = append(report.steps, scope.secrets.sealAgainStep()...)
		report.steps = append(report.steps, diskSteps(scope)...)
		return report
	}
	report.steps = append(scope.leftDumpSteps(), scope.secrets.sealAgainStep()...)
	report.steps = append(report.steps, run.useClusterSteps(keycloakAdminPassword)...)
	report.steps = append(report.steps, diskSteps(scope)...)
	report.steps = append(report.steps, checkNewBackupsStep())
	return report
}

// inPlaceReport is for databases restored on a running cluster. backupProblems says why a restored
// database's first new backup didn't start.
func inPlaceReport(run *databaseRestores, backupProblems map[string]error, took time.Duration) recoveryReport {
	report := recoveryReport{title: tookTitle("Restored", " in ", took, run.carriesOn), complete: len(run.left) == 0}
	if !report.complete {
		report.title = "Not every database is back"
	}

	for _, restore := range run.plan.Databases {
		if run.startedEmpty(restore) {
			report.rows = append(report.rows, scopeRow{restore.Instance, startedEmptyText})
			continue
		}
		// The database went on writing after its backups were read.
		report.rows = append(report.rows, run.reportRow(restore, " or later"))
	}
	report.rows = append(report.rows, scopeRow{"Others", "left as they were"})

	report.steps = run.restoreLeftSteps()
	restored := run.restored()
	for _, restore := range restored.Databases {
		if err := backupProblems[restore.Instance]; err != nil {
			report.steps = append(report.steps, ui.Step{
				Text:  "Take a new backup of " + restore.Instance + " yourself, since its first one didn't start.",
				Notes: []string{err.Error()},
			})
		}
	}
	if len(restored.Databases) == 0 {
		return report
	}
	report.steps = append(report.steps, checkDataSteps(restored)...)
	report.steps = append(report.steps, ui.Step{
		Text: "If ArgoCD shows " + strings.Join(planApps(restored), " or ") + " as OutOfSync, sync it.",
	})
	report.steps = append(report.steps, checkNewBackupsStep())
	return report
}

const startedEmptyText = "started empty: its data is lost"

func (r *databaseRestores) leftIndex(instance string) int {
	return slices.IndexFunc(r.left, func(left databaseRestore) bool { return left.Instance == instance })
}

func (r *databaseRestores) startedEmpty(restore databaseRestore) bool {
	return !restore.pointInTime() && r.leftIndex(restore.Instance) < 0
}

// reportRow says whether a database that restores a backup is back. later goes after its latest point.
func (r *databaseRestores) reportRow(restore databaseRestore, later string) scopeRow {
	if left := r.leftIndex(restore.Instance); left >= 0 {
		return scopeRow{restore.Instance, ui.Warning("✗ not restored: " + r.leftWhy[left])}
	}
	if restore.Restore == restoreAtTime {
		return scopeRow{restore.Instance, "✓ back to " + exactTime(*restore.TargetTime) + " UTC"}
	}
	if restore.latest.IsZero() {
		// A plan read back from kubeaid-config.
		return scopeRow{restore.Instance, "✓ back to its latest point"}
	}
	text := "✓ back to " + shortTime(restore.latest) + " UTC"
	if restore.beforeGap {
		return scopeRow{restore.Instance, text + ", where the gap starts"}
	}
	return scopeRow{restore.Instance, text + later}
}

func (c secretsCheck) reportRow() scopeRow {
	if c.total == 0 {
		return scopeRow{"Secrets", "kubeaid-config has none"}
	}
	text := fmt.Sprintf("%d of %d open", c.total-len(c.closed), c.total)
	if len(c.closed) == 0 {
		return scopeRow{"Secrets", "✓ " + text}
	}
	return scopeRow{"Secrets", ui.Warning("✗ " + text + ", not " + c.closedNames())}
}

func (c secretsCheck) sealAgainStep() []ui.Step {
	if len(c.closed) == 0 {
		return nil
	}
	return []ui.Step{{Text: "Seal " + c.closedNames() + " again. What needs it doesn't work until then."}}
}

// onVeleroDisk reports whether Velero backs up the database's disk. KubeAid has it skip the disks of
// Postgres and MongoDB.
func (d unrestoredDatabase) onVeleroDisk() bool { return d.engine == engineMariaDB }

func (d unrestoredDatabase) reportText(volumes bool) string {
	if volumes && d.onVeleroDisk() && !d.backedUp {
		return d.label() + "only what the Velero backup holds"
	}
	if d.backups != "" {
		return d.restoreText() + ". Its backups are in " + d.backups
	}
	return d.restoreText()
}

// backSummary says what came of each database, when not every one is restored from its backups:
// "keycloak is restored, crm started empty and wiki isn't restored". It's "" when they all are.
func (r *databaseRestores) backSummary() string {
	var restored, empty []string
	for _, restore := range r.plan.Databases {
		switch {
		case r.leftIndex(restore.Instance) >= 0:
		case restore.pointInTime():
			restored = append(restored, restore.Instance)
		default:
			empty = append(empty, restore.Instance)
		}
	}
	if len(empty) == 0 && len(r.left) == 0 {
		return ""
	}
	var parts []string
	if len(restored) > 0 {
		parts = append(parts, joinNames(restored)+" "+isOrAre(restored)+" restored")
	}
	if len(empty) > 0 {
		parts = append(parts, joinNames(empty)+" started empty")
	}
	if left := r.leftNames(); len(left) > 0 {
		parts = append(parts, joinNames(left)+" "+isOrAre(left)+"n't restored")
	}
	return joinNames(parts)
}

func (r *databaseRestores) leftNames() []string {
	return instances(r.left)
}

func instances(restores []databaseRestore) []string {
	var names []string
	for _, restore := range restores {
		names = append(names, restore.Instance)
	}
	return names
}

func isOrAre(names []string) string {
	if len(names) == 1 {
		return "is"
	}
	return "are"
}

// restoreLeftSteps is how to bring back the databases that were left.
func (r *databaseRestores) restoreLeftSteps() []ui.Step {
	if len(r.left) == 0 {
		return nil
	}
	var names, commands []string
	for _, restore := range r.left {
		names = append(names, restore.Instance)
		commands = append(commands, databaseLogsCommand(restore.database))
	}
	return []ui.Step{{
		Text:     "Find out what stopped " + joinNames(names) + ", fix it, then restore again:",
		Commands: append(commands, clusterCommand("cluster recover --"+constants.FlagNameKind+" "+string(recoverKindRestoreInPlace))),
		Notes:    []string{"The backups are untouched."},
	}}
}

// useClusterSteps is how to get back into a rebuilt cluster.
func (r *databaseRestores) useClusterSteps(keycloakAdminPassword string) []ui.Step {
	cluster := config.ParsedGeneralConfig.Cluster
	if !config.VPNClusterEnabled() || cluster.NetBird == nil || cluster.NetBird.DNS == "" {
		return []ui.Step{
			{Text: "Use the new cluster with kubectl:", Commands: []string{"export KUBECONFIG=" + absolutePath(generalKubeconfigPath())}},
			{Text: "See how it's doing:", Commands: []string{clusterCommand("cluster status")}},
		}
	}

	// Without its database, a Keycloak on this cluster has no users to sign in with.
	keycloak := r.indexOf(constants.PostgresInstanceKeycloak)
	usersAreBack := keycloak >= 0 && r.plan.Databases[keycloak].pointInTime()
	if config.ManagedKeycloakEnabled() && !usersAreBack {
		return vpnClusterSteps(keycloakAdminPassword)
	}
	signIn := ui.Step{Text: "Sign in to https://" + cluster.NetBird.DNS + "/ with your usual user."}
	if usersAreBack {
		signIn.Notes = []string{"What you changed after Keycloak's restore point is gone, such as a new password."}
	}
	return []ui.Step{signIn, joinNetBirdStep(cluster.NetBird.DNS)}
}

// checkDataSteps is what to look at once databases are restored on a running cluster.
func checkDataSteps(restored recoveryPlan) []ui.Step {
	var steps []ui.Step
	for _, restore := range restored.Databases {
		switch {
		case !restore.pointInTime():
		case restore.Instance == constants.PostgresInstanceKeycloak:
			steps = append(steps, ui.Step{Text: "Sign in to Keycloak and check that your users are there."})
		case restore.Instance == constants.PostgresInstanceNetBird:
			steps = append(steps, ui.Step{Text: "Sign in to NetBird and check that your devices are there."})
		default:
			steps = append(steps, ui.Step{Text: "Open " + restore.Instance + " and check that its data is there."})
		}
	}
	return steps
}

func checkNewBackupsStep() ui.Step {
	return ui.Step{Text: "Tomorrow, check that the new backups ran:", Commands: []string{clusterCommand("backup status")}}
}

// restoreProblem is why a database didn't come back.
type restoreProblem struct {
	database backedUpDatabase
	why      error
}

func (p restoreProblem) Unwrap() error { return p.why }

func (p restoreProblem) Error() string {
	text := fmt.Sprintf("the database %s/%s didn't come back: %s", p.database.namespace, p.database.clusterName(), p.why)
	var fromLogs reasonFromLogs
	if errors.As(p.why, &fromLogs) {
		return text
	}
	return text + ". Its pods' logs say why: " + databaseLogsCommand(p.database)
}

// shortWhy is a problem without what a report says elsewhere.
func shortWhy(problem error) string {
	var restore restoreProblem
	if errors.As(problem, &restore) {
		return restore.why.Error()
	}
	return problem.Error()
}

func databaseLogsCommand(database backedUpDatabase) string {
	return fmt.Sprintf("kubectl logs -n %s -l %s=%s --all-containers", database.namespace, cnpgClusterLabel, database.clusterName())
}
