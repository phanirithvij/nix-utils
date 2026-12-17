package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

//go:embed report.html
var reportHTMLTemplate string

//go:embed report_bands.html
var reportBandsHTMLTemplate string

//go:embed report_telemetry.html
var reportTelemetryHTMLTemplate string

//go:embed report_phosphor.html
var reportPhosphorHTMLTemplate string

var builtinReportUIs = map[string]string{
	"spectrum":  reportHTMLTemplate,
	"bands":     reportBandsHTMLTemplate,
	"telemetry": reportTelemetryHTMLTemplate,
	"phosphor":  reportPhosphorHTMLTemplate,
}

type StatusCounts struct {
	Succeeded  int
	Failed     int
	EvalFailed int
	DepFailed  int
}

type GridCell struct {
	Package  string
	Status   string
	Kind     string // "ok", "fail", "eval", "dep", "none"
	URL      string
	AlphaIdx int
	IssueIdx int
}

type ChannelRow struct {
	Channel string
	Cells   []GridCell
}

type ArchBand struct {
	Start     int
	End       int
	Width     int
	SlotWidth int
	FirstPkg  string
	LastPkg   string
	Rows      []ChannelRow
}

type ArchGrid struct {
	Name     string
	Packages []string
	Rows     []ChannelRow
	Counts   StatusCounts
}

// Bands splits an architecture's package columns into fixed-width visual bands
// so each vertical capsule stays readable instead of shrinking to hairlines.
func (a ArchGrid) Bands(size int) []ArchBand {
	n := len(a.Packages)
	if n == 0 || size <= 0 {
		return nil
	}
	var bands []ArchBand
	for start := 0; start < n; start += size {
		end := min(start+size, n)
		rows := make([]ChannelRow, 0, len(a.Rows))
		for _, r := range a.Rows {
			rows = append(rows, ChannelRow{
				Channel: r.Channel,
				Cells:   r.Cells[start:end],
			})
		}
		bands = append(bands, ArchBand{
			Start:     start + 1,
			End:       end,
			Width:     end - start,
			SlotWidth: size,
			FirstPkg:  a.Packages[start],
			LastPkg:   a.Packages[end-1],
			Rows:      rows,
		})
	}
	return bands
}

type IssueRow struct {
	Package  string
	Channel  string
	Platform string
	Status   string
	Kind     string
	URL      string
	ShortURL string
}

type ReportView struct {
	Title       string
	GeneratedAt string
	Channels    []string
	Archs       []ArchGrid
	Totals      StatusCounts
	Issues      []IssueRow
}

// classifyStatus maps raw Hydra/cache/eval statuses into the 4 visual UI categories.
func classifyStatus(status string) string {
	switch status {
	case "Succeeded":
		return "ok"
	case "Dependency failed":
		return "dep"
	case "Eval failed", "Aborted", "Unsupported system":
		return "eval"
	case "Cancelled", "No data", "No recent data", "":
		return "none"
	default:
		return "fail"
	}
}

func severityRank(kind string) int {
	switch kind {
	case "fail":
		return 0
	case "eval":
		return 1
	case "dep":
		return 2
	case "ok":
		return 3
	default:
		return 4
	}
}

// buildReportView pivots flat CheckEntry records into one package x channel grid per architecture.
func buildReportView(title string, entries []CheckEntry) ReportView {
	channelOrder := []string{"master", "nixos-unstable", "nixos-26.11", "nixos-26.05"}
	archOrder := []string{"x86_64-linux", "aarch64-linux", "aarch64-darwin"}

	seenChannels := make(map[string]bool)
	seenArchs := make(map[string]bool)

	type key struct {
		arch    string
		channel string
		pkg     string
	}
	lookup := make(map[key]CheckEntry, len(entries))
	pkgsByArch := make(map[string]map[string]bool)

	for _, e := range entries {
		if e.Platform == "x86_64-darwin" {
			continue
		}
		seenChannels[e.Channel] = true
		seenArchs[e.Platform] = true
		lookup[key{arch: e.Platform, channel: e.Channel, pkg: e.Package}] = e
		if pkgsByArch[e.Platform] == nil {
			pkgsByArch[e.Platform] = make(map[string]bool)
		}
		pkgsByArch[e.Platform][e.Package] = true
	}

	var channels []string
	for _, ch := range channelOrder {
		if seenChannels[ch] {
			channels = append(channels, ch)
		}
	}
	for ch := range seenChannels {
		if !slices.Contains(channels, ch) {
			channels = append(channels, ch)
		}
	}

	var archs []string
	for _, a := range archOrder {
		if seenArchs[a] {
			archs = append(archs, a)
		}
	}
	for a := range seenArchs {
		if !slices.Contains(archs, a) {
			archs = append(archs, a)
		}
	}

	var totals StatusCounts
	var issues []IssueRow
	var archGrids []ArchGrid

	for _, arch := range archs {
		pkgSet := pkgsByArch[arch]
		alphaNames := make([]string, 0, len(pkgSet))
		for p := range pkgSet {
			alphaNames = append(alphaNames, p)
		}
		sort.Strings(alphaNames)

		alphaIdxMap := make(map[string]int, len(alphaNames))
		for i, name := range alphaNames {
			alphaIdxMap[name] = i
		}

		// Compute worst severity across channels per package so issues sort to the left by default.
		worstRank := make(map[string]int, len(alphaNames))
		for _, pkg := range alphaNames {
			best := 99
			for _, ch := range channels {
				if e, ok := lookup[key{arch: arch, channel: ch, pkg: pkg}]; ok {
					r := severityRank(classifyStatus(e.Status))
					if r < best {
						best = r
					}
				}
			}
			worstRank[pkg] = best
		}

		issueOrdered := slices.Clone(alphaNames)
		sort.SliceStable(issueOrdered, func(i, j int) bool {
			ri, rj := worstRank[issueOrdered[i]], worstRank[issueOrdered[j]]
			if ri != rj {
				return ri < rj
			}
			return issueOrdered[i] < issueOrdered[j]
		})

		issueIdxMap := make(map[string]int, len(issueOrdered))
		for i, name := range issueOrdered {
			issueIdxMap[name] = i
		}

		var archCounts StatusCounts
		var rows []ChannelRow

		for _, ch := range channels {
			// Skip channels that have no entries at all for this arch (e.g. nixos-unstable on aarch64-darwin).
			hasAny := false
			for _, pkg := range issueOrdered {
				if _, ok := lookup[key{arch: arch, channel: ch, pkg: pkg}]; ok {
					hasAny = true
					break
				}
			}
			if !hasAny {
				continue
			}

			cells := make([]GridCell, 0, len(issueOrdered))
			for _, pkg := range issueOrdered {
				e, ok := lookup[key{arch: arch, channel: ch, pkg: pkg}]
				if !ok {
					cells = append(cells, GridCell{
						Package:  pkg,
						Status:   "N/A",
						Kind:     "none",
						AlphaIdx: alphaIdxMap[pkg],
						IssueIdx: issueIdxMap[pkg],
					})
					continue
				}

				kind := classifyStatus(e.Status)
				switch kind {
				case "ok":
					archCounts.Succeeded++
					totals.Succeeded++
				case "fail":
					archCounts.Failed++
					totals.Failed++
				case "eval":
					archCounts.EvalFailed++
					totals.EvalFailed++
				case "dep":
					archCounts.DepFailed++
					totals.DepFailed++
				}

				if kind == "fail" || kind == "eval" || kind == "dep" {
					issues = append(issues, IssueRow{
						Package:  pkg,
						Channel:  ch,
						Platform: arch,
						Status:   e.Status,
						Kind:     kind,
						URL:      e.URL,
						ShortURL: strings.TrimPrefix(e.URL, "https://"),
					})
				}

				cells = append(cells, GridCell{
					Package:  pkg,
					Status:   e.Status,
					Kind:     kind,
					URL:      e.URL,
					AlphaIdx: alphaIdxMap[pkg],
					IssueIdx: issueIdxMap[pkg],
				})
			}

			rows = append(rows, ChannelRow{
				Channel: ch,
				Cells:   cells,
			})
		}

		archGrids = append(archGrids, ArchGrid{
			Name:     arch,
			Packages: issueOrdered,
			Rows:     rows,
			Counts:   archCounts,
		})
	}

	sort.SliceStable(issues, func(i, j int) bool {
		ri, rj := severityRank(issues[i].Kind), severityRank(issues[j].Kind)
		if ri != rj {
			return ri < rj
		}
		if issues[i].Package != issues[j].Package {
			return issues[i].Package < issues[j].Package
		}
		if issues[i].Channel != issues[j].Channel {
			return issues[i].Channel < issues[j].Channel
		}
		return issues[i].Platform < issues[j].Platform
	})

	return ReportView{
		Title:       title,
		GeneratedAt: time.Now().UTC().Format("2006-01-02 15:04 UTC"),
		Channels:    channels,
		Archs:       archGrids,
		Totals:      totals,
		Issues:      issues,
	}
}

func renderHTMLReport(outPath, title string, entries []CheckEntry) error {
	return renderHTMLReportWithOptions(outPath, title, "spectrum", "", entries)
}

func renderHTMLReportWithOptions(outPath, title, uiName, templatePath string, entries []CheckEntry) error {
	tmplText := ""
	if templatePath != "" {
		raw, err := os.ReadFile(templatePath)
		if err != nil {
			return fmt.Errorf("reading template %s: %w", templatePath, err)
		}
		tmplText = string(raw)
	} else {
		var ok bool
		tmplText, ok = builtinReportUIs[uiName]
		if !ok {
			return fmt.Errorf("unknown UI %q (choose: spectrum, bands, telemetry, phosphor)", uiName)
		}
	}

	tmpl, err := template.New("report").Parse(tmplText)
	if err != nil {
		return fmt.Errorf("parsing HTML template: %w", err)
	}

	if dir := filepath.Dir(outPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("creating output directory %s: %w", dir, err)
		}
	}

	f, err := os.Create(outPath)
	if err != nil {
		return fmt.Errorf("creating %s: %w", outPath, err)
	}
	defer f.Close()

	view := buildReportView(title, entries)
	if err := tmpl.Execute(f, view); err != nil {
		return fmt.Errorf("executing HTML template: %w", err)
	}
	return nil
}

// runReportSubcommand implements `hydra-build-status report ...`.
// It can either render an existing JSON report (`-in status.json`) or run checks
// live via `--team ngi` / `-f packages.json` and render HTML directly.
func runReportSubcommand(args []string) int {
	fs := flag.NewFlagSet("report", flag.ExitOnError)

	var (
		inFile        string
		outFile       string
		jsonOut       string
		title         string
		uiName        string
		templatePath  string
		team          string
		pkgsFile      string
		channelsFlag  string
		platformsFlag string
		userAgent     string
		channelsURL   string
		cacheURL      string
		hydraURL      string
		workers       int
		evalWorkers   int
		hydraInterval time.Duration
		showBroken    bool
		verbose       bool
		sources       stringListFlag
	)

	fs.StringVar(&inFile, "in", "", "Existing JSON results file produced by `hydra-build-status --format json`")
	fs.StringVar(&outFile, "out", "dist/index.html", "Output HTML file path")
	fs.StringVar(&jsonOut, "json-out", "", "Optional path to also write raw JSON entries when running live checks")
	fs.StringVar(&title, "title", "NGI · Nixpkgs Hydra Build Matrix", "Dashboard page title")
	fs.StringVar(&uiName, "ui", "spectrum", "Built-in UI preset: spectrum, bands, telemetry, phosphor")
	fs.StringVar(&templatePath, "template", "", "Path to a custom Go HTML template overriding -ui")

	fs.StringVar(&team, "team", "", "Nixpkgs team to evaluate live if -in is not provided")
	fs.StringVar(&pkgsFile, "file", "", "Pre-generated packages JSON file if -in is not provided")
	fs.StringVar(&channelsFlag, "channels", "master,nixos-unstable,nixos-26.11,nixos-26.05", "Comma-separated channels to check")
	fs.StringVar(&platformsFlag, "platforms", strings.Join(defaultPlatforms, ","), "Comma-separated platforms (x86_64-darwin is always ignored)")
	fs.StringVar(&userAgent, "user-agent", defaultUserAgent, "HTTP User-Agent string")
	fs.StringVar(&channelsURL, "channels-url", defaultChannelsURL, "Base URL for NixOS channels store-paths.xz")
	fs.StringVar(&cacheURL, "cache-url", defaultCacheURL, "Nix binary cache URL")
	fs.StringVar(&hydraURL, "hydra-url", defaultHydraURL, "Hydra base URL")
	fs.IntVar(&workers, "workers", 16, "Concurrency for narinfo HEAD checks")
	fs.IntVar(&evalWorkers, "eval-workers", 2, "Concurrency for nix eval across channels")
	fs.DurationVar(&hydraInterval, "hydra-interval", time.Second, "Minimum interval between Hydra requests")
	fs.BoolVar(&showBroken, "show-broken", false, "Include meta.broken packages during --team evaluation")
	fs.BoolVar(&verbose, "verbose", false, "Print progress details to stderr")
	fs.Var(&sources, "source", "Override nixpkgs source for a channel, e.g. --source master=/path/to/nixpkgs")

	_ = fs.Parse(args)

	var entries []CheckEntry
	if inFile != "" {
		data, err := os.ReadFile(inFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading %s: %v\n", inFile, err)
			return 2
		}
		if err := json.Unmarshal(data, &entries); err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing %s: %v\n", inFile, err)
			return 2
		}
	} else {
		if team == "" && pkgsFile == "" {
			fmt.Fprintln(os.Stderr, "Error: `report` requires either -in <results.json>, --team <name>, or --file <packages.json>.")
			fs.Usage()
			return 2
		}

		cfg := Config{
			Team:          team,
			File:          pkgsFile,
			Channels:      splitCSV(channelsFlag, false),
			Platforms:     splitCSV(platformsFlag, true),
			ShowBroken:    showBroken,
			Project:       "nixpkgs",
			Jobset:        "unstable",
			UserAgent:     userAgent,
			ChannelsURL:   strings.TrimRight(channelsURL, "/"),
			CacheURL:      strings.TrimRight(cacheURL, "/"),
			HydraURL:      strings.TrimRight(hydraURL, "/"),
			Workers:       workers,
			EvalWorkers:   max(1, evalWorkers),
			HydraInterval: hydraInterval,
			Verbose:       verbose,
			SourceMap:     parseSourceOverrides(sources),
		}

		ctx := context.Background()
		cache := newCacheLookup(cfg.ChannelsURL, cfg.CacheURL, cfg.UserAgent, cfg.Workers)
		hydra := newHydraClient(cfg.HydraURL, cfg.UserAgent, cfg.HydraInterval)

		var err error
		if cfg.Team != "" {
			entries, err = runTeamMultiChannel(ctx, cfg, cache, hydra)
		} else {
			entries, err = runSingleFile(ctx, cfg, cache, hydra)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 2
		}

		if jsonOut != "" {
			if err := writeJSONFile(jsonOut, entries); err != nil {
				fmt.Fprintf(os.Stderr, "Error writing JSON: %v\n", err)
				return 2
			}
		}
	}

	if err := renderHTMLReportWithOptions(outFile, title, uiName, templatePath, entries); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 2
	}
	fmt.Fprintf(os.Stderr, "Wrote HTML report to %s (%d entries)\n", outFile, len(entries))
	return 0
}
