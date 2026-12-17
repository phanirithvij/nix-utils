package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// PlatformRoute maps one (channel, architecture) pair to its Hydra jobset
// and matching channels.nixos.org channel for store-paths.xz lookups.
type PlatformRoute struct {
	HydraProject string
	HydraJobset  string
	JobPrefix    string // "nixpkgs." for nixos/* jobsets, "" for nixpkgs/*
	ChannelName  string // e.g. "nixos-26.11" -> channels.nixos.org/<name>/store-paths.xz
	EvalURL      string // Nixpkgs tarball URL for team evaluation
	CheckEOL     bool   // Skip cleanly when Hydra marks the jobset disabled/hidden
}

// ChannelTarget defines a release stream and its supported architectures
// (excluding x86_64-darwin everywhere; tracking x86_64-linux, aarch64-linux, aarch64-darwin).
type ChannelTarget struct {
	Name   string
	Routes map[string]PlatformRoute
}

var defaultPlatforms = []string{"x86_64-linux", "aarch64-linux", "aarch64-darwin"}

var defaultChannels = []ChannelTarget{
	{
		Name: "master",
		Routes: map[string]PlatformRoute{
			"x86_64-linux": {
				HydraProject: "nixpkgs",
				HydraJobset:  "unstable",
				ChannelName:  "nixpkgs-unstable",
				EvalURL:      "https://github.com/NixOS/nixpkgs/archive/master.tar.gz",
			},
			"aarch64-linux": {
				HydraProject: "nixpkgs",
				HydraJobset:  "unstable",
				ChannelName:  "nixpkgs-unstable",
				EvalURL:      "https://github.com/NixOS/nixpkgs/archive/master.tar.gz",
			},
			"aarch64-darwin": {
				HydraProject: "nixpkgs",
				HydraJobset:  "unstable",
				ChannelName:  "nixpkgs-unstable",
				EvalURL:      "https://github.com/NixOS/nixpkgs/archive/master.tar.gz",
			},
		},
	},
	{
		Name: "nixos-unstable",
		Routes: map[string]PlatformRoute{
			"x86_64-linux": {
				HydraProject: "nixos",
				HydraJobset:  "unstable",
				JobPrefix:    "nixpkgs.",
				ChannelName:  "nixos-unstable",
				EvalURL:      "https://channels.nixos.org/nixos-unstable/nixexprs.tar.xz",
			},
			"aarch64-linux": {
				HydraProject: "nixos",
				HydraJobset:  "unstable",
				JobPrefix:    "nixpkgs.",
				ChannelName:  "nixos-unstable",
				EvalURL:      "https://channels.nixos.org/nixos-unstable/nixexprs.tar.xz",
			},
		},
	},
	{
		Name: "nixos-26.11",
		Routes: map[string]PlatformRoute{
			"x86_64-linux": {
				HydraProject: "nixos",
				HydraJobset:  "release-26.11",
				JobPrefix:    "nixpkgs.",
				ChannelName:  "nixos-26.11",
				EvalURL:      "https://channels.nixos.org/nixos-26.11/nixexprs.tar.xz",
			},
			"aarch64-linux": {
				HydraProject: "nixos",
				HydraJobset:  "release-26.11",
				JobPrefix:    "nixpkgs.",
				ChannelName:  "nixos-26.11",
				EvalURL:      "https://channels.nixos.org/nixos-26.11/nixexprs.tar.xz",
			},
			"aarch64-darwin": {
				HydraProject: "nixpkgs",
				HydraJobset:  "release-26.11",
				ChannelName:  "nixpkgs-26.11",
				EvalURL:      "https://channels.nixos.org/nixpkgs-26.11/nixexprs.tar.xz",
			},
		},
	},
	{
		Name: "nixos-26.05",
		Routes: map[string]PlatformRoute{
			"x86_64-linux": {
				HydraProject: "nixos",
				HydraJobset:  "release-26.05",
				JobPrefix:    "nixpkgs.",
				ChannelName:  "nixos-26.05",
				EvalURL:      "https://channels.nixos.org/nixos-26.05/nixexprs.tar.xz",
				CheckEOL:     true,
			},
			"aarch64-linux": {
				HydraProject: "nixos",
				HydraJobset:  "release-26.05",
				JobPrefix:    "nixpkgs.",
				ChannelName:  "nixos-26.05",
				EvalURL:      "https://channels.nixos.org/nixos-26.05/nixexprs.tar.xz",
				CheckEOL:     true,
			},
			"aarch64-darwin": {
				HydraProject: "nixpkgs",
				HydraJobset:  "nixpkgs-26.05-darwin",
				ChannelName:  "nixpkgs-26.05-darwin",
				EvalURL:      "https://channels.nixos.org/nixpkgs-26.05-darwin/nixexprs.tar.xz",
				CheckEOL:     true,
			},
		},
	},
}

// selectChannels filters defaultChannels by the requested channel names and skips x86_64-darwin.
func selectChannels(wanted []string) ([]ChannelTarget, error) {
	byName := make(map[string]ChannelTarget, len(defaultChannels))
	for _, ch := range defaultChannels {
		byName[ch.Name] = ch
	}

	if len(wanted) == 0 {
		return defaultChannels, nil
	}

	var result []ChannelTarget
	for _, name := range wanted {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		ch, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("unknown channel %q (supported: master, nixos-unstable, nixos-26.11, nixos-26.05)", name)
		}
		result = append(result, ch)
	}
	return result, nil
}

// hydraJobsetMeta captures the fields Hydra returns for a jobset JSON query.
type hydraJobsetMeta struct {
	Enabled int  `json:"enabled"`
	Visible bool `json:"visible"`
}

// isJobsetActive checks Hydra's jobset metadata so EOL branches (like nixos-26.05
// after retirement) are skipped automatically once Hydra disables or hides them.
func isJobsetActive(ctx context.Context, client *http.Client, hydraURL, project, jobset, userAgent string) (bool, string) {
	url := fmt.Sprintf("%s/jobset/%s/%s", strings.TrimRight(hydraURL, "/"), project, jobset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return true, "" // Don't skip silently on local URL errors
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return true, "" // Transient error: keep active and let main loop handle backoff
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false, "jobset not found (404)"
	}
	if resp.StatusCode != http.StatusOK {
		return true, ""
	}

	var meta hydraJobsetMeta
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return true, ""
	}
	if !meta.Visible {
		return false, "jobset hidden on Hydra (EOL)"
	}
	if meta.Enabled == 0 {
		return false, "jobset disabled on Hydra (EOL)"
	}
	return true, ""
}
