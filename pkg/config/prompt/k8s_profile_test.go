// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/cloud/aws"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// k0sVersions is local-k0s five days after upstream released 1.38.0.
func k0sVersions() parser.K8sVersions {
	return parser.K8sVersions{
		Newest: map[string]string{
			"1.37": "v1.37.4", "1.36": "v1.36.8", "1.35": "v1.35.12", "1.34": "v1.34.13",
		},
		Unavailable: map[string]string{"1.38": "k0s hasn't released 1.38 yet"},
		EOL: map[string]string{
			"1.37": "2099-10-28", "1.36": "2099-06-28", "1.35": "2099-02-28", "1.34": "2001-10-27",
		},
	}
}

func TestBuildK8sProfiles(t *testing.T) {
	got := buildK8sProfiles(k0sVersions())

	assert.Equal(t, []K8sProfile{
		{Name: "early-adopter", Label: "Early Adopter", Version: "v1.37.4", Risk: "Medium", EOL: "2099-10-28", Note: "newest, least tested"},
		{Name: "balanced", Label: "Balanced", Version: "v1.36.8", Risk: "Low", EOL: "2099-06-28", Note: "fixes only"},
		{Name: "proven", Label: "Proven", Version: "v1.35.12", Risk: "Lowest", EOL: "2099-02-28", Note: "fixes only"},
	}, got, "the newest three, never 1.38 or the end-of-life 1.34")
	assert.Equal(t, "balanced", defaultPickedProfile(got))
}

func TestBuildK8sProfiles_NearEOLAndUnknownEOL(t *testing.T) {
	versions := k0sVersions()
	versions.EOL["1.35"] = time.Now().Add(30 * 24 * time.Hour).Format(time.DateOnly)
	versions.EOL["1.37"] = ""

	got := buildK8sProfiles(versions)
	assert.Equal(t, "under 90 days left", got[2].Note)
	assert.Equal(t, "", got[0].EOL)
	assert.Contains(t, renderK8sProfileTable(got), "not known yet")
}

func TestBuildK8sProfiles_OneMinor(t *testing.T) {
	got := buildK8sProfiles(parser.K8sVersions{Newest: map[string]string{"1.36": "v1.36.8"}})
	assert.Len(t, got, 1)
	assert.Equal(t, "early-adopter", defaultPickedProfile(got), "the only row is the default")

	assert.Empty(t, buildK8sProfiles(parser.K8sVersions{}))
	assert.Empty(t, defaultPickedProfile(nil))
}

func TestProfileForVersion(t *testing.T) {
	profiles := buildK8sProfiles(k0sVersions())
	assert.Equal(t, "balanced", profileForVersion(profiles, "v1.36.0"), "matches on the minor")
	assert.Equal(t, "early-adopter", profileForVersion(profiles, "v1.37.9"))
	assert.Empty(t, profileForVersion(profiles, "v1.38.1"), "not offered")
	assert.Empty(t, profileForVersion(profiles, ""))
}

func TestHuhOptionsForProfiles_DefaultFirst(t *testing.T) {
	options := huhOptionsForProfiles(buildK8sProfiles(k0sVersions()))
	assert.Equal(t, "balanced", options[0].Value)
	assert.Equal(t, "Balanced      (v1.36.8)", options[0].Key)
	assert.Equal(t, "early-adopter", options[1].Value)
}

func TestRenderK8sProfileTable(t *testing.T) {
	table := renderK8sProfileTable(buildK8sProfiles(k0sVersions()))
	assert.Contains(t, table, "Balanced ★")
	assert.Contains(t, table, "v1.37.4")
	for _, line := range splitLines(table) {
		assert.LessOrEqual(t, len([]rune(line)), 78, "fits an 80-column terminal, indented by 2")
	}
}

// The widest table : every note, a starred Early Adopter and an unknown end of life.
func TestRenderK8sProfileTableFitsWithEveryNote(t *testing.T) {
	versions := k0sVersions()
	versions.EOL["1.37"] = ""
	for _, balancedEOL := range []string{"2099-06-28", time.Now().AddDate(0, 0, 30).Format(time.DateOnly)} {
		versions.EOL["1.36"] = balancedEOL
		table := renderK8sProfileTable(buildK8sProfiles(versions))
		for _, line := range splitLines(table) {
			assert.LessOrEqual(t, len([]rune(line)), 78, "fits an 80-column terminal, indented by 2")
		}
	}
}

// The newer the row, the higher its risk, and a .0 is the riskiest.
func TestBuildK8sProfilesRisk(t *testing.T) {
	versions := k0sVersions()
	table := renderK8sProfileTable(buildK8sProfiles(versions))
	for _, risk := range []string{"Risk", "Medium", "Low", "Lowest"} {
		assert.Contains(t, table, risk)
	}

	versions.Newest["1.37"] = "v1.37.0"
	got := buildK8sProfiles(versions)
	assert.Equal(t, "High", got[0].Risk)
	assert.Equal(t, "no fixes yet", got[0].Note)

	versions.Newest["1.37"] = "v1.37.4"
	versions.EOL["1.36"] = time.Now().AddDate(0, 0, 30).Format(time.DateOnly)
	got = buildK8sProfiles(versions)
	assert.Equal(t, "early-adopter", defaultPickedProfile(got))
	assert.Equal(t, "Balanced ends soon", got[0].Note, "says why the riskier row is preselected")
}

func TestRenderUnavailableK8sMinors(t *testing.T) {
	assert.Contains(t, renderUnavailableK8sMinors(k0sVersions()),
		"1.38 isn't offered : k0s hasn't released 1.38 yet.")
	assert.Empty(t, renderUnavailableK8sMinors(parser.K8sVersions{}))

	versions := k0sVersions()
	versions.Unavailable["1.38"] += ", and no kube-prometheus release supports 1.38 yet"
	assert.Equal(t, "\n  1.38 isn't offered :\n    - k0s hasn't released 1.38 yet\n"+
		"    - no kube-prometheus release supports 1.38 yet", renderUnavailableK8sMinors(versions))
}

func splitLines(s string) []string {
	return strings.Split(s, "\n")
}

// A new provider may not run the version picked for the old one, so the version is asked again.
func TestNewProviderAsksTheVersionAgain(t *testing.T) {
	restore := runBasicsFormFn
	t.Cleanup(func() { runBasicsFormFn = restore })

	for _, tc := range []struct {
		name         string
		newProvider  string
		distribution string
		askAgain     bool
	}{
		{name: "same provider", newProvider: constants.CloudProviderHetzner},
		{name: "another provider", newProvider: constants.CloudProviderAWS, askAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runBasicsFormFn = func(cfg *PromptedConfig, _ bool) error {
				cfg.CloudProvider, cfg.LocalDistribution = tc.newProvider, tc.distribution
				return nil
			}
			session := &promptSession{
				cfg:   &PromptedConfig{CloudProvider: constants.CloudProviderHetzner, K8sVersion: "v1.37.4"},
				state: &promptState{K8sProfile: true},
			}
			require.NoError(t, session.collectBasicsIfNeeded())
			assert.Equal(t, !tc.askAgain, session.state.K8sProfile)
		})
	}
}

// The auto-detected version isn't a pick : prefilled, the picker would start on its row, Early
// Adopter once upstream is a minor ahead of the provider, instead of Balanced.
func TestDefaultPromptedConfigLeavesTheK8sVersionToThePicker(t *testing.T) {
	cfg := defaultPromptedConfig(&autoDetectedConfig{K8sVersion: "v1.37.4"})
	assert.Empty(t, cfg.K8sVersion)

	profiles := buildK8sProfiles(k0sVersions())
	assert.Empty(t, profileForVersion(profiles, cfg.K8sVersion), "so the picker starts on Balanced")
}

// Bare metal and BYOH lag a minor version behind, so their Balanced row can be near its end of
// life : Early Adopter is preselected and starred instead.
func TestDefaultPickedProfileSkipsANearEOLBalanced(t *testing.T) {
	soon := time.Now().AddDate(0, 0, 30).Format(time.DateOnly)
	later := time.Now().AddDate(1, 0, 0).Format(time.DateOnly)
	profiles := []K8sProfile{
		{Name: "early-adopter", Label: "Early Adopter", Version: "v1.36.8", EOL: later},
		{Name: "balanced", Label: "Balanced", Version: "v1.35.12", EOL: soon, NearEOL: true},
	}
	assert.Equal(t, "early-adopter", defaultPickedProfile(profiles))
	assert.Equal(t, "early-adopter", huhOptionsForProfiles(profiles)[0].Value, "the cursor starts on it")
	assert.Contains(t, renderK8sProfileTable(profiles), "Early Adopter ★")

	profiles[1].EOL, profiles[1].NearEOL = later, false
	assert.Equal(t, "balanced", defaultPickedProfile(profiles))
}

func TestAKSK8sVersionsInThePrompt(t *testing.T) {
	versions := parser.K8sVersions{
		Newest:      map[string]string{"1.37": "v1.37.4", "1.36": "v1.36.8"},
		Unavailable: map[string]string{},
		EOL:         map[string]string{},
	}
	cfg := &PromptedConfig{AzureLocation: "uaenorth"}
	prev := listAKSVersions
	t.Cleanup(func() { listAKSVersions = prev })

	listAKSVersions = func(*PromptedConfig) ([]string, error) { return []string{"v1.37.2", "v1.36.6"}, nil }
	got, note := aksK8sVersions(versions, cfg)
	assert.Equal(t, "v1.37.2", got.Newest["1.37"], "AKS's patch, not upstream's")
	assert.Contains(t, note, "These are the versions AKS has in uaenorth.")

	versions.Newest = map[string]string{"1.37": "v1.37.4"}
	listAKSVersions = func(*PromptedConfig) ([]string, error) { return nil, errors.New("401") }
	got, note = aksK8sVersions(versions, cfg)
	assert.Equal(t, "v1.37.4", got.Newest["1.37"], "upstream's when AKS can't be asked")
	assert.Contains(t, note, "Couldn't list AKS's versions in uaenorth (401)")
}

func TestEKSK8sVersionsInThePrompt(t *testing.T) {
	versions := parser.K8sVersions{
		Newest:      map[string]string{"1.37": "v1.37.4", "1.36": "v1.36.8"},
		Unavailable: map[string]string{},
		EOL:         map[string]string{"1.36": "2027-06-28"},
	}
	cfg := &PromptedConfig{CloudProvider: constants.CloudProviderAWS, AWSRegion: "eu-west-1"}
	prev := listEKSVersions
	t.Cleanup(func() { listEKSVersions = prev })

	listEKSVersions = func(*PromptedConfig) ([]aws.EKSVersion, error) {
		return []aws.EKSVersion{{Minor: "1.36", EndOfStandardSupport: "2027-12-01"}}, nil
	}
	got, note := managedK8sVersions(versions, cfg)
	assert.Equal(t, []string{"1.36"}, got.Minors())
	assert.Equal(t, "2027-06-28", got.EOL["1.36"], "upstream's, earlier than EKS's end of standard support")
	assert.Equal(t, "EKS has no 1.37 in eu-west-1 yet", got.Unavailable["1.37"])
	assert.Contains(t, note, "These are the versions EKS has in eu-west-1")

	versions.Newest = map[string]string{"1.37": "v1.37.4"}
	listEKSVersions = func(*PromptedConfig) ([]aws.EKSVersion, error) { return nil, errors.New("AccessDenied") }
	got, note = managedK8sVersions(versions, cfg)
	assert.Equal(t, "v1.37.4", got.Newest["1.37"], "upstream's when EKS can't be asked")
	assert.Contains(t, note, "Couldn't list EKS's versions in eu-west-1 (AccessDenied)")
}

// On "Looks good? No" or a resumed config, the config's patch stays when its row is kept.
func TestKeepCurrentPatch(t *testing.T) {
	versions := parser.K8sVersions{Stale: map[string]bool{"1.35": true}}
	assert.True(t, keepCurrentPatch(versions, "v1.36.2", "v1.36.8"), "an older patch the AMI may carry")
	assert.False(t, keepCurrentPatch(versions, "v1.36.11", "v1.36.8"), "newer than the provider has")
	assert.True(t, keepCurrentPatch(versions, "v1.35.14", "v1.35.12"), "newer, but the row is the stale copy")
	assert.False(t, keepCurrentPatch(versions, "not-a-version", "v1.36.8"))

	for _, provider := range []string{
		constants.CloudProviderHetzner, constants.CloudProviderAzure, constants.CloudProviderAWS,
		constants.CloudProviderBareMetal,
	} {
		assert.True(t, installsAnyUpstreamPatch(provider, false), provider)
	}
	assert.False(t, installsAnyUpstreamPatch(constants.CloudProviderAzure, true), "AKS")
	assert.False(t, installsAnyUpstreamPatch(constants.CloudProviderAWS, true), "EKS")
	assert.False(t, installsAnyUpstreamPatch(constants.CloudProviderBYOH, false))
	assert.False(t, installsAnyUpstreamPatch(constants.CloudProviderLocal, false), "k3d and k0s have their own builds")
}

// A failed login, from azidentity itself against a fake Entra ID : its first line doesn't say what
// failed, its error_description does.
func TestShortErrorOfAFailedAzureLogin(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/token") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error": "invalid_client", "error_description": "AADSTS7000215: Invalid ` +
				`client secret provided. Ensure the secret being sent in the request is the client secret ` +
				`value, not the client secret ID.\r\nTrace ID: 1f2e\r\nCorrelation ID: 3c4d", "error_codes": [7000215]}`))
			return
		}
		// The tenant's OpenID configuration, which MSAL reads before asking for a token.
		_, _ = fmt.Fprintf(w, `{"token_endpoint": "%[1]s/tenant/oauth2/v2.0/token",
			"authorization_endpoint": "%[1]s/tenant/oauth2/v2.0/authorize", "issuer": "%[1]s/tenant/v2.0"}`, server.URL)
	}))
	t.Cleanup(server.Close)

	credential, err := azidentity.NewClientSecretCredential("tenant", "client", "wrong", &azidentity.ClientSecretCredentialOptions{
		ClientOptions: azcore.ClientOptions{
			Cloud:     cloud.Configuration{ActiveDirectoryAuthorityHost: server.URL + "/"},
			Transport: server.Client(),
		},
		DisableInstanceDiscovery: true,
	})
	require.NoError(t, err)
	_, err = credential.GetToken(context.Background(), policy.TokenRequestOptions{
		Scopes: []string{"https://management.azure.com/.default"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "\n", "azidentity's error is many lines")
	assert.Equal(t, "AADSTS7000215: Invalid client secret provided. Ensure the secret being sent in the request "+
		"is the client secret value, not the client secret ID.", shortError(fmt.Errorf("listing AKS versions: %w", err)))

	assert.Equal(t, "dial tcp: lookup management.azure.com: no such host",
		shortError(errors.New("dial tcp: lookup management.azure.com: no such host\nmore")), "not a login failure")
}

// A state saved before ProviderVersionQuestions existed is read from the values : an EKS config
// has no control-plane block, so its region stands in.
func TestProviderVersionQuestionsAnswered(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  PromptedConfig
		want bool
	}{
		{"EKS, resumed", PromptedConfig{CloudProvider: constants.CloudProviderAWS, AWSEKS: true, AWSRegion: "eu-west-1"}, true},
		{"AWS self-managed, resumed", PromptedConfig{CloudProvider: constants.CloudProviderAWS, AWSCPInstanceType: "t4g.medium"}, true},
		{"AWS, saved before the provider", PromptedConfig{CloudProvider: constants.CloudProviderAWS}, false},
		{"Azure, saved before the provider", PromptedConfig{CloudProvider: constants.CloudProviderAzure}, false},
		{"BYOH without its release", PromptedConfig{CloudProvider: constants.CloudProviderBYOH}, false},
		{"Hetzner asks nothing first", PromptedConfig{CloudProvider: constants.CloudProviderHetzner}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, providerVersionQuestionsAnswered(&tc.cfg))
		})
	}
}

// After "Continue with upstream's versions", the version table gets the same failure without
// asking Azure or AWS again.
func TestAFailedListingIsntAskedAgain(t *testing.T) {
	cfg := &PromptedConfig{AzureTenantID: "t", AzureLocation: "westeurope", AWSRegion: "eu-west-1"}
	t.Cleanup(func() {
		delete(aksVersionsCache, aksVersionsKey(cfg))
		delete(eksVersionsCache, eksVersionsKey(cfg))
	})
	aksVersionsCache[aksVersionsKey(cfg)] = aksListing{err: errors.New("AADSTS7000215")}
	eksVersionsCache[eksVersionsKey(cfg)] = eksListing{err: errors.New("AccessDenied")}

	_, err := listAKSVersions(cfg)
	require.EqualError(t, err, "AADSTS7000215")
	_, err = listEKSVersions(cfg)
	require.EqualError(t, err, "AccessDenied")

	// The access step asks again, as the failure may have been a blip.
	forgetAKSFailure(cfg)
	forgetEKSFailure(cfg)
	assert.NotContains(t, aksVersionsCache, aksVersionsKey(cfg))
	assert.NotContains(t, eksVersionsCache, eksVersionsKey(cfg))
	aksVersionsCache[aksVersionsKey(cfg)] = aksListing{versions: []string{"v1.36.8"}}
	forgetAKSFailure(cfg)
	assert.Contains(t, aksVersionsCache, aksVersionsKey(cfg), "an answer that listed stays")

	cfg.AzureLocation, cfg.AWSRegion = "northeurope", "us-east-1"
	assert.NotContains(t, aksVersionsCache, aksVersionsKey(cfg), "other credentials or a region are asked")
	assert.NotContains(t, eksVersionsCache, eksVersionsKey(cfg))
}

// A resumed AKS config without its secrets.yaml asks the credentials again.
func TestMissingManagedAccess(t *testing.T) {
	aks := &PromptedConfig{
		AzureTenantID: "t", AzureSubscriptionID: "s", AzureClientID: "c", AzureClientSecret: "x",
		AzureLocation: "westeurope",
	}
	assert.False(t, missingAKSAccess(aks))
	aks.AzureClientSecret = ""
	assert.True(t, missingAKSAccess(aks), "secrets.yaml wasn't there")
}

// Nothing to offer is errNoK8sVersions, so the step asks the Ubuntu release or region again.
func TestPickK8sProfileWithNothingToOffer(t *testing.T) {
	prev := availableK8sVersionsFn
	t.Cleanup(func() { availableK8sVersionsFn = prev })
	availableK8sVersionsFn = func(context.Context, string, string, string) (parser.K8sVersions, error) {
		return parser.K8sVersions{
			Newest: map[string]string{}, EOL: map[string]string{},
			Unavailable: map[string]string{"1.37": "Platform9 has no 1.37 bundle for Ubuntu 26.04"},
		}, nil
	}
	_, err := pickK8sProfile(constants.CloudProviderBYOH, "", "26.04", "42.0.0", "", "v1.36.8", nil)
	require.ErrorIs(t, err, errNoK8sVersions)
	assert.Equal(t, "Ubuntu release", providerVersionQuestion(&PromptedConfig{CloudProvider: constants.CloudProviderBYOH}))
	assert.Equal(t, "region or control plane", providerVersionQuestion(&PromptedConfig{AzureAKS: true}))
	assert.True(t, retriesVersionQuestions(&PromptedConfig{CloudProvider: constants.CloudProviderBYOH}))
	assert.True(t, retriesVersionQuestions(&PromptedConfig{CloudProvider: constants.CloudProviderAWS, AWSEKS: true}))
	assert.False(t, retriesVersionQuestions(&PromptedConfig{CloudProvider: constants.CloudProviderAzure}),
		"self-managed : no answer changes it, so it doesn't loop")
	assert.False(t, retriesVersionQuestions(&PromptedConfig{CloudProvider: constants.CloudProviderHetzner}))
}
