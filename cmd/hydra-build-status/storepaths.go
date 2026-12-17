package main

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mholt/archives"
)

const (
	defaultChannelsURL = "https://channels.nixos.org"
	defaultCacheURL    = "https://cache.nixos.org"
)

// CacheLookup resolves whether package store paths already exist in the NixOS
// binary cache. It checks two fast layers before touching Hydra:
//  1. The channel's bulk store-paths.xz list (decompressed with mholt/archives)
//  2. Concurrent HTTP/2 HEAD requests to cache.nixos.org/<hash>.narinfo
type CacheLookup struct {
	client      *http.Client
	channelsURL string
	cacheURL    string
	userAgent   string
	workers     int

	mu         sync.Mutex
	storeCache map[string]map[string]struct{} // channelName -> set of /nix/store/... paths
}

func newCacheLookup(channelsURL, cacheURL, userAgent string, workers int) *CacheLookup {
	transport := &http.Transport{
		MaxIdleConns:        workers * 2,
		MaxIdleConnsPerHost: workers,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &CacheLookup{
		client: &http.Client{
			Transport: transport,
			Timeout:   5 * time.Minute,
		},
		channelsURL: strings.TrimRight(channelsURL, "/"),
		cacheURL:    strings.TrimRight(cacheURL, "/"),
		userAgent:   userAgent,
		workers:     workers,
		storeCache:  make(map[string]map[string]struct{}),
	}
}

// loadStorePaths downloads and streams <channelsURL>/<channel>/store-paths.xz
// using mholt/archives, returning a set of cached /nix/store paths.
func (c *CacheLookup) loadStorePaths(ctx context.Context, channel string) (map[string]struct{}, error) {
	if channel == "" {
		return nil, nil
	}

	c.mu.Lock()
	if cached, ok := c.storeCache[channel]; ok {
		c.mu.Unlock()
		return cached, nil
	}
	c.mu.Unlock()

	url := fmt.Sprintf("%s/%s/store-paths.xz", c.channelsURL, channel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s: HTTP %d", url, resp.StatusCode)
	}

	xzReader, err := archives.Xz{}.OpenReader(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("opening xz stream for %s: %w", channel, err)
	}
	defer xzReader.Close()

	paths := make(map[string]struct{}, 350000)
	scanner := bufio.NewScanner(xzReader)
	// Store paths are short (~60-200 chars), 64 KiB buffer is plenty.
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			paths[line] = struct{}{}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading xz stream for %s: %w", channel, err)
	}

	c.mu.Lock()
	c.storeCache[channel] = paths
	c.mu.Unlock()
	return paths, nil
}

// CheckPackages checks which packages in pkgs have their store paths cached.
// Returns a map of packageName -> narinfo URL for every cache hit.
func (c *CacheLookup) CheckPackages(ctx context.Context, channelName string, pkgs []PackageItem, verbose bool) map[string]string {
	hits := make(map[string]string)

	// Layer 1: Check channels.nixos.org/<channel>/store-paths.xz
	var channelPaths map[string]struct{}
	if channelName != "" {
		var err error
		channelPaths, err = c.loadStorePaths(ctx, channelName)
		if err != nil && verbose {
			fmt.Fprintf(os.Stderr, "Note: could not load store-paths.xz for %s (%v); using narinfo HEAD checks\n", channelName, err)
		}
	}

	var remaining []PackageItem
	for _, p := range pkgs {
		if p.Path == "" {
			continue
		}
		hash := extractStoreHash(p.Path)
		if hash == "" {
			continue
		}
		if channelPaths != nil {
			if _, ok := channelPaths[p.Path]; ok {
				hits[p.Name] = fmt.Sprintf("%s/%s.narinfo", c.cacheURL, hash)
				continue
			}
		}
		remaining = append(remaining, p)
	}

	if verbose && channelPaths != nil {
		fmt.Fprintf(os.Stderr, "  [cache] %s store-paths.xz: %d/%d hits (%d remaining for .narinfo)\n",
			channelName, len(hits), len(pkgs), len(remaining))
	}

	if len(remaining) == 0 {
		return hits
	}

	// Layer 2: Concurrent HTTP/2 HEAD requests to cache.nixos.org/<hash>.narinfo
	// Catches master/recent builds cached since the last channel release.
	var mu sync.Mutex
	sem := make(chan struct{}, c.workers)
	var wg sync.WaitGroup
	narinfoHits := 0

	for _, pkg := range remaining {
		hash := extractStoreHash(pkg.Path)
		if hash == "" {
			continue
		}

		wg.Add(1)
		go func(name, storeHash string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			url := fmt.Sprintf("%s/%s.narinfo", c.cacheURL, storeHash)
			if c.headExists(ctx, url) {
				mu.Lock()
				hits[name] = url
				narinfoHits++
				mu.Unlock()
			}
		}(pkg.Name, hash)
	}

	wg.Wait()
	if verbose {
		fmt.Fprintf(os.Stderr, "  [cache] %s narinfo HEADs: +%d hits\n", channelName, narinfoHits)
	}
	return hits
}

func (c *CacheLookup) headExists(ctx context.Context, url string) bool {
	headCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(headCtx, http.MethodHead, url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// extractStoreHash returns the 32-char Nix base32 hash from /nix/store/<hash>-<name>.
func extractStoreHash(storePath string) string {
	base := filepath.Base(storePath)
	parts := strings.SplitN(base, "-", 2)
	if len(parts) > 0 && len(parts[0]) == 32 {
		return parts[0]
	}
	return ""
}
