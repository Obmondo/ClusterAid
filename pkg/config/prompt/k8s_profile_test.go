// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		{Name: "latest", Label: "Latest", Version: "v1.37.4", EOL: "2099-10-28", Note: "next upgrade is a new minor version"},
		{Name: "balanced", Label: "Balanced", Version: "v1.36.8", EOL: "2099-06-28", Note: "fixes only, until end of life"},
		{Name: "proven", Label: "Proven", Version: "v1.35.12", EOL: "2099-02-28", Note: "fixes only, until end of life"},
	}, got, "the newest three, never 1.38 or the end-of-life 1.34")
	assert.Equal(t, "balanced", defaultPickedProfile(got))
}

func TestBuildK8sProfiles_NearEOLAndUnknownEOL(t *testing.T) {
	versions := k0sVersions()
	versions.EOL["1.35"] = time.Now().Add(30 * 24 * time.Hour).Format(time.DateOnly)
	versions.EOL["1.37"] = ""

	got := buildK8sProfiles(versions)
	assert.Equal(t, "end of life in under 90 days", got[2].Note)
	assert.Equal(t, "", got[0].EOL)
	assert.Contains(t, renderK8sProfileTable(got), "not known yet")
}

func TestBuildK8sProfiles_OneMinor(t *testing.T) {
	got := buildK8sProfiles(parser.K8sVersions{Newest: map[string]string{"1.36": "v1.36.8"}})
	assert.Len(t, got, 1)
	assert.Equal(t, "latest", defaultPickedProfile(got), "the only row is the default")

	assert.Empty(t, buildK8sProfiles(parser.K8sVersions{}))
	assert.Empty(t, defaultPickedProfile(nil))
}

func TestProfileForVersion(t *testing.T) {
	profiles := buildK8sProfiles(k0sVersions())
	assert.Equal(t, "balanced", profileForVersion(profiles, "v1.36.0"), "matches on the minor")
	assert.Equal(t, "latest", profileForVersion(profiles, "v1.37.9"))
	assert.Empty(t, profileForVersion(profiles, "v1.38.1"), "not offered")
	assert.Empty(t, profileForVersion(profiles, ""))
}

func TestHuhOptionsForProfiles_DefaultFirst(t *testing.T) {
	options := huhOptionsForProfiles(buildK8sProfiles(k0sVersions()))
	assert.Equal(t, "balanced", options[0].Value)
	assert.Equal(t, "Balanced   (v1.36.8)", options[0].Key)
	assert.Equal(t, "latest", options[1].Value)
}

func TestRenderK8sProfileTable(t *testing.T) {
	table := renderK8sProfileTable(buildK8sProfiles(k0sVersions()))
	assert.Contains(t, table, "Balanced ★")
	assert.Contains(t, table, "v1.37.4")
	for _, line := range splitLines(table) {
		assert.LessOrEqual(t, len([]rune(line)), 78, "fits an 80-column terminal, indented by 2")
	}
}

func TestRenderUnavailableK8sMinors(t *testing.T) {
	assert.Contains(t, renderUnavailableK8sMinors(k0sVersions()),
		"1.38 isn't offered : k0s hasn't released 1.38 yet.")
	assert.Empty(t, renderUnavailableK8sMinors(parser.K8sVersions{}))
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

// The auto-detected version isn't a pick : prefilled, the picker would start on its row, Latest
// once upstream is a minor ahead of the provider, instead of Balanced.
func TestDefaultPromptedConfigLeavesTheK8sVersionToThePicker(t *testing.T) {
	cfg := defaultPromptedConfig(&autoDetectedConfig{K8sVersion: "v1.37.4"})
	assert.Empty(t, cfg.K8sVersion)

	profiles := buildK8sProfiles(k0sVersions())
	assert.Empty(t, profileForVersion(profiles, cfg.K8sVersion), "so the picker starts on Balanced")
}

func TestAKSVersionFor(t *testing.T) {
	versions := []string{"v1.37.1", "v1.37.0", "v1.36.5"}
	assert.Equal(t, "v1.37.0", aksVersionFor(versions, "v1.37.0"), "one of AKS's is kept")
	assert.Equal(t, "v1.36.5", aksVersionFor(versions, "v1.36.8"), "upstream's patch moves to AKS's newest of the minor")
	assert.Equal(t, "v1.37.1", aksVersionFor(versions, "v1.35.12"), "a minor AKS doesn't have moves to its newest")
}
