// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// TestValuesArgoCDKubeAidAgentRole covers where values-argocd puts the
// kubeaid-agent role: in kubeaidAppProject.roles when the pinned KubeAid's
// chart takes it, else on a copy of the AppProject in extraObjects, with the
// chart's own turned off. ExtraKnownHosts must still merge under the same
// argo-cd: key, which a second top-level argo-cd: block would break.
func TestValuesArgoCDKubeAidAgentRole(t *testing.T) {
	const tmplPath = "templates/argocd-apps/values-argocd.yaml.tmpl"
	const knownHost = "github.com ssh-ed25519 AAAA"

	// The role in git must be the one the CLI also writes through the ArgoCD API.
	roleJSON, err := json.Marshal(kubernetes.KubeAidAgentProjectRole())
	require.NoError(t, err)
	wantRole := map[string]any{}
	require.NoError(t, yaml.Unmarshal(roleJSON, &wantRole))
	asMap := func(t *testing.T, v any) map[string]any {
		t.Helper()
		m, ok := v.(map[string]any)
		require.True(t, ok, "want a map, got %T", v)
		return m
	}
	render := func(t *testing.T, values TemplateValues) map[string]any {
		t.Helper()
		parsed := map[string]any{}
		require.NoError(t, yaml.Unmarshal([]byte(renderEmbeddedTemplate(t, tmplPath, values)), &parsed))
		return parsed
	}

	t.Run("KubeAid takes roles: sets only the role", func(t *testing.T) {
		out := render(t, TemplateValues{ObmondoMonitoring: true, KubeAidAppProjectTakesRoles: true})
		assert.Equal(t, map[string]any{"kubeaidAppProject": map[string]any{"roles": []any{wantRole}}}, out)
	})

	t.Run("KubeAid takes roles, with known hosts", func(t *testing.T) {
		out := render(t, TemplateValues{
			ObmondoMonitoring: true, KubeAidAppProjectTakesRoles: true, ExtraKnownHosts: []string{knownHost},
		})
		assert.Equal(t, []any{wantRole}, asMap(t, out["kubeaidAppProject"])["roles"])
		argoCD := asMap(t, out["argo-cd"])
		assert.NotContains(t, argoCD, "extraObjects")
		assert.Contains(t, asMap(t, asMap(t, argoCD["configs"])["ssh"])["extraHosts"], knownHost)
	})

	t.Run("older KubeAid: ships a copy of the AppProject with the role", func(t *testing.T) {
		out := render(t, TemplateValues{ObmondoMonitoring: true, ExtraKnownHosts: []string{knownHost}})
		assert.Equal(t, false, asMap(t, out["kubeaidAppProject"])["enabled"])
		assert.Len(t, asMap(t, out["kubeaidAppProject"]), 1)
		argoCD := asMap(t, out["argo-cd"])
		assert.Contains(t, asMap(t, asMap(t, argoCD["configs"])["ssh"])["extraHosts"], knownHost)
		extraObjects, ok := argoCD["extraObjects"].([]any)
		require.True(t, ok)
		require.Len(t, extraObjects, 1)
		appProject := asMap(t, extraObjects[0])
		assert.Equal(t, "AppProject", appProject["kind"])
		assert.Equal(t, []any{wantRole}, asMap(t, appProject["spec"])["roles"])
	})

	t.Run("integration off: only known hosts", func(t *testing.T) {
		out := render(t, TemplateValues{ExtraKnownHosts: []string{knownHost}, KubeAidAppProjectTakesRoles: true})
		assert.NotContains(t, out, "kubeaidAppProject")
		assert.NotContains(t, asMap(t, out["argo-cd"]), "extraObjects")
	})

	t.Run("integration off, no known hosts: empty", func(t *testing.T) {
		assert.Empty(t, render(t, TemplateValues{}))
	})
}

// The detection reads the template of the KubeAid clone ArgoCD installs from.
func TestKubeAidAppProjectTakesRoles(t *testing.T) {
	write := func(t *testing.T, content string) string {
		t.Helper()
		dir := t.TempDir()
		templateDir := filepath.Join(dir, "argocd-helm-charts/argo-cd/templates")
		require.NoError(t, os.MkdirAll(templateDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(templateDir, "appproject-kubeaid.yaml"), []byte(content), 0o600))
		return dir
	}

	assert.True(t, kubeAidAppProjectTakesRoles(context.Background(),
		write(t, "  {{- with .Values.kubeaidAppProject.roles }}\n  roles:\n")))
	assert.False(t, kubeAidAppProjectTakesRoles(context.Background(),
		write(t, "{{ if .Values.kubeaidAppProject.enabled }}\nkind: AppProject\n")))
	assert.False(t, kubeAidAppProjectTakesRoles(context.Background(), t.TempDir()),
		"a missing template falls back to the copy")
}

// fakeProjectRoleToken stands in for the JWT: the template only quotes it.
const fakeProjectRoleToken = "kubeaid-agent-test-token" // betterleaks:allow

// TestArgoCDProjectRoleSecretTemplate pins namespace + token key: the agent
// reads obmondo/argocd-project-role-kubeaid-agent key "token". Wrong
// namespace (e.g. argocd) is a silent auth failure after secrets sync.
func TestArgoCDProjectRoleSecretTemplate(t *testing.T) {
	const tmplPath = "templates/sealed-secrets/obmondo/argocd-project-role-kubeaid-agent.yaml.tmpl"

	out := renderEmbeddedTemplate(t, tmplPath, TemplateValues{
		ArgoCDProjectRoleToken: fakeProjectRoleToken,
	})
	assert.Contains(t, out, "name: argocd-project-role-kubeaid-agent")
	assert.Contains(t, out, "namespace: obmondo")
	assert.Contains(t, out, `token: "`+fakeProjectRoleToken+`"`)
}

// TestArgoCDAppIgnoresAppProjectJWTTokens: create-token writes jwtTokens on
// the live AppProject; without ignoreDifferences a sync strips them and the
// sealed JWT stops validating.
func TestArgoCDAppIgnoresAppProjectJWTTokens(t *testing.T) {
	const tmplPath = "templates/argocd-apps/templates/argocd.yaml.tmpl"

	tv := TemplateValues{}
	setTestForks(&tv)
	out := renderEmbeddedTemplate(t, tmplPath, tv)
	assert.Contains(t, out, "name: kubeaid")
	assert.Contains(t, out, `.spec.roles[]?.jwtTokens`)
}

func TestSealsProjectRoleToken(t *testing.T) {
	// The main cluster's token always goes into kubeaid-config.
	assert.True(t, sealsProjectRoleToken(constants.ClusterTypeMain, constants.CloudProviderHetzner))
	// On Local, the management cluster is the cluster.
	assert.True(t, sealsProjectRoleToken(constants.ClusterTypeManagement, constants.CloudProviderLocal))
	// A cloud bootstrap's management cluster is temporary: its ArgoCD's token
	// wouldn't work on the main cluster.
	assert.False(t, sealsProjectRoleToken(constants.ClusterTypeManagement, constants.CloudProviderAWS))
}

// sealProjectRoleToken commits only the token file, through the same helper on
// bootstrap and on recover, and skips when there's nothing to seal.
func TestSealProjectRoleToken(t *testing.T) {
	original := commitToKubeAidConfigFn
	t.Cleanup(func() { commitToKubeAidConfigFn = original })
	originalProvider := globals.CloudProviderName
	t.Cleanup(func() { globals.CloudProviderName = originalProvider })
	globals.CloudProviderName = constants.CloudProviderHetzner

	originalValues := projectRoleTemplateValuesFn
	t.Cleanup(func() { projectRoleTemplateValuesFn = originalValues })
	projectRoleTemplateValuesFn = func(context.Context) *TemplateValues { return &TemplateValues{} }

	var messages []string
	var skipPRs []bool
	commitToKubeAidConfigFn = func(_ context.Context, skipPRWorkflow bool, message string, change clusterFolderChange) error {
		messages = append(messages, message)
		skipPRs = append(skipPRs, skipPRWorkflow)
		assert.NotNil(t, change)
		return nil
	}
	ctx := context.Background()

	main := SetupClusterArgs{CreateDevEnvArgs: &CreateDevEnvArgs{SkipPRWorkflow: true}, ClusterType: constants.ClusterTypeMain}
	sealProjectRoleToken(ctx, main, "")
	assert.Empty(t, messages, "no token, nothing to seal")

	sealProjectRoleToken(ctx, main, fakeProjectRoleToken)
	assert.Equal(t, []string{"sealed the kubeaid-agent ArgoCD token"}, messages)
	assert.Equal(t, []bool{true}, skipPRs)

	recovering := SetupClusterArgs{
		CreateDevEnvArgs: &CreateDevEnvArgs{IsPartOfDisasterRecovery: true},
		ClusterType:      constants.ClusterTypeMain,
	}
	sealProjectRoleToken(ctx, recovering, fakeProjectRoleToken)
	assert.Len(t, messages, 2, "recover seals the new ArgoCD's token too")

	management := SetupClusterArgs{CreateDevEnvArgs: &CreateDevEnvArgs{}, ClusterType: constants.ClusterTypeManagement}
	sealProjectRoleToken(ctx, management, fakeProjectRoleToken)
	assert.Len(t, messages, 2, "a cloud bootstrap's management cluster isn't sealed")
}

// The seal commit holds the role files and the sealed token, so a recovery of a config rendered
// by an older clusteraid gets the role into git too.
func TestSealProjectRoleTokenFile(t *testing.T) {
	original := sealIfPlaintextChangedFn
	t.Cleanup(func() { sealIfPlaintextChangedFn = original })
	var sealedPath, sealedPlaintext string
	sealIfPlaintextChangedFn = func(_ context.Context, destinationFilePath string, plaintext []byte) error {
		sealedPath, sealedPlaintext = destinationFilePath, string(plaintext)
		return nil
	}

	values := &TemplateValues{ObmondoMonitoring: true, KubeAidAppProjectTakesRoles: true}
	setTestForks(values)
	values.ArgoCDProjectRoleToken = fakeProjectRoleToken

	clusterDir := t.TempDir()
	require.NoError(t, sealProjectRoleTokenFile(values)(context.Background(), clusterDir, "", nil))

	assert.Equal(t, filepath.Join(clusterDir, "sealed-secrets/obmondo/argocd-project-role-kubeaid-agent.yaml"), sealedPath)
	assert.Contains(t, sealedPlaintext, `token: "`+fakeProjectRoleToken+`"`)

	valuesArgoCD, err := os.ReadFile(filepath.Join(clusterDir, "argocd-apps/values-argocd.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(valuesArgoCD), "name: kubeaid-agent")
	argoCDApp, err := os.ReadFile(filepath.Join(clusterDir, "argocd-apps/templates/argocd.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(argoCDApp), ".spec.roles[]?.jwtTokens")
}

func setTestForks(values *TemplateValues) {
	values.KubeaidFork = config.KubeAidForkConfig{URL: "https://example.com/kubeaid.git", Version: "v42.0.0"}
	values.KubeaidConfigFork = config.KubeaidConfigForkConfig{
		URL: "https://example.com/kubeaid-config.git", Directory: "jwt-tokens",
	}
}
