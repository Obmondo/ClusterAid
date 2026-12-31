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

	"github.com/charmbracelet/huh"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// cancelledUnchanged is the refusal when the operator cancels before anything changed.
const cancelledUnchanged = "Cancelled. Nothing was changed."

// recoverKind is what a recover run does: --kind's values, and the plan file's kind.
type recoverKind string

const (
	recoverKindDisasterRecovery recoverKind = "disaster-recovery"
	recoverKindRestoreInPlace   recoverKind = "restore-in-place"
	recoverKindControlPlane     recoverKind = "control-plane"
	recoverKindDrill            recoverKind = "drill"
)

// recoverKindChoice is one line of the kind question.
type recoverKindChoice struct {
	kind         recoverKind
	name, detail string

	// refusal says why this cluster can't be recovered this way, or "" when it can.
	refusal func() string

	// needsCluster marks the kinds to suggest while the cluster still answers.
	needsCluster bool
}

// recoverKindChoices lists every kind. RecoverCluster's switch runs them.
func recoverKindChoices() []recoverKindChoice {
	return []recoverKindChoice{
		{
			kind: recoverKindDisasterRecovery, name: "The whole cluster",
			detail: "it's gone: rebuild it from backups", refusal: recoverRefusal,
		},
		{
			kind: recoverKindControlPlane, name: "The control plane",
			detail: "etcd has no quorum, the workers are fine", refusal: controlPlaneRefusal,
		},
		{
			kind: recoverKindRestoreInPlace, name: "Databases only",
			detail: "on the running cluster", refusal: restoreInPlaceRefusal, needsCluster: true,
		},
		{
			kind: recoverKindDrill, name: "Nothing, just test",
			detail: "try the backups on a throwaway copy", refusal: drillRefusal,
		},
	}
}

// RecoverKindNames lists --kind's values.
func RecoverKindNames() string {
	var names []string
	for _, choice := range recoverKindChoices() {
		names = append(names, string(choice.kind))
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " or " + names[last]
}

// CheckBeforeAsking says, before recover asks for keys and secrets, why a cluster without backup
// settings can't be recovered. While something else than the whole cluster can be, it only warns.
func CheckBeforeAsking(kind string, yes bool) (refusal, warning string) {
	refusal = recoverRefusal()
	if refusal == "" || kind == string(recoverKindDisasterRecovery) {
		return refusal, ""
	}
	if kind != "" {
		return "", ""
	}
	if yes || !stdinIsTerminal() || (controlPlaneRefusal() != "" && restoreInPlaceRefusal() != "") {
		return refusal, ""
	}
	if refusal != disasterRecoveryConfigRefusal() {
		return "", ""
	}
	others := "Apps' databases can still be restored, if they have backups of their own."
	if controlPlaneRefusal() == "" {
		others = "The control plane and apps' databases can still be restored, if they have backups of their own."
	}
	return "", noBackupSettings() + ", so the whole cluster can't be rebuilt.\n  " + others
}

func noBackupSettings() string {
	return config.ParsedGeneralConfig.Cluster.Name + " has no backup settings in general.yaml (cloud.disasterRecovery)"
}

// Tests replace these.
var (
	mainClusterAnswersFn = mainClusterAnswers
	askRecoverKindFn     = askRecoverKind
	exitCancelledFn      = exitCancelled
)

// chooseRecoverKind returns the kind from --kind, or asks. Without a question to ask (--yes, no
// terminal, or nothing else that works here) it's disaster recovery, whose own checks then say
// what's missing. It returns a refusal when the run must stop.
func chooseRecoverKind(ctx context.Context, args RecoverClusterArgs) (recoverKind, string) {
	choices := recoverKindChoices()

	if args.Kind != "" {
		index := slices.IndexFunc(choices, func(choice recoverKindChoice) bool { return string(choice.kind) == args.Kind })
		if index < 0 {
			return "", fmt.Sprintf("--%s %s isn't a kind of recovery: use %s. Nothing was changed.",
				constants.FlagNameKind, args.Kind, RecoverKindNames())
		}
		return choices[index].kind, choices[index].refusal()
	}

	offered := slices.DeleteFunc(slices.Clone(choices), func(choice recoverKindChoice) bool { return choice.refusal() != "" })
	onlyDisasterRecovery := len(offered) == 0 || (len(offered) == 1 && offered[0].kind == recoverKindDisasterRecovery)
	if args.Yes || !stdinIsTerminal() || onlyDisasterRecovery {
		return recoverKindDisasterRecovery, ""
	}

	kind, err := askRecoverKindFn(offered, mainClusterAnswersFn(ctx))
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return "", cancelledUnchanged
	}
	if err != nil {
		return "", "Couldn't ask what to recover: " + err.Error() + ". Nothing was changed."
	}
	return kind, ""
}

// mainClusterAnswers reports whether the cluster's API server answers. It only reads.
func mainClusterAnswers(ctx context.Context) bool {
	return checkClusterReachableOnScreen(os.Stderr, func() error {
		return kubernetes.CheckClusterReachable(ctx, constants.OutputPathMainClusterKubeconfig, clusterReachableTimeout)
	}) == nil
}

// recoverHeading names the cluster above a run's questions.
func recoverHeading() string {
	return ui.Heading("Recover " + config.ParsedGeneralConfig.Cluster.Name)
}

func askRecoverKind(offered []recoverKindChoice, clusterAnswers bool) (recoverKind, error) {
	fmt.Println(recoverHeading() + "\n")

	var picked recoverKind
	err := ui.NewForm(huh.NewGroup(recoverKindQuestion(offered, clusterAnswers, &picked))).Run()
	return picked, err
}

// recoverKindQuestion lists the kinds, the suggested one first, where the list starts.
func recoverKindQuestion(offered []recoverKindChoice, clusterAnswers bool, picked *recoverKind) *huh.Select[recoverKind] {
	ordered := slices.Clone(offered)
	slices.SortStableFunc(ordered, func(a, b recoverKindChoice) int {
		if a.needsCluster == b.needsCluster {
			return 0
		}
		if a.needsCluster == clusterAnswers {
			return -1
		}
		return 1
	})

	var options []huh.Option[recoverKind]
	for _, choice := range ordered {
		options = append(options, huh.NewOption(fmt.Sprintf("%-19s %s", choice.name, choice.detail), choice.kind))
	}

	title := "What do you want to recover?   (the cluster doesn't answer)"
	if clusterAnswers {
		title = "What do you want to recover?   (the cluster answers)"
	}
	description := ""
	if !slices.ContainsFunc(offered, func(c recoverKindChoice) bool { return c.kind == recoverKindDisasterRecovery }) {
		description = "Rebuilding the whole cluster doesn't work here yet:\n--kind disaster-recovery says why."
	}
	return huh.NewSelect[recoverKind]().
		Title(title).
		Description(description).
		Options(options...).
		Value(picked)
}

// restoreInPlaceRefusal says why databases can't be restored in place on this cluster, or "".
func restoreInPlaceRefusal() string {
	// As for a rebuild, the test variable lets it run on a local cluster, for the e2e tests.
	if globals.CloudProviderName == constants.CloudProviderLocal && !localRecoverAllowed() {
		return "Restore in place doesn't support local clusters. Nothing was changed."
	}
	return ""
}

// localRecoverAllowed reports whether the test variable lets recover run on a local cluster.
func localRecoverAllowed() bool {
	return os.Getenv(constants.EnvNameTestAllowLocalRecover) == "true"
}
