// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// k8scompat regenerates pkg/compatibility/k8s-compatibility.yaml from :
//   - KubeAid's highest release : the Cluster API and BYOH versions its capi-cluster chart pins,
//     and the kube-prometheus releases it vendors;
//   - Cluster API's versions page, on main and on the pinned release's branch;
//   - kube-prometheus's README, for the Kubernetes versions each release supports;
//   - quay.io, for the BYOH agent bundle's digest.
//
// Rows it can't fetch again, like Cluster API releases no longer on the versions page, are kept.
// When a source can't be reached, it keeps the file as it is. Run it with `make fetch-k8s-eol`.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/Obmondo/clusteraid/pkg/compatibility"
)

const filePath = "pkg/compatibility/k8s-compatibility.yaml"

// Sources, overridable for a fork of KubeAid.
var (
	kubeAidRepo        = envOr("KUBEAID_REPO", "Obmondo/KubeAid")
	githubAPI          = envOr("GITHUB_API_URL", "https://api.github.com")
	githubRaw          = envOr("GITHUB_RAW_URL", "https://raw.githubusercontent.com")
	clusterAPIVersions = "kubernetes-sigs/cluster-api/%s/docs/book/src/reference/versions.md"
	kubePrometheusDocs = "prometheus-operator/kube-prometheus/main/README.md"
	caphDocs           = "syself/cluster-api-provider-hetzner/main/docs/caph/01-getting-started/01-introduction.md"
	byohAgentTagsURL   = "https://quay.io/api/v1/repository/platform9/cluster-api-provider-bringyourownhost/agent/tag/?onlyActiveTags=true&specificTag="
)

func main() {
	current, err := os.ReadFile(filePath)
	if err != nil {
		log.Fatalf("k8scompat: reading %s: %v", filePath, err)
	}
	existing, err := compatibility.Parse(current)
	if err != nil {
		log.Fatalf("k8scompat: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	refreshed, notes, err := refresh(ctx, existing)
	cancel()
	if err != nil {
		// Fails, so make check-k8s-eol and the version bump's hook don't pass on stale data.
		log.Fatalf("k8scompat: %v, keeping %s", err, filePath)
	}
	for _, note := range notes {
		log.Printf("k8scompat: %s", note)
	}
	if err := writeNotes(os.Getenv("GITHUB_OUTPUT"), notes); err != nil {
		log.Fatalf("k8scompat: %v", err)
	}

	out := render(refreshed)
	// clusteraid loads it at startup : a file it can't load, like a "v43.0.0" release, mustn't ship.
	if _, err := compatibility.Parse(out); err != nil {
		log.Fatalf("k8scompat: the refreshed file doesn't load: %v, keeping %s", err, filePath)
	}
	if string(out) == string(current) {
		return
	}
	if err := os.WriteFile(filePath, out, 0o600); err != nil {
		log.Fatalf("k8scompat: writing %s: %v", filePath, err)
	}
	log.Printf("k8scompat: refreshed %s", filePath)
}

// refresh fetches every source, and returns the file they make with notes for the reviewer.
func refresh(ctx context.Context, existing compatibility.File) (compatibility.File, []string, error) {
	var notes []string
	release, err := latestKubeAidRelease(ctx)
	if err != nil {
		return compatibility.File{}, nil, err
	}

	values, err := fetch(ctx, fmt.Sprintf("%s/%s/%s/argocd-helm-charts/capi-cluster/values.yaml", githubRaw, kubeAidRepo, release))
	if err != nil {
		return compatibility.File{}, nil, err
	}
	pins, err := parseCAPIClusterValues(values)
	if err != nil {
		return compatibility.File{}, nil, err
	}
	clusterAPI, byohVersion := pins.ClusterAPI, pins.BYOH

	byoh := existing.KubeAid.BYOH
	if byohVersion != byoh.Version {
		digest, err := byohAgentDigest(ctx, byohVersion)
		if err != nil {
			return compatibility.File{}, nil, err
		}
		byoh = compatibility.BYOH{Version: byohVersion, AgentBundleDigest: digest}
		notes = append(notes, "BYOH moved to "+byohVersion+" : check the agent bundle digest")
	}

	// Each release line's rows come from main's page when it has the line, else from the pinned
	// release's branch, else stay : a release branch's own page can lag main's, and main drops
	// lines it no longer supports.
	pinned := version.MustParseSemantic(clusterAPI)
	var pages [][]compatibility.ClusterAPIRow
	for _, branch := range []string{"main", fmt.Sprintf("release-%d.%d", pinned.Major(), pinned.Minor())} {
		page, err := fetch(ctx, githubRaw+"/"+fmt.Sprintf(clusterAPIVersions, branch))
		if err != nil {
			return compatibility.File{}, nil, err
		}
		parsed := parseClusterAPITable(page)
		if len(parsed) == 0 {
			return compatibility.File{}, nil, fmt.Errorf("found no Kubernetes versions in Cluster API's versions page on %s : "+
				"has its table changed?", branch)
		}
		pages = append(pages, parsed)
	}
	rows := rowsByLine(existing.ClusterAPI, pages...)

	// CAPH limits Kubernetes below Cluster API's own ; CAPA and CAPZ support what their Cluster API
	// does, as their READMEs say, so they get no rows. CAPH's table has a column per release line,
	// like v1.1.x, read from main : each row starts at the line's .0, as the table doesn't say
	// which patch added a version.
	caphPage, err := fetch(ctx, githubRaw+"/"+caphDocs)
	if err != nil {
		return compatibility.File{}, nil, err
	}
	caphRows := parseProviderK8sTable(caphPage)
	if len(caphRows) == 0 {
		return compatibility.File{}, nil, errors.New("found no Kubernetes versions in CAPH's compatibility table : " +
			"has it changed?")
	}
	providers := map[string][]compatibility.ClusterAPIRow{
		compatibility.ProviderCAPH: rowsByLine(existing.Providers[compatibility.ProviderCAPH], caphRows),
	}

	vendored, err := kubeAidKubePrometheusReleases(ctx, release)
	if err != nil {
		return compatibility.File{}, nil, err
	}
	readme, err := fetch(ctx, githubRaw+"/"+kubePrometheusDocs)
	if err != nil {
		return compatibility.File{}, nil, err
	}
	supported, window := parseKubePrometheusTable(readme)
	if len(supported) == 0 {
		return compatibility.File{}, nil, errors.New("found no releases in kube-prometheus's README compatibility " +
			"table : has it changed?")
	}
	kubePrometheus := map[string][]string{}
	for _, release := range vendored {
		parsed, err := version.ParseSemantic(release)
		if err != nil {
			continue
		}
		branch := fmt.Sprintf("release-%d.%d", parsed.Major(), parsed.Minor())
		switch minors, ok := supported[branch]; {
		case ok:
			minors = mergeKubePrometheusMinors(existing.KubePrometheus[release], minors, window)
			kubePrometheus[release] = minors
			if !slices.Equal(minors, existing.KubePrometheus[release]) {
				notes = append(notes, "kube-prometheus "+release+" : check its Kubernetes versions against kube-prometheus's README")
			}
		case len(existing.KubePrometheus[release]) > 0:
			kubePrometheus[release] = existing.KubePrometheus[release]
		default:
			kubePrometheus[release] = []string{}
			notes = append(notes, "kube-prometheus "+release+" isn't in kube-prometheus's README : commit its "+
				"Kubernetes versions to k8s-compatibility.yaml on main, as this branch is rebuilt every day")
		}
	}

	// A release KubeAid no longer vendors stays : clusters on an older KubeAid may pin it, and
	// validation reads its Kubernetes versions on every command. Bootstrap checks their clone has it.
	for release, minors := range existing.KubePrometheus {
		if _, ok := kubePrometheus[release]; !ok {
			kubePrometheus[release] = minors
		}
	}

	file := compatibility.File{
		KubeAid: compatibility.KubeAid{
			Release: release, ClusterAPI: clusterAPI, Providers: pins.Providers, BYOH: byoh,
		},
		ClusterAPI:     rows,
		KubePrometheus: kubePrometheus,
		Providers:      providers,
	}
	// Fails the refresh, so the daily pull request doesn't ship a KubeAid whose caps would drop.
	if err := file.CheckPins(); err != nil {
		return compatibility.File{}, nil, err
	}
	return file, notes, nil
}

// latestKubeAidRelease is KubeAid's highest release. Not GitHub's "latest" : that's the one
// published last, and a backport to an older line would move the file back.
func latestKubeAidRelease(ctx context.Context) (string, error) {
	body, err := fetch(ctx, fmt.Sprintf("%s/repos/%s/releases?per_page=100", githubAPI, kubeAidRepo))
	if err != nil {
		return "", err
	}
	return highestRelease(body)
}

// highestRelease is the highest release in GitHub's list of releases, body, leaving out drafts,
// pre-releases and tags that aren't versions.
func highestRelease(body []byte) (string, error) {
	var releases []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return "", fmt.Errorf("reading KubeAid's releases: %w", err)
	}
	highest, tag := (*version.Version)(nil), ""
	for _, release := range releases {
		parsed, err := version.ParseSemantic(release.TagName)
		if release.Draft || release.Prerelease || err != nil || parsed.PreRelease() != "" {
			continue
		}
		if highest == nil || parsed.GreaterThan(highest) {
			highest, tag = parsed, release.TagName
		}
	}
	if tag == "" {
		return "", errors.New("KubeAid has no release")
	}
	return tag, nil
}

func kubeAidKubePrometheusReleases(ctx context.Context, release string) ([]string, error) {
	body, err := fetch(ctx, fmt.Sprintf("%s/repos/%s/contents/build/kube-prometheus/libraries?ref=%s",
		githubAPI, kubeAidRepo, release))
	if err != nil {
		return nil, err
	}
	var entries []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, fmt.Errorf("listing KubeAid %s's kube-prometheus releases: %w", release, err)
	}
	var releases []string
	for _, entry := range entries {
		if entry.Type == "dir" && strings.HasPrefix(entry.Name, "v") {
			releases = append(releases, entry.Name)
		}
	}
	if len(releases) == 0 {
		return nil, fmt.Errorf("KubeAid %s vendors no kube-prometheus release", release)
	}
	return releases, nil
}

func byohAgentDigest(ctx context.Context, tag string) (string, error) {
	body, err := fetch(ctx, byohAgentTagsURL+tag)
	if err != nil {
		return "", err
	}
	var tags struct {
		Tags []struct {
			Name   string `json:"name"`
			Digest string `json:"manifest_digest"`
		} `json:"tags"`
	}
	if err := json.Unmarshal(body, &tags); err != nil {
		return "", fmt.Errorf("reading the BYOH agent bundle's tags: %w", err)
	}
	for _, t := range tags.Tags {
		if t.Name == tag && strings.HasPrefix(t.Digest, "sha256:") {
			return t.Digest, nil
		}
	}
	return "", fmt.Errorf("quay.io has no BYOH agent bundle %s", tag)
}

// parseCAPIClusterValues reads the pins with compatibility.ParseCAPIClusterValues, and requires
// each one : the file is built from them.
func parseCAPIClusterValues(content []byte) (compatibility.CAPIClusterPins, error) {
	pins, err := compatibility.ParseCAPIClusterValues(content)
	if err != nil {
		return compatibility.CAPIClusterPins{}, err
	}
	if _, err := version.ParseSemantic(pins.ClusterAPI); err != nil {
		return compatibility.CAPIClusterPins{}, fmt.Errorf("KubeAid's capi-cluster values: global.clusterAPI.version: %w", err)
	}
	if pins.BYOH == "" {
		return compatibility.CAPIClusterPins{}, errors.New("KubeAid's capi-cluster values have no global.byoh.version")
	}
	for _, name := range []string{compatibility.ProviderCAPA, compatibility.ProviderCAPH, compatibility.ProviderCAPZ} {
		if _, err := version.ParseSemantic(pins.Providers[name]); err != nil {
			return compatibility.CAPIClusterPins{}, fmt.Errorf("KubeAid's capi-cluster values: global.%s.version: %w", name, err)
		}
	}
	return pins, nil
}

var (
	providerLine   = regexp.MustCompile("`(v\\d+\\.\\d+)\\.x`")
	kubernetesXRow = regexp.MustCompile(`Kubernetes (1\.\d+)\.x`)
)

// parseProviderK8sTable reads an infrastructure provider's "versions of Kubernetes" table, like
// CAPH's : a column per release line ("v1.1.x"), a row per Kubernetes minor version. Only ✅,
// tested, counts : ❔ is "should work, but we weren't able to test it".
func parseProviderK8sTable(page []byte) []compatibility.ClusterAPIRow {
	var lines []string
	var rows []compatibility.ClusterAPIRow
	for _, line := range strings.Split(string(page), "\n") {
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if headers := providerLine.FindAllStringSubmatch(line, -1); len(headers) > 0 {
			lines = nil
			for _, cell := range cells[1:] {
				column := ""
				if m := providerLine.FindStringSubmatch(cell); m != nil {
					column = m[1]
				}
				lines = append(lines, column)
			}
			continue
		}
		k8s := kubernetesXRow.FindStringSubmatch(cells[0])
		if k8s == nil {
			continue
		}
		for i, cell := range cells[1:] {
			if i < len(lines) && lines[i] != "" && strings.Contains(cell, "✅") {
				rows = append(rows, compatibility.ClusterAPIRow{From: lines[i] + ".0", Kubernetes: "v" + k8s[1]})
			}
		}
	}
	return reduceClusterAPIRows(rows)
}

// rowsByLine takes each release line's rows (v1.13 for v1.13.6) from the first of pages that has
// the line, else keeps existing's : a page can drop a line, or lag another.
func rowsByLine(existing []compatibility.ClusterAPIRow, pages ...[]compatibility.ClusterAPIRow) []compatibility.ClusterAPIRow {
	taken := map[string]bool{}
	var rows []compatibility.ClusterAPIRow
	for _, page := range pages {
		pageLines := map[string]bool{}
		for _, row := range page {
			if line := releaseLine(row.From); !taken[line] {
				rows = append(rows, row)
				pageLines[line] = true
			}
		}
		for line := range pageLines {
			taken[line] = true
		}
	}
	for _, row := range existing {
		if !taken[releaseLine(row.From)] {
			rows = append(rows, row)
		}
	}
	return reduceClusterAPIRows(rows)
}

// releaseLine is a release's minor version line : v1.13 for v1.13.6.
func releaseLine(release string) string {
	parsed := version.MustParseSemantic(release)
	return fmt.Sprintf("v%d.%d", parsed.Major(), parsed.Minor())
}

var (
	kubernetesRow = regexp.MustCompile(`Kubernetes (v1\.\d+)`)
	atLeast       = regexp.MustCompile(`>= *(v\d+\.\d+\.\d+)`)
	minorHeader   = regexp.MustCompile(`^(v\d+\.\d+)\b`)
)

// parseClusterAPITable reads the core provider table of Cluster API's versions page. A cell
// supports both management and workload clusters when it has ✓ without "only workload", from the
// release in ">= v1.13.6", or else from the minor version's .0.
func parseClusterAPITable(page []byte) []compatibility.ClusterAPIRow {
	var (
		inTable bool
		columns []string
		rows    []compatibility.ClusterAPIRow
	)
	for _, line := range strings.Split(string(page), "\n") {
		switch {
		case strings.HasPrefix(line, "### Core provider"):
			inTable = true
			continue
		case inTable && strings.HasPrefix(line, "### "):
			return reduceClusterAPIRows(rows)
		case !inTable || !strings.HasPrefix(line, "|"):
			continue
		}

		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if columns == nil {
			for _, cell := range cells[1:] {
				columns = append(columns, minorHeader.FindString(strings.TrimSpace(cell)))
			}
			continue
		}
		k8s := kubernetesRow.FindStringSubmatch(cells[0])
		if k8s == nil {
			continue
		}
		for i, cell := range cells[1:] {
			if i >= len(columns) || columns[i] == "" || !strings.Contains(cell, "✓") ||
				strings.Contains(cell, "only workload") {
				continue
			}
			from := columns[i] + ".0"
			if m := atLeast.FindStringSubmatch(cell); m != nil {
				from = m[1]
			}
			rows = append(rows, compatibility.ClusterAPIRow{From: from, Kubernetes: k8s[1]})
		}
	}
	return reduceClusterAPIRows(rows)
}

// reduceClusterAPIRows keeps the newest Kubernetes version of each release, sorted by release.
func reduceClusterAPIRows(rows []compatibility.ClusterAPIRow) []compatibility.ClusterAPIRow {
	newest := map[string]string{}
	for _, row := range rows {
		if current, ok := newest[row.From]; !ok || version.MustParseGeneric(row.Kubernetes).GreaterThan(version.MustParseGeneric(current)) {
			newest[row.From] = row.Kubernetes
		}
	}
	reduced := make([]compatibility.ClusterAPIRow, 0, len(newest))
	for from, k8s := range newest {
		reduced = append(reduced, compatibility.ClusterAPIRow{From: from, Kubernetes: k8s})
	}
	slices.SortFunc(reduced, func(a, b compatibility.ClusterAPIRow) int {
		return compareSemantic(a.From, b.From)
	})
	return reduced
}

var (
	kubePrometheusRelease = regexp.MustCompile("`(release-\\d+\\.\\d+)`")
	kubernetesColumn      = regexp.MustCompile(`Kubernetes (1\.\d+)`)
)

// parseKubePrometheusTable reads kube-prometheus's README compatibility table : the Kubernetes
// minor versions ("v1.37") each release branch ("release-0.19") supports, and the minor versions
// the table has columns for. It only shows a few, the newest : a release's support for older ones
// isn't in it.
func parseKubePrometheusTable(readme []byte) (map[string][]string, []string) {
	supported := map[string][]string{}
	var columns []string
	for _, line := range strings.Split(string(readme), "\n") {
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if columns == nil && strings.Contains(line, "Kubernetes 1.") {
			for _, cell := range cells[1:] {
				minor := ""
				if m := kubernetesColumn.FindStringSubmatch(cell); m != nil {
					minor = "v" + m[1]
				}
				columns = append(columns, minor)
			}
			continue
		}
		release := kubePrometheusRelease.FindStringSubmatch(cells[0])
		if columns == nil || release == nil {
			continue
		}
		minors := []string{}
		for i, cell := range cells[1:] {
			if i < len(columns) && columns[i] != "" && strings.Contains(cell, "✔") {
				minors = append(minors, columns[i])
			}
		}
		supported[release[1]] = minors
	}
	window := []string{}
	for _, column := range columns {
		if column != "" {
			window = append(window, column)
		}
	}
	return supported, window
}

// mergeKubePrometheusMinors is fetched, the minor versions the README's table has columns for, plus
// the existing ones outside them : the table moving on to newer columns doesn't mean a release
// stopped supporting the older ones.
func mergeKubePrometheusMinors(existing, fetched, window []string) []string {
	merged := slices.Clone(fetched)
	for _, minor := range existing {
		if !slices.Contains(window, minor) && !slices.Contains(merged, minor) {
			merged = append(merged, minor)
		}
	}
	slices.SortFunc(merged, func(a, b string) int {
		switch va, vb := version.MustParseGeneric(a), version.MustParseGeneric(b); {
		case va.LessThan(vb):
			return -1
		case vb.LessThan(va):
			return 1
		}
		return 0
	})
	return merged
}

// writeNotes adds the notes for the reviewer to githubOutput, the GITHUB_OUTPUT file of a GitHub
// Actions step, as "notes" : the refresh workflow puts them in the pull request. Without it, they're
// only logged.
func writeNotes(githubOutput string, notes []string) error {
	if githubOutput == "" {
		return nil
	}
	// GITHUB_OUTPUT is the file GitHub Actions gives the step.
	file, err := os.OpenFile(filepath.Clean(githubOutput), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600) //nolint:gosec
	if err != nil {
		return fmt.Errorf("writing the notes to GITHUB_OUTPUT: %w", err)
	}
	defer file.Close()
	var b strings.Builder
	b.WriteString("notes<<K8SCOMPAT_NOTES\n")
	for _, note := range notes {
		b.WriteString("- " + note + "\n")
	}
	b.WriteString("K8SCOMPAT_NOTES\n")
	_, err = file.WriteString(b.String())
	return err
}

// render writes the file in a fixed layout, so refreshing it only changes what changed.
func render(file compatibility.File) []byte {
	var b strings.Builder
	b.WriteString(`# Generated by ` + "`make fetch-k8s-eol`" + ` (tools/generators/k8scompat). The daily refresh workflow opens a
# pull request when it changes : check the kube-prometheus lists against kube-prometheus's README
# before merging, as they're read from its compatibility table.

# The KubeAid release this clusteraid is built against, and what it pins.
kubeaid:
`)
	fmt.Fprintf(&b, "  release: %s\n  clusterAPI: %s\n", file.KubeAid.Release, file.KubeAid.ClusterAPI)
	if len(file.KubeAid.Providers) > 0 {
		b.WriteString("  # The infrastructure providers its capi-cluster chart pins.\n  providers:\n")
		for _, name := range sortedKeys(file.KubeAid.Providers) {
			fmt.Fprintf(&b, "    %s: %s\n", name, file.KubeAid.Providers[name])
		}
	}
	fmt.Fprintf(&b, "  byoh:\n    version: %s\n", file.KubeAid.BYOH.Version)
	b.WriteString("    # The agent bundle's digest for that version : it's installed as root, and tags can be moved.\n")
	fmt.Fprintf(&b, "    agentBundleDigest: %s\n", file.KubeAid.BYOH.AgentBundleDigest)
	b.WriteString(`
# The newest Kubernetes minor version each Cluster API release supports for management and
# workload clusters, from Cluster API's docs/book/src/reference/versions.md. A release supports
# the newest row of its minor version it's at least the "from" of.
clusterAPI:
`)
	for _, row := range file.ClusterAPI {
		fmt.Fprintf(&b, "  - from: %s\n    kubernetes: %s\n", row.From, row.Kubernetes)
	}
	b.WriteString(`
# The Kubernetes minor versions each kube-prometheus release KubeAid vendors supports, from
# kube-prometheus's README.
kubePrometheus:
`)
	releases := make([]string, 0, len(file.KubePrometheus))
	for release := range file.KubePrometheus {
		releases = append(releases, release)
	}
	slices.SortFunc(releases, compareSemantic)
	for _, release := range releases {
		fmt.Fprintf(&b, "  %s: [%s]\n", release, strings.Join(file.KubePrometheus[release], ", "))
	}
	if len(file.Providers) > 0 {
		b.WriteString(`
# The newest Kubernetes minor version each infrastructure provider release supports, when it limits
# Kubernetes below Cluster API's own, from the provider's compatibility table (only tested ones
# count). Its columns are per release line, like v1.1.x, so each row starts at the line's .0. A
# provider without rows, like CAPA and CAPZ, supports whatever its Cluster API does.
providers:
`)
		for _, name := range sortedKeys(file.Providers) {
			fmt.Fprintf(&b, "  %s:\n", name)
			for _, row := range file.Providers[name] {
				fmt.Fprintf(&b, "    - from: %s\n      kubernetes: %s\n", row.From, row.Kubernetes)
			}
		}
	}
	return []byte(b.String())
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func compareSemantic(a, b string) int {
	switch va, vb := version.MustParseSemantic(a), version.MustParseSemantic(b); {
	case va.LessThan(vb):
		return -1
	case vb.LessThan(va):
		return 1
	}
	return 0
}

// fetch GETs url, with GITHUB_TOKEN for the GitHub API when it's set : CI shares the
// unauthenticated rate limit with other jobs.
func fetch(ctx context.Context, url string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" && strings.HasPrefix(url, githubAPI) {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if strings.HasPrefix(url, githubAPI) &&
			(response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests) {
			return nil, fmt.Errorf("HTTP %d from %s : most likely GitHub's rate limit, set GITHUB_TOKEN, like "+
				"GITHUB_TOKEN=$(gh auth token)", response.StatusCode, url)
		}
		return nil, fmt.Errorf("HTTP %d from %s", response.StatusCode, url)
	}
	return io.ReadAll(io.LimitReader(response.Body, 4<<20))
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
