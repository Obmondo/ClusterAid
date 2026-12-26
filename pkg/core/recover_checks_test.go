// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

func TestBackupCheckLines(t *testing.T) {
	gap, holes, unusable := restorableInventory(t), restorableInventory(t), databaseWithoutBackup()
	gap.Gap = true
	holes.Holes = []timeRange{{mustUTC(t, "2026-12-20T10:00:00Z"), mustUTC(t, "2026-12-21T02:00:30Z")}}
	unusable.Unusable = 2
	taken := mustUTC(t, "2026-12-23T04:05:00Z")

	for _, test := range []struct {
		name      string
		secrets   *secretsCheck
		inventory databaseInventory
		want      []string
	}{
		{"all good", &secretsCheck{total: 37}, restorableInventory(t), []string{
			"✓ Secrets   37 of 37 open with the backed-up keys", "✓ keycloak  no gaps, from 20 Dec 02:00 to 23 Dec 10:41 UTC",
		}},
		{"problems", &secretsCheck{total: 37, closed: []string{"grafana/smtp", "harbor/core"}, keysTaken: taken}, gap, []string{
			"✗ Secrets   35 of 37 open", "Can't open: grafana/smtp, harbor/core.", "after the last key backup, 23 Dec 04:05 UTC",
			"✗ keycloak  log files are missing after 23 Dec 10:41 UTC",
		}},
		{"many closed secrets", &secretsCheck{total: 7, closed: strings.Split("a/a b/b c/c d/d e/e f/f g/g", " ")}, holes, []string{
			"e/e, and 2 more.", "✓ keycloak  from 20 Dec 02:00 to 23 Dec 10:41, but not between 20 Dec 10:00 and 21 Dec 02:00 UTC",
		}},
		{"nothing to open", &secretsCheck{}, databaseWithoutBackup(), []string{"kubeaid-config has none", "✗ netbird  no finished backup"}},
		{"without the secrets", nil, unusable, []string{"✗ netbird  no backup has all the log files it needs"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := strings.Join(backupCheckLines(test.secrets, []databaseInventory{test.inventory}, 0), "\n")
			t.Log("\n" + got)
			for _, want := range test.want {
				assert.Contains(t, got, want)
			}
		})
	}
}

func TestGoOnWithoutSecretsQuestion(t *testing.T) {
	goOn := false
	view := focusedView(goOnWithoutSecretsQuestion(2, &goOn))
	assert.Contains(t, view, "Go on without these 2 secrets?")
	assert.Contains(t, view, "> Stop")
	assert.Contains(t, view, "Go on    what needs them")
	assert.Contains(t, focusedView(goOnWithoutSecretsQuestion(1, &goOn)), "without this secret?")
}

// closedSecretFolder is a cluster folder with a SealedSecret the test's empty key backup can't open.
func closedSecretFolder(context.Context) (clusterFolder, error) {
	return clusterFolder{sealedSecrets: []sealedSecretsV1Aplha1.SealedSecret{{
		ObjectMeta: metaV1.ObjectMeta{Name: "core", Namespace: "harbor"},
		Spec:       sealedSecretsV1Aplha1.SealedSecretSpec{EncryptedData: map[string]string{"key": "AgBh"}},
	}}}, nil
}

func TestRecoverClusterChecksTheBackupsFirst(t *testing.T) {
	saved := askGoOnWithoutSecrets
	t.Cleanup(func() { askGoOnWithoutSecrets = saved })
	gap := restorableInventory(t)
	gap.Gap = true

	for _, test := range []struct {
		name       string
		yes        bool
		setUp      func()
		answer     bool
		answerErr  error
		want       string
		wantCommit bool
	}{
		{name: "--yes with a closed secret", yes: true, setUp: func() { readClusterFolderFn = closedSecretFolder }, want: "1 SealedSecret in kubeaid-config"},
		{name: "--yes with a gap", yes: true, setUp: func() {
			takeDatabaseInventoryFn = func(context.Context) ([]databaseInventory, error) { return []databaseInventory{gap}, nil }
		}, want: "keycloak's backups miss log files"},
		{name: "stop", setUp: func() { readClusterFolderFn = closedSecretFolder }, want: "Stopped. Nothing was changed."},
		{name: "the question fails", setUp: func() { readClusterFolderFn = closedSecretFolder }, answerErr: errors.New("no tty"), want: "Nothing was changed"},
		{name: "go on", setUp: func() { readClusterFolderFn = closedSecretFolder }, answer: true, wantCommit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
			stubDatabaseQuestions(t, true, mustUTC(t, "2026-12-23T09:00:00Z"))
			askTypedClusterName = func(string) error { return nil }
			askGoOnWithoutSecrets = func(count int) (bool, error) {
				assert.Equal(t, 1, count)
				return test.answer, test.answerErr
			}
			test.setUp()

			report := runStopping(t, messages, func() {
				RecoverCluster(t.Context(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery), Yes: test.yes})
			})
			if test.wantCommit {
				assert.Empty(t, report)
				assert.Len(t, *commits, 1)
				return
			}
			assert.Contains(t, report, test.want)
			assert.Empty(t, *commits)
			assert.Empty(t, *bootstraps)
		})
	}
}

func TestCancelledSecretsQuestionChangesNothing(t *testing.T) {
	savedAsk, savedExit := askGoOnWithoutSecrets, exitCancelledFn
	t.Cleanup(func() { askGoOnWithoutSecrets, exitCancelledFn = savedAsk, savedExit })
	setUpRecoverTest(t, constants.CloudProviderAWS)
	cancelled := false
	exitCancelledFn = func() { cancelled = true }
	askGoOnWithoutSecrets = func(int) (bool, error) { return false, huh.ErrUserAborted }

	folder, err := closedSecretFolder(t.Context())
	require.NoError(t, err)
	_, refusal := checkBackups(RecoverClusterArgs{}, folder, nil, nil, false)
	assert.Equal(t, cancelledUnchanged, refusal)
	assert.True(t, cancelled)
	_, refusal = checkBackups(RecoverClusterArgs{Yes: true}, folder, nil, nil, true)
	assert.Empty(t, refusal, "it was asked before")
}
