// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/lipgloss/table"
	"k8s.io/apimachinery/pkg/util/version"

	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// K8sProfile is one row of the K8s version picker : the newest minor version the provider can
// install, or one of the two before it.
type K8sProfile struct {
	// Name is the row's place : "early-adopter", "balanced" or "proven". The select's value.
	Name string
	// Label is what the operator sees : "Early Adopter", "Balanced" or "Proven".
	Label string
	// Version is the newest patch the provider has for the row's minor version, like "v1.37.4".
	Version string
	// EOL is the minor version's end-of-life date, "" when unknown.
	EOL string
	// Risk is how likely the version is to bring problems, from "Lowest" to "High".
	Risk string
	// Note says what the row means, or that its end of life is near. The table fits an 80-column
	// terminal, so it's 20 characters at most.
	Note string
	// NearEOL is set when its end of life is under 90 days away.
	NearEOL bool
}

// k8sProfileDefaultName is the row preselected : the minor version before the newest, like the
// "latest minus one" config generate has always picked.
const k8sProfileDefaultName = "balanced"

// k8sProfileEarlyAdopterName is the row on the newest minor version offered.
const k8sProfileEarlyAdopterName = "early-adopter"

// k8sProfileRows is how many minor versions are offered : the newest and the two before it.
const k8sProfileRows = 3

// errNoK8sVersions is pickK8sProfile's error when the provider can install no supported version.
var errNoK8sVersions = errors.New("can't install any Kubernetes version that's still supported")

// availableK8sVersionsFn is parser.AvailableK8sVersions. Tests replace it.
var availableK8sVersionsFn = parser.AvailableK8sVersions

// pickK8sProfile shows the versions the provider can install, the newest minor version and the
// two before it, and the newer ones it can't install yet with why. It returns the version picked.
//
// When no version can be looked up, it returns fallback, the auto-detected version : validation
// says what's wrong with it.
//
// current is the version already in the config. Its row starts selected, so going round again
// after "Looks good? No" doesn't quietly reset the pick.
//
// managed is the config when the cluster is on AKS or EKS, nil otherwise : the rows are then the
// cloud's versions in its region, from its API.
func pickK8sProfile(provider, localDistribution, byohOS, kubeAidTag, current, fallback string,
	managed *PromptedConfig,
) (string, error) {
	var (
		versions parser.K8sVersions
		err      error
	)
	withSpinner("Looking up the Kubernetes versions", func() {
		versions, err = availableK8sVersionsFn(context.Background(), provider, localDistribution, byohOS)
	})
	managedNote := ""
	if err == nil && managed != nil {
		versions, managedNote = managedK8sVersions(versions, managed)
	}
	if err != nil {
		slog.Warn("Couldn't look up the K8s versions; skipping the version picker", slog.Any("error", err))
		fmt.Printf("  Couldn't look up the Kubernetes versions (%v) : using %s. Config check says if it's wrong.\n",
			err, fallback)
		return fallback, nil
	}
	versions.HoldBackFirstReleases(current)
	profiles := buildK8sProfiles(versions)
	if len(profiles) == 0 {
		// A fallback version would be one the provider is known not to install : say why instead.
		if notOffered := renderUnavailableK8sMinors(versions); notOffered != "" {
			fmt.Println(notOffered)
		}
		return "", fmt.Errorf("%s %w", parser.ProviderLabel(provider, localDistribution), errNoK8sVersions)
	}

	// The docs link sits under the step header, as on every other step.
	fmt.Println("  " + docsLink("reference/kubernetes-version-support.md"))
	fmt.Println()
	fmt.Println(pickK8sProfileTitle(kubeAidTag))
	fmt.Println()
	// Indented like the step header and the question under it.
	fmt.Println(lipgloss.NewStyle().MarginLeft(2).Render(renderK8sProfileTable(profiles)))
	if notOffered := renderUnavailableK8sMinors(versions); notOffered != "" {
		fmt.Println(notOffered)
	}
	if note := providerK8sVersionNote(provider); managedNote != "" || note != "" {
		if managedNote != "" {
			note = managedNote
		}
		fmt.Println(lipgloss.NewStyle().Faint(true).Render("  " + note))
	}
	for _, note := range versions.Notes {
		fmt.Println(lipgloss.NewStyle().Faint(true).Render("  " + note))
	}
	// Only when a row shows the built-in data : a provider's own live versions, like AKS's or
	// k0s's, aren't stale though upstream couldn't be reached.
	if versions.AnyStale(profileMinors(profiles)) {
		fmt.Println()
		fmt.Println("  (offline : these are the versions built into clusteraid, and may be stale)")
	}
	fmt.Println()

	picked := defaultPickedProfile(profiles)
	currentRow := profileForVersion(profiles, current)
	switch {
	case currentRow != "":
		picked = currentRow
	case current != "":
		fmt.Printf("  %s, the version in the config, isn't offered any more : pick another.\n", current)
	}

	if err := ui.NewForm(huh.NewGroup(huh.NewSelect[string]().
		Title("K8s version profile:").
		Options(huhOptionsForProfiles(profiles)...).
		Value(&picked),
	)).Run(); err != nil {
		// huh.ErrUserAborted goes up unwrapped, so ConfigFromPrompt's deferred handler sees it.
		return "", err
	}

	for _, p := range profiles {
		if p.Name != picked {
			continue
		}
		// The config's own patch stays when its row is kept : a self-managed AWS AMI, say, carries
		// that exact patch. Unless the provider has nothing that new, and knows it.
		if p.Name == currentRow && current != p.Version && installsAnyUpstreamPatch(provider, managed != nil) &&
			keepCurrentPatch(versions, current, p.Version) {
			fmt.Printf("  Picked: %s — Kubernetes %s, from the config (the newest patch is %s)\n",
				p.Label, current, p.Version)
			return current, nil
		}
		fmt.Printf("  Picked: %s — Kubernetes %s\n", p.Label, p.Version)
		return p.Version, nil
	}
	return fallback, nil
}

// buildK8sProfiles is a row for the newest minor version the provider can install and for each
// of the two before it, leaving out the ones past their end of life. The newer the row, the higher
// its risk : the newest version isn't always the best one. Pure, for the tests.
func buildK8sProfiles(versions parser.K8sVersions) []K8sProfile {
	profiles := []K8sProfile{}
	for _, minor := range versions.Minors() {
		if versions.PastEOL(minor) {
			continue
		}
		profile := K8sProfile{Version: versions.Newest[minor], EOL: versions.EOL[minor]}
		switch len(profiles) {
		case 0:
			profile.Name, profile.Label = k8sProfileEarlyAdopterName, "Early Adopter"
			profile.Risk, profile.Note = "Medium", "newest, least tested"
		case 1:
			profile.Name, profile.Label = k8sProfileDefaultName, "Balanced"
			profile.Risk, profile.Note = "Low", "fixes only"
		default:
			profile.Name, profile.Label = "proven", "Proven"
			profile.Risk, profile.Note = "Lowest", "fixes only"
		}
		if parser.IsFirstRelease(profile.Version) {
			profile.Risk, profile.Note = "High", "no fixes yet"
		}
		if profile.NearEOL = versions.NearEOL(minor); profile.NearEOL {
			profile.Note = "under 90 days left"
		}
		profiles = append(profiles, profile)
		if len(profiles) == k8sProfileRows {
			break
		}
	}
	// Preselected in Balanced's place : say why, as it's the riskier row.
	if len(profiles) > 1 && profiles[1].NearEOL && !profiles[0].NearEOL {
		profiles[0].Note = "Balanced ends soon"
	}
	return profiles
}

// defaultPickedProfile is the row preselected : the minor version before the newest, or the
// newest when it's the only one, or when the one before reaches its end of life in under 90 days,
// as on bare metal and BYOH when they lag a minor version behind.
func defaultPickedProfile(profiles []K8sProfile) string {
	for _, p := range profiles {
		if p.Name == k8sProfileDefaultName && !p.NearEOL {
			return p.Name
		}
	}
	if len(profiles) > 0 {
		return profiles[0].Name
	}
	return ""
}

// profileForVersion is the row on version's minor version, or "" when there's none.
func profileForVersion(profiles []K8sProfile, version string) string {
	minor, err := parseMinorVersion(version)
	if err != nil {
		return ""
	}
	for _, p := range profiles {
		if profileMinor, err := parseMinorVersion(p.Version); err == nil && profileMinor == minor {
			return p.Name
		}
	}
	return ""
}

// huhOptionsForProfiles lists the rows with their versions, the default first so the cursor
// starts on it. The table above keeps the newest first.
func huhOptionsForProfiles(profiles []K8sProfile) []huh.Option[string] {
	sorted := make([]K8sProfile, len(profiles))
	copy(sorted, profiles)
	defaultName := defaultPickedProfile(profiles)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Name == defaultName && sorted[j].Name != defaultName
	})

	opts := make([]huh.Option[string], 0, len(sorted))
	for _, p := range sorted {
		opts = append(opts, huh.NewOption(fmt.Sprintf("%-13s (%s)", p.Label, p.Version), p.Name))
	}
	return opts
}

// renderK8sProfileTable lays the rows out as a table that fits an 80-column terminal, the
// default row starred and highlighted.
func renderK8sProfileTable(profiles []K8sProfile) string {
	header := []string{"Profile", "Version", "Risk", "End of life", "Note"}

	defaultRow := -1
	defaultName := defaultPickedProfile(profiles)
	rows := make([][]string, 0, len(profiles))
	for i, p := range profiles {
		label := p.Label
		if p.Name == defaultName {
			label += " ★"
			defaultRow = i
		}
		eol := p.EOL
		if eol == "" {
			eol = "not known yet"
		}
		rows = append(rows, []string{label, p.Version, p.Risk, eol, p.Note})
	}

	headerStyle := lipgloss.NewStyle().Bold(true).Padding(0, 1)
	cellStyle := lipgloss.NewStyle().Padding(0, 1)
	// 236 is a dark grey that reads on dark and light themes alike.
	highlightStyle := cellStyle.Bold(true).Background(lipgloss.Color("236"))

	return table.New().
		Border(lipgloss.RoundedBorder()).
		Headers(header...).
		Rows(rows...).
		StyleFunc(func(row, _ int) lipgloss.Style {
			switch row {
			case table.HeaderRow:
				return headerStyle
			case defaultRow:
				return highlightStyle
			default:
				return cellStyle
			}
		}).
		Render()
}

// renderUnavailableK8sMinors is a dimmed line under the table for each newer minor version
// upstream has released and the provider can't install yet, like
// "1.38 isn't offered : k0s hasn't released 1.38 yet." Several reasons are listed one per line.
func renderUnavailableK8sMinors(versions parser.K8sVersions) string {
	dim := lipgloss.NewStyle().Faint(true)
	out := ""
	for _, minor := range versions.UnavailableMinors() {
		reasons := versions.UnavailableReasons(minor)
		if len(reasons) == 1 {
			out += "\n" + dim.Render(fmt.Sprintf("  %s isn't offered : %s.", minor, reasons[0]))
			continue
		}
		out += "\n" + dim.Render(fmt.Sprintf("  %s isn't offered :", minor))
		for _, reason := range reasons {
			out += "\n" + dim.Render("    - "+reason)
		}
	}
	return out
}

// pickK8sProfileTitle is the picker's header. With the auto-detected KubeAid release tag, it
// appends "  ★  KubeAid <tag>" : the same star marks the default row.
func pickK8sProfileTitle(kubeAidTag string) string {
	const plain = "  Pick a Kubernetes version profile"
	if kubeAidTag == "" {
		return plain
	}
	brand := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("#02BF87")).
		Render("KubeAid")
	tag := lipgloss.NewStyle().
		Bold(true).
		Render(kubeAidTag)
	sep := lipgloss.NewStyle().
		Foreground(lipgloss.Color("241")).
		Render("  ★  ")
	return plain + sep + brand + " " + tag
}

// providerK8sVersionNote says where a provider's Kubernetes comes from, when it isn't upstream's
// packages : on self-managed AWS the AMIs carry it. AKS's and EKS's notes come with their versions.
func providerK8sVersionNote(provider string) string {
	switch provider {
	case constants.CloudProviderAWS:
		return "KubeAid installs no Kubernetes on the nodes : the AMI must have this version."
	}
	return ""
}

// managedK8sVersions narrows versions to the managed control plane's, AKS's or EKS's.
func managedK8sVersions(versions parser.K8sVersions, cfg *PromptedConfig) (parser.K8sVersions, string) {
	if cfg.CloudProvider == constants.CloudProviderAWS {
		return eksK8sVersions(versions, cfg)
	}
	return aksK8sVersions(versions, cfg)
}

// eksK8sVersions narrows versions to EKS's in the cluster's region, and says where they come from.
// When EKS can't be asked, they stay upstream's, and say so : bootstrap checks the version.
func eksK8sVersions(versions parser.K8sVersions, cfg *PromptedConfig) (parser.K8sVersions, string) {
	listed, err := listEKSVersions(cfg)
	if err != nil {
		return versions, fmt.Sprintf("Couldn't list EKS's versions in %s (%s) : these are upstream's, which EKS "+
			"may not have, and bootstrap checks the one picked.", cfg.AWSRegion, shortError(err))
	}
	return parser.EKSK8sVersions(versions, listed, cfg.AWSRegion),
		"These are the versions EKS has in " + cfg.AWSRegion + ", with upstream's end of life, or EKS's end of " +
			"standard support when it's earlier. EKS picks the patch : only the minor version counts."
}

// aksK8sVersions narrows versions to AKS's in the cluster's region, and says where they come from.
// When AKS can't be asked, they stay upstream's, and say so : bootstrap checks the version.
func aksK8sVersions(versions parser.K8sVersions, cfg *PromptedConfig) (parser.K8sVersions, string) {
	listed, err := listAKSVersions(cfg)
	if err != nil {
		return versions, fmt.Sprintf("Couldn't list AKS's versions in %s (%s) : these are upstream's, which AKS "+
			"may not have, and bootstrap checks the one picked.", cfg.AzureLocation, shortError(err))
	}
	return parser.AKSK8sVersions(versions, listed, cfg.AzureLocation),
		"These are the versions AKS has in " + cfg.AzureLocation + ". The end-of-life dates are upstream's : " +
			"AKS ends support on its own dates."
}

// profileMinors is the minor version of each row, like "1.37".
func profileMinors(profiles []K8sProfile) []string {
	minors := make([]string, 0, len(profiles))
	for _, p := range profiles {
		if minor, err := parseMinorVersion(p.Version); err == nil {
			minors = append(minors, fmt.Sprintf("1.%d", minor))
		}
	}
	return minors
}

// installsAnyUpstreamPatch reports whether provider installs any of upstream's patches, so the
// config's own can stay : Hetzner, self-managed Azure and AWS, and bare metal. BYOH, AKS and EKS
// have only some, on one Ubuntu release or in one region, and local-k3d and local-k0s their own
// builds : k0s has no .0, which a K3s config may carry.
func installsAnyUpstreamPatch(provider string, managed bool) bool {
	if managed {
		return false
	}
	switch provider {
	case constants.CloudProviderHetzner, constants.CloudProviderAzure, constants.CloudProviderAWS,
		constants.CloudProviderBareMetal:
		return true
	}
	return false
}

// keepCurrentPatch reports whether current, a patch of newest's minor version, can stay : it's
// older than newest, or newer while newest is the stale built-in copy.
func keepCurrentPatch(versions parser.K8sVersions, current, newest string) bool {
	cur, errCur := version.ParseSemantic(current)
	row, errRow := version.ParseSemantic(newest)
	if errCur != nil || errRow != nil {
		return false
	}
	if cur.LessThan(row) {
		return true
	}
	return versions.Stale[fmt.Sprintf("%d.%d", row.Major(), row.Minor())]
}
