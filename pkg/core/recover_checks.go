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

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// secretsCheck is whether the backed-up keys open the cluster's SealedSecrets.
type secretsCheck struct {
	total  int
	closed []string
	// keysTaken is when the newest key backup was written, or zero when unknown.
	keysTaken time.Time
}

func checkSecrets(folder clusterFolder, keyBackups []kubernetes.SealedSecretsKeyBackup) (secretsCheck, error) {
	closed, err := kubernetes.SealedSecretsThatDontOpen(folder.sealedSecrets, keyBackups)
	return secretsCheck{total: len(folder.sealedSecrets), closed: closed, keysTaken: newestKeyBackup(keyBackups)}, err
}

func newestKeyBackup(keyBackups []kubernetes.SealedSecretsKeyBackup) time.Time {
	var newest time.Time
	for _, backup := range keyBackups {
		newest = laterOf(newest, backup.Taken)
	}
	return newest
}

// listedSecrets is how many SealedSecrets a check names.
const listedSecrets = 5

func (c secretsCheck) closedNames() string {
	names := c.closed
	if len(names) > listedSecrets {
		names = append(names[:listedSecrets:listedSecrets], fmt.Sprintf("and %d more", len(c.closed)-listedSecrets))
	}
	return strings.Join(names, ", ")
}

func (c secretsCheck) row() scopeRow {
	if c.total == 0 {
		return scopeRow{"✓ Secrets", "kubeaid-config has none to open"}
	}
	text := fmt.Sprintf("%d of %d open with the backed-up keys", c.total-len(c.closed), c.total)
	if len(c.closed) == 0 {
		return scopeRow{"✓ Secrets", text}
	}

	text += ". Can't open: " + c.closedNames() + "."
	if !c.keysTaken.IsZero() {
		text += " They were probably sealed after the last key backup, " + shortTime(c.keysTaken) + " UTC."
	}
	return scopeRow{"✗ Secrets", ui.Warning(text)}
}

// checkRow says whether a database can be restored, and to which times.
func (d databaseInventory) checkRow() scopeRow {
	switch {
	case len(d.BaseBackups) > 0 && !kubeAidRestoresToAPoint():
		return scopeRow{"✗ " + d.instance, ui.Warning("has backups, but this KubeAid can't restore them")}
	case !d.Restorable() && d.Unusable > 0:
		return scopeRow{"✗ " + d.instance, ui.Warning("no backup has all the log files it needs")}
	case !d.Restorable():
		return scopeRow{"✗ " + d.instance, ui.Warning("no finished backup")}
	case d.Gap:
		return scopeRow{"✗ " + d.instance, ui.Warning("log files are missing after " + shortTime(d.Latest) +
			" UTC: what was written later can't be restored")}
	case len(d.Holes) > 0:
		return scopeRow{"✓ " + d.instance, d.reachNote(shortTime) + " UTC"}
	}
	return scopeRow{"✓ " + d.instance, "no gaps, " + d.reachNote(shortTime) + " UTC"}
}

// printBackupChecks shows what the backups can bring back. A nil secrets check is left out.
func printBackupChecks(secrets *secretsCheck, inventories []databaseInventory) {
	fmt.Println(ui.Heading("Checked the backups of " + config.ParsedGeneralConfig.Cluster.Name))
	fmt.Println(strings.Join(backupCheckLines(secrets, inventories, ui.BoxContentWidth()), "\n") + "\n")
}

func backupCheckLines(secrets *secretsCheck, inventories []databaseInventory, width int) []string {
	var rows []scopeRow
	if secrets != nil {
		rows = append(rows, secrets.row())
	}
	for _, inventory := range inventories {
		rows = append(rows, inventory.checkRow())
	}
	return renderRows(rows, "  ", width)
}

// checksRefusal says why a run with nobody to ask stops at what the checks found, or "".
func checksRefusal(secrets secretsCheck, inventories []databaseInventory) string {
	var problems []string
	if len(secrets.closed) > 0 {
		problems = append(problems, fmt.Sprintf("%s in kubeaid-config can't be opened with the backed-up keys",
			pluralize(len(secrets.closed), kindSealedSecret)))
	}
	for _, inventory := range inventories {
		if inventory.Gap {
			problems = append(problems, inventory.instance+"'s backups miss log files")
		}
	}
	if len(problems) == 0 {
		return ""
	}
	return "With --yes there's nobody to ask, and the backups don't hold everything: " + strings.Join(problems, "; ") +
		". Nothing was changed. Run recover without --yes to choose what to do."
}

// askGoOnWithoutSecrets asks whether to rebuild although some SealedSecrets stay closed. Tests replace it.
var askGoOnWithoutSecrets = func(count int) (bool, error) {
	goOn := false
	err := ui.NewForm(huh.NewGroup(goOnWithoutSecretsQuestion(count, &goOn))).Run()
	return goOn, err
}

func goOnWithoutSecretsQuestion(count int, goOn *bool) *huh.Select[bool] {
	title := fmt.Sprintf("Go on without these %d secrets?", count)
	if count == 1 {
		title = "Go on without this secret?"
	}
	return huh.NewSelect[bool]().
		Title(title).
		Options(
			huh.NewOption("Stop     nothing has been changed", false),
			huh.NewOption("Go on    what needs them won't work until you seal them again", true),
		).
		Value(goOn)
}

// checkBackups shows what the checks found, and asks before going on without some SealedSecrets.
// It returns a refusal when the run must stop. A rebuild that's carried on with was asked before.
func checkBackups(
	args RecoverClusterArgs, folder clusterFolder, keyBackups []kubernetes.SealedSecretsKeyBackup,
	inventories []databaseInventory, carriesOn bool,
) (secrets secretsCheck, refusal string) {
	secrets, err := checkSecrets(folder, keyBackups)
	if err != nil {
		return secrets, "The sealed-secrets key backups can't be used: " + err.Error() + ". Nothing was changed."
	}
	printBackupChecks(&secrets, inventories)
	if refusal := valuesFilesRefusal(backedUpDatabases()); refusal != "" {
		return secrets, refusal
	}
	if carriesOn {
		return secrets, ""
	}
	if args.Yes {
		refusal := checksRefusal(secrets, inventories)
		if refusal != "" {
			failure.MarkNotAFailure()
		}
		return secrets, refusal
	}
	if len(secrets.closed) == 0 {
		return secrets, ""
	}

	goOn, err := askGoOnWithoutSecrets(len(secrets.closed))
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return secrets, cancelledUnchanged
	}
	if err != nil {
		return secrets, "Couldn't ask about the secrets: " + err.Error() + ". Nothing was changed."
	}
	if !goOn {
		failure.MarkNotAFailure()
		return secrets, "Stopped. Nothing was changed."
	}
	return secrets, ""
}

// checkSecretsForDrill checks the live cluster's key backups, which the copy itself doesn't use: it
// has its own keys. What it can't read is a finding too, and doesn't stop the drill.
func checkSecretsForDrill(ctx context.Context, folder clusterFolder, folderErr error) (secretsCheck, error) {
	if folderErr != nil {
		return secretsCheck{}, fmt.Errorf("reading kubeaid-config: %w", folderErr)
	}
	leaveScratch, err := useScratchWorkspace()
	if err != nil {
		return secretsCheck{}, fmt.Errorf("making a temporary folder: %w", err)
	}
	defer leaveScratch()

	var keyBackups []kubernetes.SealedSecretsKeyBackup
	progress.While(os.Stderr, readingKeyBackups, func() { keyBackups, err = readSealedSecretsKeyBackupsFn(ctx) })
	if err != nil {
		return secretsCheck{}, err
	}
	return checkSecrets(folder, keyBackups)
}

// checkBackupsForDrill shows what the live cluster's backups can bring back.
func checkBackupsForDrill(ctx context.Context, folder clusterFolder, folderErr error, inventories []databaseInventory) {
	secrets, err := checkSecretsForDrill(ctx, folder, folderErr)
	if err != nil {
		printBackupChecks(nil, inventories)
		fmt.Println(ui.Warning("  ✗ Couldn't check the secrets: "+err.Error()) + "\n")
		return
	}
	printBackupChecks(&secrets, inventories)
}

// anyGap reports whether what was written last to one of the databases can't be restored.
func anyGap(inventories []databaseInventory) bool {
	return slices.ContainsFunc(inventories, func(inventory databaseInventory) bool { return inventory.Gap })
}
