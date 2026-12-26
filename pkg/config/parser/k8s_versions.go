// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/Obmondo/clusteraid/pkg/cloud/aws"
	"github.com/Obmondo/clusteraid/pkg/cloud/azure"
	"github.com/Obmondo/clusteraid/pkg/cloud/byoh"
	"github.com/Obmondo/clusteraid/pkg/compatibility"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	repourl "github.com/Obmondo/clusteraid/pkg/repository/url"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes/k0s"
)

// K8sVersions is what one provider can install, from MinSupportedK8sVersion up.
type K8sVersions struct {
	// Newest is the newest patch the provider can install, per minor version : "1.37" is
	// "v1.37.4". It has minor versions past their end of life too : EOL says which.
	Newest map[string]string
	// Upstream is upstream's own newest patch per minor version, when it could be asked.
	Upstream map[string]string
	// Unavailable says why the provider can't install a minor version upstream has released,
	// like "k0s hasn't released 1.38 yet".
	Unavailable map[string]string
	// EOL is each minor version's end-of-life date, like "2027-10-28", "" when unknown.
	EOL map[string]string
	// Offline is set when upstream or the provider's releases couldn't be reached, even for one
	// minor version : some versions are the ones built into clusteraid, and may be stale.
	Offline bool
	// Stale has the minor versions whose Newest is the copy built into clusteraid, as their
	// source couldn't be reached. A newer patch than Newest is only a warning for them.
	Stale map[string]bool
	// Notes say what the table must tell the operator about where its versions come from, like
	// a provider's registry that couldn't be reached.
	Notes []string
}

// reasonSeparator joins the reasons that keep one minor version out.
const reasonSeparator = ", and "

// k0sStaleLookahead is how many patches past a stale built-in one k0s's releases are searched
// from : upstream couldn't say its newest patch, and k0s may have released newer ones.
const k0sStaleLookahead = 20

// Minors lists the minor versions the provider can install, newest first.
func (v K8sVersions) Minors() []string {
	minors := make([]string, 0, len(v.Newest))
	for minor := range v.Newest {
		minors = append(minors, minor)
	}
	sortMinorsNewestFirst(minors)
	return minors
}

// UnavailableMinors lists the minor versions the provider can't install yet, newest first.
func (v K8sVersions) UnavailableMinors() []string {
	minors := make([]string, 0, len(v.Unavailable))
	for minor := range v.Unavailable {
		minors = append(minors, minor)
	}
	sortMinorsNewestFirst(minors)
	return minors
}

// UnavailableReasons lists every reason minor isn't offered.
func (v K8sVersions) UnavailableReasons(minor string) []string {
	why, ok := v.Unavailable[minor]
	if !ok {
		return nil
	}
	return strings.Split(why, reasonSeparator)
}

// IsFirstRelease reports whether k8sVersion is a minor version's .0, which has no fixes yet.
func IsFirstRelease(k8sVersion string) bool {
	parsed, err := version.ParseSemantic(k8sVersion)
	return err == nil && parsed.Patch() == 0
}

// HoldBackFirstReleases stops offering the newest minor version while its newest patch is the .0 :
// the first fixes come with .1. It's for picking a version, not for validating one, as a cluster
// can already run a .0. So current's minor version, the config's, stays, and so does the last one
// left. A minor version already not offered for another reason gets this one first.
func (v K8sVersions) HoldBackFirstReleases(current string) {
	for minor, why := range v.Unavailable {
		if IsFirstRelease(v.Upstream[minor]) {
			v.Unavailable[minor] = v.firstReleaseReason(minor) + reasonSeparator + why
		}
	}

	supported := slices.DeleteFunc(v.Minors(), v.PastEOL)
	for i, minor := range supported {
		last := i == len(supported)-1
		if last || !IsFirstRelease(v.Newest[minor]) || strings.HasPrefix(current, "v"+minor+".") {
			return
		}
		delete(v.Newest, minor)
		v.Unavailable[minor] = v.firstReleaseReason(minor)
	}
}

// firstReleaseReason says why a minor version whose newest patch is the .0 isn't offered.
func (v K8sVersions) firstReleaseReason(minor string) string {
	if IsFirstRelease(v.Upstream[minor]) {
		return "only " + minor + ".0 is out, without the first fixes, which come with " + minor + ".1"
	}
	return "the newest " + minor + " it has is " + minor + ".0, without the first fixes, which come with " + minor + ".1"
}

// PastEOL reports whether minor has reached its end-of-life date.
func (v K8sVersions) PastEOL(minor string) bool {
	eol, err := time.Parse(k8sEOLDateLayout, v.EOL[minor])
	return err == nil && nowFn().After(eol)
}

// Swapped in tests.
var (
	stableMinorK8sReleaseFn = stableMinorK8sRelease
	k0sNewestReleaseFn      = k0s.NewestRelease
	builtInK3sImagesFn      = BuiltInK3sImages
	byohBundleVersionsFn    = byohBundleVersions
	// The provider check leaves BYOH's bundles to config validation, which checks the exact bundle,
	// and skips it when cloud.byoh.installKubernetes is false.
	availableK8sVersionsFn = providerK8sVersions
)

// ProviderLabel is how a provider is named to the operator : Local is local-k3d or local-k0s.
func ProviderLabel(provider, localDistribution string) string {
	if provider != constants.CloudProviderLocal {
		return provider
	}
	if localDistribution == constants.LocalDistributionK0s {
		return constants.CloudProviderLocalK0sLabel
	}
	return constants.CloudProviderLocalLabel
}

// AvailableK8sVersions returns the Kubernetes versions provider can install. Upstream's newest
// patches come from dl.k8s.io, falling back to the end-of-life data. Then each provider keeps
// what it can run :
//   - AWS, Azure, Hetzner and BYOH run Cluster API, up to the newest minor version the Cluster API
//     of the KubeAid release clusteraid is built against supports (pkg/compatibility), and on
//     Hetzner its CAPH. On Hetzner and self-managed Azure, KubeAid installs upstream's packages, out
//     the same day. On AWS self-managed it installs none : the AMI must have the version. AKS and
//     EKS run their own versions : the prompt narrows the rows with AKSK8sVersions and
//     EKSK8sVersions. BYOH installs Platform9's bundles, so it keeps the patches with a bundle for
//     the hosts' Ubuntu release.
//   - Bare Metal runs KubeOne, up to MaxKubeOneSupportedK8sVersion.
//   - Local K3D runs the K3s images built into clusteraid.
//   - Local k0s runs what k0s has released, a few days to weeks after upstream. Since 1.31 it
//     releases each minor version from .1.
//
// Every provider installs kube-prometheus, so a minor version no kube-prometheus release supports
// isn't offered either.
//
// byohOS is the BYOH hosts' Ubuntu release, like "24.04" : Platform9's bundles differ per release.
// Empty is any release.
func AvailableK8sVersions(ctx context.Context, provider, localDistribution, byohOS string) (K8sVersions, error) {
	versions, err := providerK8sVersions(ctx, provider, localDistribution)
	if err != nil || provider != constants.CloudProviderBYOH {
		return versions, err
	}
	byohK8sVersions(ctx, &versions, byohOS)
	return versions, nil
}

// providerK8sVersions is AvailableK8sVersions without BYOH's bundles.
func providerK8sVersions(ctx context.Context, provider, localDistribution string) (K8sVersions, error) {
	versions, err := upstreamK8sVersions()
	if err != nil {
		return K8sVersions{}, err
	}

	switch provider {
	case constants.CloudProviderAWS, constants.CloudProviderAzure, constants.CloudProviderHetzner,
		constants.CloudProviderBYOH:
		file, err := compatibilityFn()
		if err != nil {
			return K8sVersions{}, err
		}
		maxK8s, ok := file.MaxK8s()
		if !ok {
			return K8sVersions{}, fmt.Errorf("the built-in K8s compatibility data has no row for Cluster API %s",
				file.KubeAid.ClusterAPI)
		}
		// Another KubeAid than the one clusteraid is built against may pin another Cluster API :
		// bootstrap and upgrade check that one, from its clone.
		if !otherKubeAid(file) {
			capK8sVersions(&versions, maxK8s, "KubeAid's Cluster API supports Kubernetes up to "+maxK8s)
			capInfrastructureProvider(&versions, file, provider)
		}

	case constants.CloudProviderBareMetal:
		capK8sVersions(&versions, constants.MaxKubeOneSupportedK8sVersion,
			"KubeOne "+constants.KubeOneVersion+" supports Kubernetes up to "+constants.MaxKubeOneSupportedK8sVersion)

	case constants.CloudProviderLocal:
		if localDistribution == constants.LocalDistributionK0s {
			k0sK8sVersions(ctx, &versions)
			break
		}
		if err := k3sK8sVersions(&versions); err != nil {
			return K8sVersions{}, err
		}
	}
	if err := kubePrometheusK8sVersions(&versions); err != nil {
		return K8sVersions{}, err
	}
	return versions, nil
}

// upstreamK8sVersions is upstream's newest patch of each minor version, from MinSupportedK8sVersion
// up to the newest release.
func upstreamK8sVersions() (K8sVersions, error) {
	lifecycles, err := lifecyclesFn()
	if err != nil {
		return K8sVersions{}, err
	}
	versions := K8sVersions{
		Newest:      map[string]string{},
		Upstream:    map[string]string{},
		Unavailable: map[string]string{},
		EOL:         map[string]string{},
		Stale:       map[string]bool{},
	}

	minSupported := version.MustParseGeneric(constants.MinSupportedK8sVersion)
	newestMinor := 0
	if latest, err := latestStableK8sReleaseFn(); err == nil {
		if parsed, err := version.ParseSemantic(latest); err == nil {
			newestMinor = int(parsed.Minor())
		}
	}
	upstreamUnreachable := newestMinor == 0
	if upstreamUnreachable {
		versions.Offline = true
		for cycle := range lifecycles {
			if minor, ok := minorOf(cycle); ok && minor > newestMinor {
				newestMinor = minor
			}
		}
	}

	for minor := newestMinor; minor >= int(minSupported.Minor()); minor-- {
		cycle := fmt.Sprintf("%d.%d", minSupported.Major(), minor)
		entry := lifecycles[cycle]
		versions.EOL[cycle] = entry.EOL

		// Unreachable when stable.txt was : each minor version is fetched on its own otherwise, so
		// one failed fetch only makes that minor version fall back to the built-in data.
		patch := ""
		if !upstreamUnreachable {
			if released, err := stableMinorK8sReleaseFn(minor); err == nil {
				patch = released
				versions.Upstream[cycle] = released
			} else {
				slog.Warn("Couldn't fetch the newest K8s patch, using the built-in one",
					slog.String("minor", cycle), slog.Any("error", err))
				versions.Offline = true
			}
		}
		if patch == "" && entry.Latest != "" {
			patch = "v" + entry.Latest
			versions.Stale[cycle] = true
		}
		if _, err := version.ParseSemantic(patch); err == nil {
			versions.Newest[cycle] = patch
		}
	}
	return versions, nil
}

// capK8sVersions moves the minor versions newer than maxMinor to Unavailable. It goes through
// every minor version upstream has, EOL's keys, not only the ones with a known patch : one whose
// patch couldn't be found would otherwise pass the provider check above the maximum.
func capK8sVersions(versions *K8sVersions, maxMinor, why string) {
	max := version.MustParseGeneric(maxMinor)
	for cycle := range versions.EOL {
		if minor, ok := minorOf(cycle); ok && minor > int(max.Minor()) {
			delete(versions.Newest, cycle)
			// Next to another cap's reason : either alone keeps it out.
			reason := why
			if other, ok := versions.Unavailable[cycle]; ok && other != why {
				reason = other + reasonSeparator + why
			}
			versions.Unavailable[cycle] = reason
		}
	}
}

// InfrastructureProvider is the Cluster API infrastructure provider a cloud provider runs, as the
// compatibility file keys it, or "" for none.
func InfrastructureProvider(provider string) string {
	switch provider {
	case constants.CloudProviderAWS:
		return compatibility.ProviderCAPA
	case constants.CloudProviderAzure:
		return compatibility.ProviderCAPZ
	case constants.CloudProviderHetzner:
		return compatibility.ProviderCAPH
	}
	return ""
}

// capInfrastructureProvider caps versions at what the infrastructure provider KubeAid pins
// supports, when it limits Kubernetes below Cluster API's own, as CAPH does. CAPA and CAPZ support
// whatever their Cluster API does.
func capInfrastructureProvider(versions *K8sVersions, file compatibility.File, provider string) {
	name := InfrastructureProvider(provider)
	pinned := file.KubeAid.Providers[name]
	if name == "" || pinned == "" {
		return
	}
	maxK8s, follows, ok := file.MaxK8sForProvider(name, pinned)
	if follows || !ok {
		return
	}
	capK8sVersions(versions, maxK8s, fmt.Sprintf("KubeAid's %s %s supports Kubernetes up to %s",
		strings.ToUpper(name), pinned, maxK8s))
}

// kubePrometheusK8sVersions moves the minor versions missing from the kube-prometheus
// compatibility matrix to Unavailable : bootstrap picks kube-prometheus from it, and fails without
// one. Minor versions past their end of life are dropped, as they aren't offered anyway.
// Like capK8sVersions, it goes through every minor version upstream has.
func kubePrometheusK8sVersions(versions *K8sVersions) error {
	file, err := compatibilityFn()
	if err != nil {
		return err
	}
	for cycle := range versions.EOL {
		if len(file.KubePrometheusFor("v"+cycle)) > 0 {
			continue
		}
		delete(versions.Newest, cycle)
		if versions.PastEOL(cycle) {
			continue
		}
		// Says so next to the provider's own reason : either alone would still keep it out.
		why := "no kube-prometheus release supports " + cycle + " yet"
		if other, ok := versions.Unavailable[cycle]; ok {
			why = other + reasonSeparator + why
		}
		versions.Unavailable[cycle] = why
	}
	return nil
}

// k3sK8sVersions keeps the minor versions with a K3s image built into clusteraid, at the newest
// patch it has an image for.
func k3sK8sVersions(versions *K8sVersions) error {
	images, err := builtInK3sImagesFn()
	if err != nil {
		return err
	}
	for cycle := range versions.Newest {
		image, ok := images[cycle]
		if !ok && versions.PastEOL(cycle) {
			// Only supported minor versions get images. checkK8sLifecycle says what's wrong.
			delete(versions.Newest, cycle)
			continue
		}
		if !ok {
			delete(versions.Newest, cycle)
			versions.Unavailable[cycle] = "this clusteraid has no K3s " + cycle + " image yet, as K3s had none when it was built"
			continue
		}
		// The images are what K3D runs, whether or not upstream could be reached.
		versions.Newest[cycle] = image.K8sVersion
		delete(versions.Stale, cycle)
	}
	return nil
}

// k0sK8sVersions keeps the minor versions k0s has released, at the newest patch it has. k0s's
// releases are checked even when upstream couldn't be reached. When they can't be, the versions
// stay upstream's without a .0, and Offline is set : bootstrap checks the release again.
func k0sK8sVersions(ctx context.Context, versions *K8sVersions) {
	k0sReachable := true
	for _, cycle := range versions.Minors() {
		upstream := versions.Newest[cycle]
		if versions.PastEOL(cycle) {
			continue
		}

		if k0sReachable {
			ceiling := upstream
			if versions.Stale[cycle] {
				ceiling = patchAhead(upstream, k0sStaleLookahead)
			}
			newest, found, err := k0sNewestReleaseFn(ctx, ceiling)
			switch {
			case err == nil && !found:
				delete(versions.Newest, cycle)
				versions.Unavailable[cycle] = "k0s hasn't released " + cycle + " yet"
				continue
			case err == nil:
				// k0s's own releases, checked live.
				versions.Newest[cycle] = newest
				delete(versions.Stale, cycle)
				continue
			}
			slog.WarnContext(ctx, "Couldn't check which K8s versions k0s has released",
				slog.String("minor", cycle), slog.Any("error", err))
			k0sReachable = false
			versions.Offline = true
		}

		// Not checked against k0s's releases.
		versions.Stale[cycle] = true
		if strings.HasSuffix(upstream, ".0") {
			delete(versions.Newest, cycle)
			versions.Unavailable[cycle] = "k0s releases each minor version from .1 since 1.31"
		}
	}
}

// checkProviderK8sVersion fails when the provider can't install k8sVersion : a minor version it
// doesn't run yet, or a patch newer than the newest it has. When that can't be checked, it warns.
func checkProviderK8sVersion(ctx context.Context, provider, localDistribution, k8sVersion string) error {
	parsed, err := version.ParseSemantic(k8sVersion)
	if err != nil {
		return err
	}
	cycle := fmt.Sprintf("%d.%d", parsed.Major(), parsed.Minor())
	label := ProviderLabel(provider, localDistribution)

	versions, err := availableK8sVersionsFn(ctx, provider, localDistribution)
	if err != nil {
		slog.WarnContext(ctx, "Couldn't check that the provider can install the K8s version",
			slog.String("provider", label), slog.Any("error", err))
		return nil
	}

	if why, ok := versions.Unavailable[cycle]; ok {
		return fmt.Errorf("%s can't run Kubernetes %s : %s. %s", label, k8sVersion, why, newestHint(versions))
	}
	newest, ok := versions.Newest[cycle]
	if !ok {
		return nil
	}
	if parsed.GreaterThan(version.MustParseSemantic(newest)) {
		msg := fmt.Sprintf("%s has no Kubernetes %s yet : the newest %s patch it has is %s",
			label, k8sVersion, cycle, newest)
		if versions.Stale[cycle] {
			warnOperator(ctx, msg+" (from the versions built into clusteraid, upstream couldn't be reached)")
			return nil
		}
		return fmt.Errorf("%s. Set cluster.k8sVersion to %s", msg, newest)
	}
	return nil
}

// newestHint points at the newest version the provider has, if any.
func newestHint(versions K8sVersions) string {
	minors := versions.Minors()
	if len(minors) == 0 {
		return ""
	}
	return "The newest it has is " + versions.Newest[minors[0]] + "."
}

func stableMinorK8sRelease(minor int) (string, error) {
	body, err := utils.FetchURLBytes(fmt.Sprintf(constants.K8sStableMinorURLFmt, minor))
	if err != nil {
		return "", utils.WrapError("fetching the newest K8s patch", err)
	}
	released := strings.TrimSpace(string(body))
	if _, err := version.ParseSemantic(released); err != nil {
		return "", fmt.Errorf("parsing the newest K8s patch %q: %w", released, err)
	}
	return released, nil
}

// minorOf is the minor version of a cycle like "1.37".
func minorOf(cycle string) (int, bool) {
	_, minor, ok := strings.Cut(cycle, ".")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(minor)
	return n, err == nil
}

func sortMinorsNewestFirst(minors []string) {
	sort.Slice(minors, func(i, j int) bool {
		a, _ := minorOf(minors[i])
		b, _ := minorOf(minors[j])
		return a > b
	})
}

// CheckProviderK8sVersion makes validation check that the provider can install the K8s version.
// Only `cluster bootstrap`, `cluster upgrade` and `config check` set it : the other commands run on
// a cluster that already exists, which a newer release elsewhere mustn't lock out, and skip the
// network calls.
var CheckProviderK8sVersion bool

// WarnUncheckedKubeAid makes the provider check say when it couldn't check another KubeAid's Cluster
// API and CAPH : only config check sets it. Bootstrap and upgrade check them against the clone.
var WarnUncheckedKubeAid bool

// providerK8sVersionCheck runs checkProviderK8sVersion for the config being validated, when
// CheckProviderK8sVersion is set.
func providerK8sVersionCheck(ctx context.Context, k8sVersion string) error {
	if !CheckProviderK8sVersion {
		return nil
	}
	distribution := ""
	if general := config.ParsedGeneralConfig; general != nil && general.Cloud.Local != nil {
		distribution = general.Cloud.Local.Distribution
	}
	if err := checkProviderK8sVersion(ctx, globals.CloudProviderName, distribution, k8sVersion); err != nil {
		return err
	}
	if WarnUncheckedKubeAid {
		warnUncheckedKubeAid(ctx, globals.CloudProviderName)
	}
	switch {
	case globals.CloudProviderName == constants.CloudProviderAzure && config.AKSEnabled():
		return checkAKSK8sVersion(ctx, k8sVersion)
	case globals.CloudProviderName == constants.CloudProviderAWS && config.EKSEnabled():
		return checkEKSK8sVersion(ctx, k8sVersion)
	}
	return nil
}

// listEKSVersionsFn is replaced in tests.
var listEKSVersionsFn = func(ctx context.Context) ([]aws.EKSVersion, error) {
	var creds aws.Credentials
	if secrets := config.ParsedSecretsConfig; secrets != nil && secrets.AWS != nil {
		creds = aws.Credentials{
			Profile: secrets.AWS.Profile, AccessKeyID: secrets.AWS.AWSAccessKeyID,
			SecretAccessKey: secrets.AWS.AWSSecretAccessKey, SessionToken: secrets.AWS.AWSSessionToken,
		}
	}
	cfg, err := aws.SDKConfigFor(ctx, creds, config.ParsedGeneralConfig.Cloud.AWS.Region)
	if err != nil {
		return nil, err
	}
	return aws.EKSKubernetesVersions(ctx, cfg)
}

// checkEKSK8sVersion fails when EKS doesn't offer k8sVersion's minor version in the cluster's region
// on standard support : EKS adds a minor version weeks after upstream, and runs its own patch. When
// AWS can't be asked, it warns.
func checkEKSK8sVersion(ctx context.Context, k8sVersion string) error {
	region := config.ParsedGeneralConfig.Cloud.AWS.Region
	versions, err := listEKSVersionsFn(ctx)
	if err != nil {
		warnOperator(ctx, fmt.Sprintf("Couldn't check that EKS has Kubernetes %s in %s : %v", k8sVersion, region, err))
		return nil
	}
	parsed, err := version.ParseGeneric(k8sVersion)
	if err != nil {
		return err
	}
	minor := fmt.Sprintf("%d.%d", parsed.Major(), parsed.Minor())
	offered := make([]string, 0, len(versions))
	for _, v := range versions {
		if v.Minor == minor {
			return nil
		}
		offered = append(offered, v.Minor)
	}
	return fmt.Errorf("EKS has no Kubernetes %s in %s on standard support. It has %s", minor, region,
		strings.Join(offered, ", "))
}

// EKSK8sVersions narrows versions to the minor versions EKS offers, eksVersions from AWS's API : EKS
// adds each minor version weeks after upstream. Each keeps upstream's end of life, or EKS's end of
// standard support when that's earlier. EKS picks the patch itself.
func EKSK8sVersions(versions K8sVersions, eksVersions []aws.EKSVersion, region string) K8sVersions {
	offered := map[string]aws.EKSVersion{}
	eksMinors := make([]string, 0, len(eksVersions))
	for _, v := range eksVersions {
		offered[v.Minor] = v
		eksMinors = append(eksMinors, v.Minor)
	}
	for cycle := range versions.Newest {
		eksVersion, ok := offered[cycle]
		if !ok {
			delete(versions.Newest, cycle)
			if !versions.PastEOL(cycle) {
				versions.Unavailable[cycle] = "EKS has no " + cycle + " in " + region + " " + yetOrAnyMore(cycle, eksMinors)
			}
			continue
		}
		// The earlier date : bootstrap refuses a version past upstream's end of life, which is
		// usually a month or two before EKS's end of standard support.
		if eks := eksVersion.EndOfStandardSupport; eks != "" && (versions.EOL[cycle] == "" || eks < versions.EOL[cycle]) {
			versions.EOL[cycle] = eks
		}
		// The patch shown stays upstream's, so a stale one stays marked.
	}
	addReason(versions, func(cycle string) bool { _, ok := offered[cycle]; return ok },
		func(cycle string) string {
			return "EKS has no " + cycle + " in " + region + " " + yetOrAnyMore(cycle, eksMinors)
		})
	return versions
}

// listAKSVersionsFn is replaced in tests.
var listAKSVersionsFn = func(ctx context.Context, location string) ([]string, error) {
	// Validation says what's missing later : the Azure block is checked after the version.
	if config.ParsedSecretsConfig == nil || config.ParsedSecretsConfig.Azure == nil {
		return nil, errors.New("secrets.yaml has no Azure credentials")
	}
	credential, err := azure.GetClientSecretCredentials()
	if err != nil {
		return nil, err
	}
	return azure.AKSKubernetesVersions(ctx, credential, config.ParsedGeneralConfig.Cloud.Azure.SubscriptionID, location)
}

// checkAKSK8sVersion fails when AKS doesn't have k8sVersion in the cluster's region : AKS runs its
// own patch versions, region by region, and creating the cluster would fail on it. When AKS can't
// be asked, it warns.
func checkAKSK8sVersion(ctx context.Context, k8sVersion string) error {
	location := config.ParsedGeneralConfig.Cloud.Azure.Location
	versions, err := listAKSVersionsFn(ctx, location)
	if err != nil {
		warnOperator(ctx, fmt.Sprintf("Couldn't check that AKS has Kubernetes %s in %s : %v", k8sVersion, location, err))
		return nil
	}
	if slices.Contains(versions, k8sVersion) {
		return nil
	}
	hint := ""
	if len(versions) > 0 {
		hint = ". It has " + strings.Join(versions, ", ")
	}
	return fmt.Errorf("AKS has no Kubernetes %s in %s%s", k8sVersion, location, hint)
}

// byohBundleVersions lists the Kubernetes versions Platform9 has a BYOH bundle for on the Ubuntu
// release osVersion, or on any release BYOH supports when it's empty, newest first.
func byohBundleVersions(ctx context.Context, osVersion string) ([]string, error) {
	releases := byoh.OSVersions
	if osVersion != "" {
		releases = []string{osVersion}
	}
	var all []string
	for _, osVersion := range releases {
		versions, err := byoh.SupportedKubernetesBundleVersions(ctx, byoh.DefaultBundleCheckClient,
			byoh.DefaultBundleRegistry, osVersion, "amd64", constants.MinSupportedK8sVersion)
		if err != nil {
			return nil, err
		}
		all = append(all, versions...)
	}
	return all, nil
}

// byohK8sVersions keeps the minor versions Platform9 has a bundle for on the hosts' Ubuntu release
// osVersion, or on any release when it's empty, at the newest patch with one, as BYOH installs
// Kubernetes from them. When the registry can't be reached, they stay upstream's : config
// validation checks the bundle.
func byohK8sVersions(ctx context.Context, versions *K8sVersions, osVersion string) {
	bundles, err := byohBundleVersionsFn(ctx, osVersion)
	if err != nil {
		slog.WarnContext(ctx, "Couldn't list Platform9's BYOH bundles", slog.Any("error", err))
		versions.Notes = append(versions.Notes, fmt.Sprintf("Couldn't list Platform9's BYOH bundles (%v) : "+
			"these are upstream's patches, which may have no bundle. Config check and bootstrap check it.", err))
		return
	}
	newest := map[string]*version.Version{}
	for _, bundle := range bundles {
		parsed, err := version.ParseSemantic(bundle)
		if err != nil {
			continue
		}
		cycle := fmt.Sprintf("%d.%d", parsed.Major(), parsed.Minor())
		if current, ok := newest[cycle]; !ok || parsed.GreaterThan(current) {
			newest[cycle] = parsed
		}
	}
	for cycle := range versions.Newest {
		bundle, ok := newest[cycle]
		if !ok {
			delete(versions.Newest, cycle)
			if !versions.PastEOL(cycle) {
				versions.Unavailable[cycle] = "Platform9 has no BYOH bundle for " + cycle + byohOn(osVersion) + " " +
					yetOrAnyMore(cycle, slices.Collect(maps.Keys(newest)))
			}
			continue
		}
		versions.Newest[cycle] = "v" + bundle.String()
		delete(versions.Stale, cycle)
	}
	addReason(*versions, func(cycle string) bool { _, ok := newest[cycle]; return ok },
		func(cycle string) string {
			return "Platform9 has no BYOH bundle for " + cycle + byohOn(osVersion) + " " +
				yetOrAnyMore(cycle, slices.Collect(maps.Keys(newest)))
		})
}

// byohOn names the Ubuntu release in a reason, like " on Ubuntu 22.04".
func byohOn(osVersion string) string {
	if osVersion == "" {
		return ""
	}
	return " on Ubuntu " + osVersion
}

// AKSK8sVersions narrows versions to the patches AKS has in location, aksVersions from Azure's
// API : AKS runs its own patch of each minor version, rolled out region by region. A minor version
// AKS doesn't have there isn't offered.
func AKSK8sVersions(versions K8sVersions, aksVersions []string, location string) K8sVersions {
	newest := map[string]*version.Version{}
	for _, v := range aksVersions {
		parsed, err := version.ParseSemantic(v)
		if err != nil {
			continue
		}
		cycle := fmt.Sprintf("%d.%d", parsed.Major(), parsed.Minor())
		if current, ok := newest[cycle]; !ok || parsed.GreaterThan(current) {
			newest[cycle] = parsed
		}
	}
	for cycle := range versions.Newest {
		patch, ok := newest[cycle]
		if !ok {
			delete(versions.Newest, cycle)
			if !versions.PastEOL(cycle) {
				versions.Unavailable[cycle] = "AKS has no " + cycle + " in " + location + " " +
					yetOrAnyMore(cycle, slices.Collect(maps.Keys(newest)))
			}
			continue
		}
		versions.Newest[cycle] = "v" + patch.String()
		delete(versions.Stale, cycle)
	}
	addReason(versions, func(cycle string) bool { _, ok := newest[cycle]; return ok },
		func(cycle string) string {
			return "AKS has no " + cycle + " in " + location + " " + yetOrAnyMore(cycle, slices.Collect(maps.Keys(newest)))
		})
	return versions
}

// yetOrAnyMore says whether a minor version the provider doesn't have is still to come ("yet") or
// one it has dropped ("any more") : newer than every minor version it offers, or not.
func yetOrAnyMore(cycle string, offered []string) string {
	n, ok := minorOf(cycle)
	if !ok {
		return "yet"
	}
	for _, minor := range offered {
		if m, ok := minorOf(minor); ok && m > n {
			return "any more"
		}
	}
	return "yet"
}

// addReason adds the provider's own reason to the minor versions already not offered for another,
// when the provider doesn't have them either : every reason that keeps one out is listed.
func addReason(versions K8sVersions, has func(cycle string) bool, why func(cycle string) string) {
	for cycle, other := range versions.Unavailable {
		if reason := why(cycle); !has(cycle) && !strings.Contains(other, reason) {
			versions.Unavailable[cycle] = other + reasonSeparator + reason
		}
	}
}

// patchAhead is k8sVersion n patches later : v1.37.0, 20 is v1.37.20.
func patchAhead(k8sVersion string, n uint) string {
	parsed, err := version.ParseSemantic(k8sVersion)
	if err != nil {
		return k8sVersion
	}
	return fmt.Sprintf("v%d.%d.%d", parsed.Major(), parsed.Minor(), parsed.Patch()+n)
}

// AnyStale reports whether one of the minor versions has its Newest from the built-in copy.
func (v K8sVersions) AnyStale(minors []string) bool {
	for _, minor := range minors {
		if v.Stale[minor] {
			return true
		}
	}
	return false
}

// NearEOL reports whether minor reaches its end of life within 90 days, by the same clock and
// boundary as the end-of-life warning.
func (v K8sVersions) NearEOL(minor string) bool {
	eol, err := time.Parse(k8sEOLDateLayout, v.EOL[minor])
	if err != nil {
		return false
	}
	now := nowFn()
	return now.Before(eol) && eol.Sub(now) <= nearEOLWindow
}

// warnUncheckedKubeAid says when the Cluster API and CAPH caps weren't checked, as
// forks.kubeaid.version isn't the KubeAid release clusteraid is built against : config check
// doesn't clone it, so it mustn't read like a pass. Bootstrap and upgrade check its clone.
func warnUncheckedKubeAid(ctx context.Context, provider string) {
	if !slices.Contains([]string{
		constants.CloudProviderAWS, constants.CloudProviderAzure,
		constants.CloudProviderHetzner, constants.CloudProviderBYOH,
	}, provider) {
		return
	}
	file, err := compatibilityFn()
	if err != nil || !otherKubeAid(file) {
		return
	}
	fork := config.ParsedGeneralConfig.Forks.KubeaidFork
	which := fmt.Sprintf("forks.kubeaid.version is KubeAid %s, not %s, which this clusteraid is built against",
		fork.Version, file.KubeAid.Release)
	if !repourl.IsObmondoKubeAid(fork.URL) {
		which = fmt.Sprintf("forks.kubeaid.url is a fork, %s, at %s", fork.URL, fork.Version)
	}
	warnOperator(ctx, which+" : the Kubernetes version wasn't checked against its Cluster API or infrastructure "+
		"provider here. cluster bootstrap and cluster upgrade check them against its clone.")
}

// otherKubeAid reports whether the parsed config uses another KubeAid than the release clusteraid
// is built against, like an older or newer release, a branch, or a fork, even one with the same
// tag, as it may pin other versions. config generate has no parsed config : its
// rows are always that release's, even when a loaded config stays on an older one.
func otherKubeAid(file compatibility.File) bool {
	general := config.ParsedGeneralConfig
	if general == nil || general.Forks.KubeaidFork.Version == "" {
		return false
	}
	return !repourl.IsObmondoKubeAid(general.Forks.KubeaidFork.URL) ||
		strings.TrimPrefix(general.Forks.KubeaidFork.Version, "v") != file.KubeAid.Release
}
