package main

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultHydraURL = "https://hydra.nixos.org"

var (
	statusImgRe = regexp.MustCompile(`<img[^>]+class=["']build-status["'][^>]*alt=["']([^"']+)["']|<img[^>]+alt=["']([^"']+)["'][^>]*class=["']build-status["']`)
	timestampRe = regexp.MustCompile(`<time[^>]+data-timestamp=["']([0-9]+)["']`)

	okStatuses = map[string]bool{
		"Succeeded":      true,
		"Cancelled":      true,
		"No data":        true,
		"No recent data": true,
	}
)

// HydraClient queries Hydra politely with a single-flight rate limiter,
// Retry-After / exponential backoff on 429 & 503, and an automatic circuit breaker.
type HydraClient struct {
	client               *http.Client
	hydraURL             string
	userAgent            string
	minInterval          time.Duration
	lastRequest          time.Time
	consecutiveFailures  int
	circuitBreakerOpen   bool
	circuitBreakerReason string
	mu                   sync.Mutex
}

func newHydraClient(hydraURL, userAgent string, minInterval time.Duration) *HydraClient {
	transport := &http.Transport{
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &HydraClient{
		client: &http.Client{
			Transport: transport,
			Timeout:   20 * time.Second,
		},
		hydraURL:    strings.TrimRight(hydraURL, "/"),
		userAgent:   userAgent,
		minInterval: minInterval,
	}
}

// QueryBuildStatus fetches the latest build status for a single Hydra job.
// jobPrefix is "" for nixpkgs/* jobsets or "nixpkgs." for nixos/* jobsets.
func (h *HydraClient) QueryBuildStatus(ctx context.Context, project, jobset, jobPrefix, pkgName, platform string) (status, jobURL string) {
	jobName := fmt.Sprintf("%s%s.%s", jobPrefix, pkgName, platform)
	jobURL = fmt.Sprintf("%s/job/%s/%s/%s/all", h.hydraURL, project, jobset, jobName)

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.circuitBreakerOpen {
		return fmt.Sprintf("Circuit Breaker (%s)", h.circuitBreakerReason), jobURL
	}

	var statusCode int
	var body []byte

	for attempt := 0; attempt < 3; attempt++ {
		if !h.lastRequest.IsZero() {
			if wait := h.minInterval - time.Since(h.lastRequest); wait > 0 {
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					return "Canceled", jobURL
				}
			}
		}
		h.lastRequest = time.Now()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, jobURL, nil)
		if err != nil {
			return "Request error", jobURL
		}
		req.Header.Set("User-Agent", h.userAgent)

		resp, err := h.client.Do(req)
		if err != nil {
			if h.recordFailure("Hydra network error") {
				return "Hydra Error (Throttled)", jobURL
			}
			sleepWithJitter(ctx, time.Duration(1<<attempt)*time.Second)
			continue
		}

		statusCode = resp.StatusCode
		b, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()

		if statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable {
			reason := fmt.Sprintf("HTTP %d", statusCode)
			if h.recordFailure(reason) {
				return fmt.Sprintf("Throttled (%s)", reason), jobURL
			}
			wait := retryDelay(resp.Header.Get("Retry-After"), attempt)
			sleepWithJitter(ctx, wait)
			continue
		}

		if readErr != nil {
			return "Read error", jobURL
		}

		h.consecutiveFailures = 0
		body = b
		break
	}

	if statusCode != http.StatusOK {
		if statusCode == 0 {
			return "Connection error", jobURL
		}
		// Hydra returns 404 for nonexistent jobs on a branch/platform.
		if statusCode == http.StatusNotFound {
			return "No data", jobURL
		}
		return fmt.Sprintf("HTTP %d", statusCode), jobURL
	}

	return parseHydraBuildHTML(string(body)), jobURL
}

func (h *HydraClient) recordFailure(reason string) bool {
	h.consecutiveFailures++
	if h.consecutiveFailures >= 3 {
		h.circuitBreakerOpen = true
		h.circuitBreakerReason = reason
		fmt.Fprintf(os.Stderr, "WARNING: Repeated Hydra failures (%s). Circuit breaker open to prevent DoS.\n", reason)
		return true
	}
	return false
}

func retryDelay(retryAfter string, attempt int) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && s > 0 && s < 60 {
		return time.Duration(s) * time.Second
	}
	return time.Duration(2*(1<<attempt)) * time.Second
}

func sleepWithJitter(ctx context.Context, base time.Duration) {
	jitter := time.Duration(rand.IntN(500)) * time.Millisecond
	select {
	case <-time.After(base + jitter):
	case <-ctx.Done():
	}
}

func parseHydraBuildHTML(html string) string {
	match := statusImgRe.FindStringSubmatch(html)
	if len(match) == 0 {
		return "No data"
	}
	status := match[1]
	if status == "" && len(match) > 2 {
		status = match[2]
	}

	tsMatch := timestampRe.FindStringSubmatch(html)
	if len(tsMatch) > 1 {
		if ts, err := strconv.ParseInt(tsMatch[1], 10, 64); err == nil {
			buildTime := time.Unix(ts, 0)
			if time.Since(buildTime) > 365*24*time.Hour {
				return "No recent data"
			}
		}
	}
	return status
}
