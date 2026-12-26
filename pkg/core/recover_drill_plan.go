// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// maxDrillNameLength leaves room for "mgmt-" in a k3d cluster name, which has at most 32 characters.
const maxDrillNameLength = 27

var drillNamePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// drillPlan is what a drill will build.
type drillPlan struct {
	Name, Live string
	Branch     string
	Created    time.Time
	// Databases has every backed up database. The ones that aren't restored are left out of the copy.
	Databases []databaseRestore

	worker config.HCloudAutoScalableNodeGroup

	// keys read the backups bucket from inside the copy. liveKeys is set when they're the live
	// cluster's, which can also write.
	keys     *config.S3Credentials
	liveKeys bool
}

func (p drillPlan) k3dName() string { return constants.ManagementClusterNamePrefix + p.Name }

// restores are the databases the drill brings back.
func (p drillPlan) restores() []databaseRestore {
	var restores []databaseRestore
	for _, restore := range p.Databases {
		if restore.pointInTime() {
			restores = append(restores, restore)
		}
	}
	return restores
}

func defaultDrillName(live string) string {
	const suffix = "-drill"
	base := strings.ToLower(live)
	if len(base)+len(suffix) > maxDrillNameLength {
		base = strings.TrimRight(base[:maxDrillNameLength-len(suffix)], "-")
	}
	return base + suffix
}

// checkDrillName refuses a name the cleanup couldn't tell from the live cluster's.
func checkDrillName(name, live string) error {
	if !drillNamePattern.MatchString(name) {
		return errors.New("use lowercase letters, digits and dashes, starting with a letter")
	}
	if len(name) > maxDrillNameLength {
		return fmt.Errorf("use at most %d characters", maxDrillNameLength)
	}
	if strings.EqualFold(name, live) {
		return errors.New("that's the live cluster's name")
	}
	if strings.HasPrefix(strings.ToLower(live), name+"-") {
		return fmt.Errorf("%s starts with it, so their servers would look alike", live)
	}
	return nil
}

// Tests replace these screens.
var (
	askDrillName = func(live string) (string, error) {
		name := defaultDrillName(live)
		err := ui.NewForm(huh.NewGroup(drillNameQuestion(live, &name))).Run()
		return strings.TrimSpace(name), err
	}

	// askDrillBucketKeys returns nil when the operator has no read-only keys.
	askDrillBucketKeys = func() (*config.S3Credentials, error) {
		var id, secret string
		if err := ui.NewForm(huh.NewGroup(drillKeysQuestions(&id, &secret)...)).Run(); err != nil {
			return nil, err
		}
		keys := &config.S3Credentials{AccessKeyID: strings.TrimSpace(id), SecretAccessKey: strings.TrimSpace(secret)}
		if keys.AccessKeyID == "" {
			return nil, nil
		}
		failure.AddSecret(keys.AccessKeyID)
		failure.AddSecret(keys.SecretAccessKey)
		return keys, nil
	}

	askToUseLiveKeys = func(live string) error {
		var typed string
		return ui.NewForm(huh.NewGroup(liveKeysQuestion(live, &typed))).Run()
	}

	askToStartDrill = func(name string) (bool, error) {
		agreed := false
		err := ui.NewForm(huh.NewGroup(ui.NewConfirm().
			Title("Create " + name + " now?").
			Affirmative("Yes, start the drill").
			Negative("No").
			Value(&agreed))).Run()
		return agreed, err
	}

	// checkDrillBucketKeys reads each picked database's folder with the keys the copy gets.
	checkDrillBucketKeys = func(ctx context.Context, plan drillPlan) error {
		backups := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups
		client := awsServices.NewS3Client(awsServices.S3Location{
			Endpoint:        backups.Endpoint,
			Region:          backups.Region,
			AccessKeyID:     plan.keys.AccessKeyID,
			SecretAccessKey: plan.keys.SecretAccessKey,
		})
		return checkBackupsReadable(ctx, client, backups.BucketName, plan)
	}
)

func checkBackupsReadable(ctx context.Context, client awsServices.S3API, bucket string, plan drillPlan) error {
	for _, restore := range plan.restores() {
		folder := fmt.Sprintf("cnpg/%s/revision-%d/base/", restore.Instance, restore.FromRevision)
		backups, err := readBaseBackups(ctx, client, bucket, folder)
		if err != nil {
			return err
		}
		if len(backups) == 0 {
			return fmt.Errorf("they see no finished backup in %s", folder)
		}
	}
	return nil
}

func drillNameQuestion(live string, name *string) *huh.Input {
	return huh.NewInput().
		Title("Name for the drill cluster").
		Description("Its servers, network and git branch carry this name.\n" + live + " keeps running and isn't changed.").
		Value(name).
		Validate(func(value string) error { return checkDrillName(strings.TrimSpace(value), live) })
}

func drillKeysQuestions(id, secret *string) []huh.Field {
	return []huh.Field{
		huh.NewInput().
			Title("Access key ID that can only read the backups bucket").
			Description("The copy gets it instead of the live keys, so it can't write\nto the live backups. Leave it empty if you have none.").
			Value(id),
		huh.NewInput().
			Title("Its secret access key").
			EchoMode(huh.EchoModePassword).
			Value(secret).
			Validate(func(value string) error {
				if (strings.TrimSpace(value) == "") != (strings.TrimSpace(*id) == "") {
					return errors.New("fill in both, or neither")
				}
				return nil
			}),
	}
}

func liveKeysQuestion(live string, typed *string) *huh.Input {
	return huh.NewInput().
		Title("Type " + live + " to put its own bucket keys in the copy").
		Description("They can write to the live backups. The copy runs no backup,\nbut only read-only keys would stop one.").
		Value(typed).
		Validate(func(value string) error {
			if strings.TrimSpace(value) != live {
				return errors.New("that isn't " + live)
			}
			return nil
		})
}

func drillField(label, value string) string {
	return ui.Hang(ui.Field(label, 11, ""), value, ui.BoxContentWidth())
}

// drillPlanLines is the plan, as the box before the confirm shows it.
func drillPlanLines(plan drillPlan) []string {
	lines := []string{
		drillField("Copy", plan.Name),
		drillField("Live", plan.Live+" keeps running, unchanged"),
	}
	for _, restore := range plan.Databases {
		lines = append(lines, drillField(strings.ToUpper(restore.Instance), restore.describe()))
	}

	disks := "1 disk"
	if count := len(plan.restores()); count > 1 {
		disks = fmt.Sprintf("%d disks", count)
	}
	holds := "the live Hetzner token"
	if plan.liveKeys {
		holds += " and the live bucket keys"
	}
	return append(lines,
		"",
		drillField("Creates", "2 servers, 1 load balancer, "+disks),
		drillField("Costs", "Hetzner bills them until you delete the drill"),
		drillField("Off", "apps, backups, DNS, certificates, alerts"),
		drillField("Holds", holds),
		drillField("Open", "its API is on the internet, behind login,"),
		drillField("", "and it holds a copy of the live data"),
	)
}

// drillResult is how one database's restore went.
type drillResult struct {
	restore databaseRestore
	took    time.Duration
	// problem is why it didn't come back, or "".
	problem string
}

func failedDatabases(results []drillResult) []string {
	var failed []string
	for _, result := range results {
		if result.problem != "" {
			failed = append(failed, result.restore.Instance)
		}
	}
	return failed
}

// drillEnding is how a drill got to its cleanup. The zero value is a drill that stopped on the way.
type drillEnding int

const (
	drillStopped drillEnding = iota
	drillPartlyRestored
	drillRestored
)

func endingOf(results []drillResult) drillEnding {
	if len(failedDatabases(results)) > 0 {
		return drillPartlyRestored
	}
	return drillRestored
}

func drillResultTitle(results []drillResult) string {
	failed := len(failedDatabases(results))
	switch {
	case failed > 0 && len(results) == 1:
		return "✗ The database didn't come back"
	case failed > 0:
		return fmt.Sprintf("✗ %d of %d databases didn't come back", failed, len(results))
	case len(results) == 1:
		return "✓ The backup restores"
	}
	return "✓ The backups restore"
}

func drillResultColour(results []drillResult) lipgloss.TerminalColor {
	if len(failedDatabases(results)) > 0 {
		return ui.ErrorColour
	}
	return ui.Success
}

// drillResultLines is each database's outcome, then what that does and doesn't prove.
func drillResultLines(plan drillPlan, results []drillResult) []string {
	var lines, restored []string
	for _, result := range results {
		name := strings.ToUpper(result.restore.Instance)
		if result.problem != "" {
			lines = append(lines, drillField(name, "didn't come back"), drillField("", result.problem))
			continue
		}
		restored = append(restored, result.restore.Instance)
		lines = append(lines, drillField(name, "came back in "+progress.FormatDuration(result.took)))
	}
	for _, restore := range plan.Databases {
		if !restore.pointInTime() {
			lines = append(lines, drillField(strings.ToUpper(restore.Instance), "left out, not tested"))
		}
	}
	lines = append(lines, "")

	switch {
	case len(restored) == 0:
		return append(lines, "Find out what went wrong before you delete the drill.")
	case len(restored) < len(results):
		return append(lines,
			"Postgres started from "+strings.Join(restored, " and ")+"'s backup only. The rows aren't",
			"checked. Find out what went wrong before you delete the drill.")
	}
	from := "the backup"
	switch {
	case len(restored) == 2:
		from = "both backups"
	case len(restored) > 2:
		from = "all the backups"
	}
	return append(lines,
		"Postgres started from "+from+". The rows aren't",
		"checked: look at them before you delete the drill.")
}
