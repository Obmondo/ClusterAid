// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/cloud/aws"
	"github.com/Obmondo/clusteraid/pkg/compatibility"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// stubAvailableK8sVersions makes checkProviderK8sVersion see versions, without asking upstream.
func stubAvailableK8sVersions(t *testing.T, versions K8sVersions) {
	t.Helper()
	prev := availableK8sVersionsFn
	t.Cleanup(func() { availableK8sVersionsFn = prev })
	availableK8sVersionsFn = func(context.Context, string, string) (K8sVersions, error) {
		return versions, nil
	}
}

// stubUpstream is upstream on 2026-12-21 : 1.38.0 out five days, 1.34 past its end of life.
func stubUpstream(t *testing.T, offline bool) {
	t.Helper()
	resetNowFn(t)
	resetLifecyclesFn(t)
	resetLatestStableK8sReleaseFn(t)
	prevStable := stableMinorK8sReleaseFn
	t.Cleanup(func() { stableMinorK8sReleaseFn = prevStable })

	nowFn = func() time.Time { return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC) }
	// The built-in data predates 1.38.
	lifecyclesFn = func() (map[string]k8sLifecycle, error) {
		return map[string]k8sLifecycle{
			"1.37": {Cycle: "1.37", EOL: "2027-10-28", Latest: "1.37.4"},
			"1.36": {Cycle: "1.36", EOL: "2027-06-28", Latest: "1.36.8"},
			"1.35": {Cycle: "1.35", EOL: "2027-02-28", Latest: "1.35.12"},
			"1.34": {Cycle: "1.34", EOL: "2026-10-27", Latest: "1.34.13"},
		}, nil
	}
	stubCAPIK8sSupport(t, "v1.37")
	stubBYOHBundles(t, []string{"v1.37.5", "v1.36.9", "v1.35.13"}, nil)
	upstream := map[int]string{38: "v1.38.0", 37: "v1.37.5", 36: "v1.36.9", 35: "v1.35.13"}
	latestStableK8sReleaseFn = func() (string, error) {
		if offline {
			return "", errors.New("offline")
		}
		return "v1.38.0", nil
	}
	stableMinorK8sReleaseFn = func(minor int) (string, error) {
		if offline {
			return "", errors.New("offline")
		}
		return upstream[minor], nil
	}
}

// stubCAPIK8sSupport makes the Cluster API cap maxKubernetes, with kube-prometheus up to 1.37, so a
// refresh of the built-in compatibility data doesn't change what these tests see.
func stubCAPIK8sSupport(t *testing.T, maxKubernetes string) {
	t.Helper()
	prev := compatibilityFn
	t.Cleanup(func() { compatibilityFn = prev })
	compatibilityFn = func() (compatibility.File, error) {
		return compatibility.File{
			KubeAid:    compatibility.KubeAid{Release: "42.0.0", ClusterAPI: "v1.13.8"},
			ClusterAPI: []compatibility.ClusterAPIRow{{From: "v1.13.0", Kubernetes: maxKubernetes}},
			KubePrometheus: map[string][]string{
				"v0.18.0": {"v1.33", "v1.34", "v1.35", "v1.36"},
				"v0.19.0": {"v1.35", "v1.36", "v1.37"},
			},
		}, nil
	}
}

// stubBYOHBundles makes Platform9's BYOH bundles bundles, or the registry answer err.
func stubBYOHBundles(t *testing.T, bundles []string, err error) {
	t.Helper()
	prev := byohBundleVersionsFn
	t.Cleanup(func() { byohBundleVersionsFn = prev })
	byohBundleVersionsFn = func(context.Context, string) ([]string, error) { return bundles, err }
}

func stubK0sReleases(t *testing.T, released map[string]bool, err error) {
	t.Helper()
	prev := k0sNewestReleaseFn
	t.Cleanup(func() { k0sNewestReleaseFn = prev })
	k0sNewestReleaseFn = func(_ context.Context, k8sVersion string) (string, bool, error) {
		if err != nil {
			return "", false, err
		}
		v := k8sVersionParts(k8sVersion)
		for patch := v[2]; patch >= 1; patch-- {
			candidate := fmt.Sprintf("v%d.%d.%d", v[0], v[1], patch)
			if released[candidate] {
				return candidate, true, nil
			}
		}
		return "", false, nil
	}
}

func k8sVersionParts(k8sVersion string) [3]int {
	var v [3]int
	_, _ = fmt.Sscanf(k8sVersion, "v%d.%d.%d", &v[0], &v[1], &v[2])
	return v
}

func TestAvailableK8sVersions(t *testing.T) {
	ctx := context.Background()

	t.Run("Cluster API providers stop at the Cluster API maximum", func(t *testing.T) {
		stubUpstream(t, false)
		for _, provider := range []string{
			constants.CloudProviderHetzner, constants.CloudProviderAWS,
			constants.CloudProviderAzure, constants.CloudProviderBYOH,
		} {
			got, err := AvailableK8sVersions(ctx, provider, "", "")
			require.NoError(t, err)
			assert.Equal(t, []string{"1.37", "1.36", "1.35"}, got.Minors(), provider)
			assert.Equal(t, "v1.37.5", got.Newest["1.37"], "upstream's patch, out the same day")
			assert.Contains(t, got.Unavailable["1.38"], "Cluster API supports Kubernetes up to v1.37")
			assert.Equal(t, "", got.EOL["1.38"], "no end-of-life data yet")
			assert.False(t, got.Offline)
		}
	})

	t.Run("the Cluster API cap follows the built-in data", func(t *testing.T) {
		stubUpstream(t, false)
		stubCAPIK8sSupport(t, "v1.36")
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderHetzner, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"1.36", "1.35"}, got.Minors())
		assert.Contains(t, got.Unavailable["1.37"], "Cluster API supports Kubernetes up to v1.36")
	})

	t.Run("BYOH keeps the patches Platform9 has a bundle for", func(t *testing.T) {
		stubUpstream(t, false)
		stubBYOHBundles(t, []string{"v1.36.7", "v1.36.5", "v1.35.11", "v1.35.6"}, nil)
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderBYOH, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"1.36", "1.35"}, got.Minors())
		assert.Equal(t, "v1.36.7", got.Newest["1.36"], "the newest patch with a bundle")
		assert.Equal(t, "v1.35.11", got.Newest["1.35"])
		assert.Equal(t, "Platform9 has no BYOH bundle for 1.37 yet", got.Unavailable["1.37"])
	})

	t.Run("BYOH keeps the bundles of the hosts' Ubuntu release", func(t *testing.T) {
		stubUpstream(t, false)
		asked := ""
		prev := byohBundleVersionsFn
		t.Cleanup(func() { byohBundleVersionsFn = prev })
		byohBundleVersionsFn = func(_ context.Context, osVersion string) ([]string, error) {
			asked = osVersion
			return []string{"v1.36.5", "v1.35.6"}, nil
		}
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderBYOH, "", "22.04")
		require.NoError(t, err)
		assert.Equal(t, "22.04", asked)
		assert.Equal(t, "v1.36.5", got.Newest["1.36"])
		assert.Equal(t, "Platform9 has no BYOH bundle for 1.37 on Ubuntu 22.04 yet", got.Unavailable["1.37"])
	})

	t.Run("BYOH keeps upstream's versions when the registry can't be reached", func(t *testing.T) {
		stubUpstream(t, false)
		stubBYOHBundles(t, nil, errors.New("timeout"))
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderBYOH, "", "")
		require.NoError(t, err)
		assert.Equal(t, "v1.37.5", got.Newest["1.37"], "the BYOH step and validation check the bundle")
	})

	t.Run("the provider check leaves BYOH's bundles to validation", func(t *testing.T) {
		stubUpstream(t, false)
		stubBYOHBundles(t, []string{"v1.36.7"}, nil)
		got, err := availableK8sVersionsFn(ctx, constants.CloudProviderBYOH, "")
		require.NoError(t, err)
		assert.Equal(t, "v1.37.5", got.Newest["1.37"], "validation knows the Ubuntu release, and installKubernetes")
	})

	t.Run("bare metal stops at KubeOne's maximum", func(t *testing.T) {
		stubUpstream(t, false)
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderBareMetal, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"1.36", "1.35"}, got.Minors())
		assert.Equal(t, []string{"1.38", "1.37"}, got.UnavailableMinors())
	})

	t.Run("k0s runs what k0s has released", func(t *testing.T) {
		stubUpstream(t, false)
		stubK0sReleases(t, map[string]bool{"v1.37.4": true, "v1.36.8": true, "v1.35.13": true}, nil)
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderLocal, constants.LocalDistributionK0s, "")
		require.NoError(t, err)
		assert.Equal(t, []string{"1.37", "1.36", "1.35"}, got.Minors())
		assert.Equal(t, "v1.37.4", got.Newest["1.37"], "k0s hasn't released 1.37.5")
		assert.Equal(t, "v1.35.13", got.Newest["1.35"])
		assert.Equal(t, "k0s hasn't released 1.38 yet, and no kube-prometheus release supports 1.38 yet", got.Unavailable["1.38"])
	})

	t.Run("k0s offline keeps upstream's versions, without a .0", func(t *testing.T) {
		stubUpstream(t, false)
		stubK0sReleases(t, nil, errors.New("GitHub answered 429"))
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderLocal, constants.LocalDistributionK0s, "")
		require.NoError(t, err)
		assert.True(t, got.Offline)
		assert.Equal(t, "v1.37.5", got.Newest["1.37"])
		assert.Equal(t, "k0s releases each minor version from .1 since 1.31, and no kube-prometheus release supports 1.38 yet", got.Unavailable["1.38"])
	})

	t.Run("k3d runs the K3s images built in", func(t *testing.T) {
		stubUpstream(t, false)
		prev := builtInK3sImagesFn
		t.Cleanup(func() { builtInK3sImagesFn = prev })
		builtInK3sImagesFn = func() (map[string]K3sImage, error) {
			return map[string]K3sImage{
				"1.37": {K8sVersion: "v1.37.4"},
				"1.36": {K8sVersion: "v1.36.8"},
				"1.35": {K8sVersion: "v1.35.12"},
			}, nil
		}
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderLocal, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"1.37", "1.36", "1.35"}, got.Minors())
		assert.Equal(t, "v1.37.4", got.Newest["1.37"])
		assert.Equal(t, "this clusteraid has no K3s 1.38 image yet, as K3s had none when it was built, and no kube-prometheus release supports 1.38 yet", got.Unavailable["1.38"])
	})

	t.Run("a minor version without kube-prometheus isn't offered", func(t *testing.T) {
		stubUpstream(t, false)
		prev := builtInK3sImagesFn
		t.Cleanup(func() { builtInK3sImagesFn = prev })
		// The weekly refresh has added a 1.38 K3s image, but no kube-prometheus supports 1.38.
		builtInK3sImagesFn = func() (map[string]K3sImage, error) {
			return map[string]K3sImage{
				"1.38": {K8sVersion: "v1.38.1"},
				"1.37": {K8sVersion: "v1.37.4"},
				"1.36": {K8sVersion: "v1.36.8"},
				"1.35": {K8sVersion: "v1.35.12"},
			}, nil
		}
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderLocal, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"1.37", "1.36", "1.35"}, got.Minors())
		assert.Equal(t, "no kube-prometheus release supports 1.38 yet", got.Unavailable["1.38"])
	})

	t.Run("one failed upstream fetch leaves the other minor versions and k0s's check", func(t *testing.T) {
		stubUpstream(t, false)
		stableMinorK8sReleaseFn = func(minor int) (string, error) {
			if minor == 36 {
				return "", errors.New("timeout")
			}
			return map[int]string{38: "v1.38.0", 37: "v1.37.5", 35: "v1.35.13"}[minor], nil
		}
		stubK0sReleases(t, map[string]bool{"v1.37.4": true, "v1.36.8": true, "v1.35.13": true}, nil)
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderLocal, constants.LocalDistributionK0s, "")
		require.NoError(t, err)
		assert.True(t, got.Offline, "1.36 is the built-in patch")
		assert.Equal(t, "v1.35.13", got.Newest["1.35"], "still fetched after 1.36 failed")
		assert.Equal(t, "v1.36.8", got.Newest["1.36"])
		assert.Equal(t, "k0s hasn't released 1.38 yet, and no kube-prometheus release supports 1.38 yet", got.Unavailable["1.38"],
			"k0s was still asked")
	})

	t.Run("a minor version with no patch found still stops at the Cluster API maximum", func(t *testing.T) {
		stubUpstream(t, false)
		// stable-1.38.txt fails, and the end-of-life data has no 1.38 yet.
		stableMinorK8sReleaseFn = func(minor int) (string, error) {
			if minor == 38 {
				return "", errors.New("timeout")
			}
			return map[int]string{37: "v1.37.5", 36: "v1.36.9", 35: "v1.35.13"}[minor], nil
		}
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderAWS, "", "")
		require.NoError(t, err)
		assert.Contains(t, got.Unavailable["1.38"], "Cluster API supports Kubernetes up to v1.37")

		stubAvailableK8sVersions(t, got)
		err = checkProviderK8sVersion(ctx, constants.CloudProviderAWS, "", "v1.38.0")
		require.ErrorContains(t, err, "Cluster API supports Kubernetes up to v1.37")
	})

	t.Run("upstream unreachable still asks k0s", func(t *testing.T) {
		stubUpstream(t, true)
		// The built-in data has 1.37.4, but k0s has only released 1.37.3 so far.
		stubK0sReleases(t, map[string]bool{"v1.37.3": true, "v1.36.8": true, "v1.35.12": true}, nil)
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderLocal, constants.LocalDistributionK0s, "")
		require.NoError(t, err)
		assert.True(t, got.Offline)
		assert.Equal(t, "v1.37.3", got.Newest["1.37"])
	})

	t.Run("offline falls back to the built-in data", func(t *testing.T) {
		stubUpstream(t, true)
		got, err := AvailableK8sVersions(ctx, constants.CloudProviderHetzner, "", "")
		require.NoError(t, err)
		assert.True(t, got.Offline)
		assert.Equal(t, []string{"1.37", "1.36", "1.35"}, got.Minors())
		assert.Equal(t, "v1.37.4", got.Newest["1.37"])
		assert.Empty(t, got.Unavailable, "1.38 isn't known offline")
	})
}

func TestK8sVersionsPastEOL(t *testing.T) {
	resetNowFn(t)
	nowFn = func() time.Time { return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC) }
	versions := K8sVersions{EOL: map[string]string{"1.34": "2026-10-27", "1.35": "2027-02-28", "1.38": ""}}
	assert.True(t, versions.PastEOL("1.34"))
	assert.False(t, versions.PastEOL("1.35"))
	assert.False(t, versions.PastEOL("1.38"), "unknown isn't past")
}

func TestCheckProviderK8sVersion(t *testing.T) {
	ctx := context.Background()
	k0sVersions := K8sVersions{
		Newest:      map[string]string{"1.37": "v1.37.4", "1.36": "v1.36.8"},
		Unavailable: map[string]string{"1.38": "k0s hasn't released 1.38 yet"},
	}

	cases := []struct {
		name     string
		versions K8sVersions
		version  string
		wantErr  string
		printed  string
	}{
		{name: "released", versions: k0sVersions, version: "v1.37.4"},
		{name: "older patch", versions: k0sVersions, version: "v1.36.2"},
		{
			name: "minor not released by the provider", versions: k0sVersions, version: "v1.38.1",
			wantErr: "local-k0s can't run Kubernetes v1.38.1 : k0s hasn't released 1.38 yet. The newest it has is v1.37.4.",
		},
		{
			name: "patch not released by the provider", versions: k0sVersions, version: "v1.37.5",
			wantErr: "local-k0s has no Kubernetes v1.37.5 yet : the newest 1.37 patch it has is v1.37.4. " +
				"Set cluster.k8sVersion to v1.37.4",
		},
		{
			name: "a stale minor version only warns", version: "v1.37.5",
			versions: K8sVersions{
				Newest: map[string]string{"1.37": "v1.37.4"}, Offline: true, Stale: map[string]bool{"1.37": true},
			},
			printed: "local-k0s has no Kubernetes v1.37.5 yet",
		},
		{
			name: "another minor version's failed fetch doesn't make this one a warning", version: "v1.37.5",
			versions: K8sVersions{
				Newest: map[string]string{"1.37": "v1.37.4", "1.36": "v1.36.8"}, Offline: true,
				Stale: map[string]bool{"1.36": true},
			},
			wantErr: "local-k0s has no Kubernetes v1.37.5 yet : the newest 1.37 patch it has is v1.37.4. " +
				"Set cluster.k8sVersion to v1.37.4",
		},
		{name: "minor it doesn't know is left to the other checks", versions: k0sVersions, version: "v1.33.2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubAvailableK8sVersions(t, tc.versions)
			printed := captureOperatorOutput(t)
			err := checkProviderK8sVersion(ctx, constants.CloudProviderLocal, constants.LocalDistributionK0s, tc.version)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.printed != "" {
				assert.Contains(t, printed.String(), tc.printed)
			}
		})
	}
}

func TestProviderK8sVersionCheckIsGated(t *testing.T) {
	prev := CheckProviderK8sVersion
	t.Cleanup(func() { CheckProviderK8sVersion = prev })
	asked := false
	prevFn := availableK8sVersionsFn
	t.Cleanup(func() { availableK8sVersionsFn = prevFn })
	availableK8sVersionsFn = func(context.Context, string, string) (K8sVersions, error) {
		asked = true
		return K8sVersions{Unavailable: map[string]string{"1.38": "not yet"}}, nil
	}

	CheckProviderK8sVersion = false
	require.NoError(t, providerK8sVersionCheck(context.Background(), "v1.38.1"),
		"commands on an existing cluster aren't refused")
	assert.False(t, asked, "and make no network calls")

	CheckProviderK8sVersion = true
	require.Error(t, providerK8sVersionCheck(context.Background(), "v1.38.1"))
	assert.True(t, asked)
}

func TestFetchK8sLifecycles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"cycle":"1.38","eol":"2028-02-28","latest":"1.38.0","support":"2027-12-28"}]`)
	}))
	t.Cleanup(server.Close)
	prev := k8sEOLURL
	t.Cleanup(func() { k8sEOLURL = prev })
	k8sEOLURL = server.URL

	got, err := fetchK8sLifecycles()
	require.NoError(t, err)
	assert.Equal(t, "2028-02-28", got["1.38"].EOL)

	k8sEOLURL = "http://127.0.0.1:1/"
	_, err = fetchK8sLifecycles()
	require.Error(t, err)
}

func TestCheckAKSK8sVersion(t *testing.T) {
	ctx := context.Background()
	prevConfig := config.ParsedGeneralConfig
	t.Cleanup(func() { config.ParsedGeneralConfig = prevConfig })
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Cloud.Azure = &config.AzureConfig{Location: "westeurope", AKS: true}

	stub := func(versions []string, err error) {
		prev := listAKSVersionsFn
		t.Cleanup(func() { listAKSVersionsFn = prev })
		listAKSVersionsFn = func(context.Context, string) ([]string, error) { return versions, err }
	}

	stub([]string{"v1.37.1", "v1.36.5"}, nil)
	require.NoError(t, checkAKSK8sVersion(ctx, "v1.37.1"))
	require.EqualError(t, checkAKSK8sVersion(ctx, "v1.37.4"),
		"AKS has no Kubernetes v1.37.4 in westeurope. It has v1.37.1, v1.36.5")
	require.EqualError(t, checkAKSK8sVersion(ctx, "v1.35.9"),
		"AKS has no Kubernetes v1.35.9 in westeurope. It has v1.37.1, v1.36.5", "a minor AKS doesn't have")
	require.EqualError(t, checkAKSK8sVersion(ctx, "v1.36.2"),
		"AKS has no Kubernetes v1.36.2 in westeurope. It has v1.37.1, v1.36.5",
		"an older patch too : bootstrap and config check are where a cluster is created, and AKS would refuse it")

	stub(nil, errors.New("timeout"))
	printed := captureOperatorOutput(t)
	require.NoError(t, checkAKSK8sVersion(ctx, "v1.37.4"), "AKS unreachable only warns")
	assert.Contains(t, printed.String(), "Couldn't check that AKS has Kubernetes v1.37.4 in westeurope")
}

func TestAKSK8sVersions(t *testing.T) {
	stubUpstream(t, false)
	versions, err := AvailableK8sVersions(context.Background(), constants.CloudProviderAzure, "", "")
	require.NoError(t, err)

	got := AKSK8sVersions(versions, []string{"v1.37.2", "v1.37.1", "v1.36.6"}, "uaenorth")
	assert.Equal(t, []string{"1.37", "1.36"}, got.Minors())
	assert.Equal(t, "v1.37.2", got.Newest["1.37"], "AKS's newest patch, not upstream's v1.37.5")
	assert.Equal(t, "v1.36.6", got.Newest["1.36"])
	assert.Equal(t, "AKS has no 1.35 in uaenorth any more", got.Unavailable["1.35"], "dropped, as it has 1.36")
	assert.Contains(t, got.Unavailable["1.38"], "Cluster API supports Kubernetes up to v1.37", "other reasons stay")
}

func TestCheckEKSK8sVersion(t *testing.T) {
	ctx := context.Background()
	prevConfig := config.ParsedGeneralConfig
	t.Cleanup(func() { config.ParsedGeneralConfig = prevConfig })
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Cloud.AWS = &config.AWSConfig{Region: "eu-west-1", EKS: true}

	stub := func(versions []aws.EKSVersion, err error) {
		prev := listEKSVersionsFn
		t.Cleanup(func() { listEKSVersionsFn = prev })
		listEKSVersionsFn = func(context.Context) ([]aws.EKSVersion, error) { return versions, err }
	}

	stub([]aws.EKSVersion{{Minor: "1.36"}, {Minor: "1.35"}}, nil)
	require.NoError(t, checkEKSK8sVersion(ctx, "v1.36.2"), "EKS picks the patch")
	require.EqualError(t, checkEKSK8sVersion(ctx, "v1.37.1"),
		"EKS has no Kubernetes 1.37 in eu-west-1 on standard support. It has 1.36, 1.35")

	stub(nil, errors.New("AccessDenied"))
	printed := captureOperatorOutput(t)
	require.NoError(t, checkEKSK8sVersion(ctx, "v1.37.1"), "AWS unreachable only warns")
	assert.Contains(t, printed.String(), "Couldn't check that EKS has Kubernetes v1.37.1 in eu-west-1")
}

func TestEKSK8sVersions(t *testing.T) {
	stubUpstream(t, false)
	versions, err := AvailableK8sVersions(context.Background(), constants.CloudProviderAWS, "", "")
	require.NoError(t, err)

	got := EKSK8sVersions(versions, []aws.EKSVersion{
		{Minor: "1.36", EndOfStandardSupport: "2099-08-02"}, {Minor: "1.35", EndOfStandardSupport: "2000-01-01"},
	}, "eu-west-1")
	assert.Equal(t, []string{"1.36", "1.35"}, got.Minors())
	assert.Equal(t, versions.EOL["1.36"], got.EOL["1.36"], "upstream's, earlier : bootstrap refuses by it")
	assert.Equal(t, "2000-01-01", got.EOL["1.35"], "EKS's, when it's earlier")
	assert.Equal(t, "EKS has no 1.37 in eu-west-1 yet", got.Unavailable["1.37"])
	assert.Contains(t, got.Unavailable["1.38"], "Cluster API supports Kubernetes up to v1.37", "other reasons stay")
	assert.Contains(t, got.Unavailable["1.38"], ", and EKS has no 1.38 in eu-west-1 yet", "and EKS's is added")
}

// config check, bootstrap and upgrade check the version before validation checks the Azure block.
func TestListAKSVersionsWithoutAzureSecrets(t *testing.T) {
	prev := config.ParsedSecretsConfig
	t.Cleanup(func() { config.ParsedSecretsConfig = prev })
	config.ParsedSecretsConfig = &config.SecretsConfig{}

	_, err := listAKSVersionsFn(context.Background(), "westeurope")
	require.EqualError(t, err, "secrets.yaml has no Azure credentials", "an error, not a panic")
}

// Upstream couldn't say 1.37's newest patch, and the built-in copy is behind k0s : k0s's releases
// are searched past it.
func TestK0sSearchesPastAStalePatch(t *testing.T) {
	ctx := context.Background()
	stubUpstream(t, false)
	stableMinorK8sReleaseFn = func(minor int) (string, error) {
		if minor == 37 {
			return "", errors.New("timeout")
		}
		return map[int]string{38: "v1.38.0", 36: "v1.36.9", 35: "v1.35.13"}[minor], nil
	}
	// The built-in copy says v1.37.4; k0s has released v1.37.6.
	stubK0sReleases(t, map[string]bool{"v1.37.6": true, "v1.36.9": true, "v1.35.13": true}, nil)

	got, err := AvailableK8sVersions(ctx, constants.CloudProviderLocal, constants.LocalDistributionK0s, "")
	require.NoError(t, err)
	assert.Equal(t, "v1.37.6", got.Newest["1.37"])
	assert.False(t, got.Stale["1.37"], "k0s's releases were checked live")
}

// quay down : BYOH's rows are upstream's, and the table says so.
func TestBYOHRegistryDownIsNoted(t *testing.T) {
	stubUpstream(t, false)
	stubBYOHBundles(t, nil, errors.New("timeout"))
	got, err := AvailableK8sVersions(context.Background(), constants.CloudProviderBYOH, "", "24.04")
	require.NoError(t, err)
	require.Len(t, got.Notes, 1)
	assert.Contains(t, got.Notes[0], "Couldn't list Platform9's BYOH bundles (timeout)")
}

func TestK8sVersionsNearEOL(t *testing.T) {
	resetNowFn(t)
	nowFn = func() time.Time { return time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) }
	v := K8sVersions{EOL: map[string]string{"1.35": "2027-02-28", "1.36": "2027-06-28", "1.34": "2026-10-27", "1.38": ""}}
	assert.True(t, v.NearEOL("1.35"), "exactly 90 days away, like the end-of-life warning")
	assert.False(t, v.NearEOL("1.36"))
	assert.False(t, v.NearEOL("1.34"), "already past it")
	assert.False(t, v.NearEOL("1.38"), "unknown")
}

// KubeAid releases more often than clusteraid, so a newer one mustn't block a cluster.
func TestWarnNewerKubeAid(t *testing.T) {
	ctx := context.Background()
	prevCheck, prevFn, prevOutput := CheckProviderK8sVersion, compatibilityFn, operatorOutput
	t.Cleanup(func() { CheckProviderK8sVersion, compatibilityFn, operatorOutput = prevCheck, prevFn, prevOutput })
	compatibilityFn = func() (compatibility.File, error) {
		return compatibility.File{KubeAid: compatibility.KubeAid{Release: "42.0.0", ClusterAPI: "v1.13.8"}}, nil
	}
	warned := func(url, version string) string {
		var out bytes.Buffer
		operatorOutput = &out
		require.NoError(t, validateKubeAidForkVersion(ctx, config.KubeAidForkConfig{URL: url, Version: version},
			constants.CloudProviderHetzner))
		return out.String()
	}
	const obmondo, fork = "git@github.com:Obmondo/KubeAid.git", "git@github.com:acme/KubeAid.git"

	CheckProviderK8sVersion = true
	for _, version := range []string{"43.0.0", "42.0.1"} {
		assert.Contains(t, warned(obmondo, version),
			"KubeAid "+version+" is newer than 42.0.0, the release this clusteraid is built and tested against")
	}
	for _, version := range []string{"42.0.0", "39.0.1", "v41.2.0", "main", "kd-32.9.1", "43.0.0-rc1"} {
		assert.Empty(t, warned(obmondo, version), version)
	}
	assert.Empty(t, warned(fork, "43.0.0"), "a fork's tags aren't KubeAid's releases")

	CheckProviderK8sVersion = false
	assert.Empty(t, warned(obmondo, "43.0.0"), "other commands act on a cluster that already runs")
}

// The first fixes come with .1, so a minor version isn't offered while only its .0 is out.
func TestHoldBackFirstReleases(t *testing.T) {
	versions := func(newest, upstream map[string]string) K8sVersions {
		return K8sVersions{
			Newest: newest, Upstream: upstream, Unavailable: map[string]string{},
			EOL: map[string]string{"1.34": "2001-10-27"},
		}
	}
	supported := func() map[string]string {
		return map[string]string{"1.38": "v1.38.0", "1.37": "v1.37.4", "1.36": "v1.36.8"}
	}

	t.Run("only .0 is out", func(t *testing.T) {
		v := versions(supported(), map[string]string{"1.38": "v1.38.0"})
		v.HoldBackFirstReleases("")
		assert.Equal(t, []string{"1.37", "1.36"}, v.Minors())
		assert.Equal(t, []string{"only 1.38.0 is out, without the first fixes, which come with 1.38.1"},
			v.UnavailableReasons("1.38"))
	})
	t.Run("the provider only has .0", func(t *testing.T) {
		v := versions(supported(), map[string]string{"1.38": "v1.38.2"})
		v.HoldBackFirstReleases("")
		assert.Equal(t, []string{"the newest 1.38 it has is 1.38.0, without the first fixes, which come with 1.38.1"},
			v.UnavailableReasons("1.38"))
	})
	t.Run("1.38.1 is out", func(t *testing.T) {
		v := versions(map[string]string{"1.38": "v1.38.1", "1.37": "v1.37.4"}, map[string]string{"1.38": "v1.38.1"})
		v.HoldBackFirstReleases("")
		assert.Equal(t, []string{"1.38", "1.37"}, v.Minors())
		assert.Empty(t, v.Unavailable)
	})
	t.Run("the config already runs it", func(t *testing.T) {
		v := versions(supported(), map[string]string{"1.38": "v1.38.0"})
		v.HoldBackFirstReleases("v1.38.0")
		assert.Equal(t, []string{"1.38", "1.37", "1.36"}, v.Minors(), "never offers a cluster only a downgrade")
	})
	t.Run("nothing else is supported", func(t *testing.T) {
		v := versions(map[string]string{"1.38": "v1.38.0", "1.34": "v1.34.13"}, nil)
		v.HoldBackFirstReleases("")
		assert.Contains(t, v.Newest, "1.38")
	})
	t.Run("next to the other reasons", func(t *testing.T) {
		v := versions(map[string]string{"1.37": "v1.37.4"}, map[string]string{"1.38": "v1.38.0"})
		v.Unavailable["1.38"] = "k0s hasn't released 1.38 yet, and no kube-prometheus release supports 1.38 yet"
		v.HoldBackFirstReleases("")
		assert.Equal(t, []string{
			"only 1.38.0 is out, without the first fixes, which come with 1.38.1",
			"k0s hasn't released 1.38 yet", "no kube-prometheus release supports 1.38 yet",
		}, v.UnavailableReasons("1.38"))
	})
	assert.Nil(t, K8sVersions{}.UnavailableReasons("1.38"))
}

// CAPH limits Kubernetes below Cluster API's own ; CAPA and CAPZ follow Cluster API.
func TestInfrastructureProviderCap(t *testing.T) {
	ctx := context.Background()
	stubUpstream(t, false)
	prev := compatibilityFn
	t.Cleanup(func() { compatibilityFn = prev })
	compatibilityFn = func() (compatibility.File, error) {
		return compatibility.File{
			KubeAid: compatibility.KubeAid{
				Release: "42.0.0", ClusterAPI: "v1.13.8",
				Providers: map[string]string{"caph": "v1.1.14", "capa": "v2.13.1", "capz": "v1.26.2"},
			},
			ClusterAPI: []compatibility.ClusterAPIRow{{From: "v1.13.0", Kubernetes: "v1.37"}},
			Providers:  map[string][]compatibility.ClusterAPIRow{"caph": {{From: "v1.1.0", Kubernetes: "v1.36"}}},
			KubePrometheus: map[string][]string{
				"v0.18.0": {"v1.35", "v1.36"}, "v0.19.0": {"v1.35", "v1.36", "v1.37"},
			},
		}, nil
	}

	hetzner, err := AvailableK8sVersions(ctx, constants.CloudProviderHetzner, "", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"1.36", "1.35"}, hetzner.Minors())
	assert.Equal(t, "KubeAid's CAPH v1.1.14 supports Kubernetes up to v1.36", hetzner.Unavailable["1.37"])
	assert.Contains(t, hetzner.Unavailable["1.38"], "Cluster API supports Kubernetes up to v1.37, and KubeAid's CAPH")

	aws, err := AvailableK8sVersions(ctx, constants.CloudProviderAWS, "", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"1.37", "1.36", "1.35"}, aws.Minors(), "CAPA follows Cluster API")
}

// config check doesn't clone another KubeAid, so it says the caps weren't checked rather than pass.
func TestWarnUncheckedKubeAid(t *testing.T) {
	prev := config.ParsedGeneralConfig
	t.Cleanup(func() { config.ParsedGeneralConfig = prev })
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	file, err := compatibility.Load()
	require.NoError(t, err)

	config.ParsedGeneralConfig.Forks.KubeaidFork.Version = "39.0.0"
	printed := captureOperatorOutput(t)
	warnUncheckedKubeAid(context.Background(), constants.CloudProviderHetzner)
	assert.Contains(t, printed.String(), "forks.kubeaid.version is KubeAid 39.0.0, not "+file.KubeAid.Release)
	assert.Contains(t, printed.String(), "cluster bootstrap and cluster upgrade check them against its clone")

	printed.Reset()
	warnUncheckedKubeAid(context.Background(), constants.CloudProviderLocal)
	assert.Empty(t, printed.String(), "local runs no Cluster API")

	config.ParsedGeneralConfig.Forks.KubeaidFork.Version = file.KubeAid.Release
	warnUncheckedKubeAid(context.Background(), constants.CloudProviderHetzner)
	assert.Empty(t, printed.String(), "the built-in KubeAid's caps are checked")

	config.ParsedGeneralConfig.Forks.KubeaidFork.URL = "https://github.com/acme/KubeAid.git"
	warnUncheckedKubeAid(context.Background(), constants.CloudProviderHetzner)
	assert.Contains(t, printed.String(), "forks.kubeaid.url is a fork, https://github.com/acme/KubeAid.git, at "+
		file.KubeAid.Release, "a fork with the same tag may pin others")
}

// Bootstrap and upgrade check another KubeAid against its clone : only config check, which
// doesn't clone it, says it wasn't checked.
func TestUncheckedKubeAidWarnsOnlyInConfigCheck(t *testing.T) {
	prevGeneral, prevProvider := config.ParsedGeneralConfig, globals.CloudProviderName
	prevCheck, prevWarn, prevFn := CheckProviderK8sVersion, WarnUncheckedKubeAid, availableK8sVersionsFn
	t.Cleanup(func() {
		config.ParsedGeneralConfig, globals.CloudProviderName = prevGeneral, prevProvider
		CheckProviderK8sVersion, WarnUncheckedKubeAid, availableK8sVersionsFn = prevCheck, prevWarn, prevFn
	})
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Forks.KubeaidFork.Version = "39.0.0"
	globals.CloudProviderName = constants.CloudProviderHetzner
	availableK8sVersionsFn = func(context.Context, string, string) (K8sVersions, error) {
		return K8sVersions{Newest: map[string]string{"1.36": "v1.36.8"}}, nil
	}
	CheckProviderK8sVersion = true
	printed := captureOperatorOutput(t)

	require.NoError(t, providerK8sVersionCheck(context.Background(), "v1.36.8"))
	assert.Empty(t, printed.String(), "bootstrap and upgrade")

	WarnUncheckedKubeAid = true
	require.NoError(t, providerK8sVersionCheck(context.Background(), "v1.36.8"))
	assert.Contains(t, printed.String(), "forks.kubeaid.version is KubeAid 39.0.0", "config check")
}
