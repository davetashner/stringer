// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxRegistryResponseBytes caps the size of a dependency-registry JSON
// response body. A malicious or misconfigured registry could otherwise serve
// an arbitrarily large payload and exhaust memory — the per-ecosystem check
// caps mean up to ~50 such responses could be in flight over a scan.
const maxRegistryResponseBytes = 10 << 20 // 10 MiB

// registryRetryBackoff is the wait before the single retry of a 429 without
// a usable Retry-After header, or of a 5xx. Tests shorten it.
var registryRetryBackoff = time.Second

// registryStatusError is a non-200 registry response. lookupFailed classifies
// failures by Status (429 rate limited, 404 not found, 5xx server error).
type registryStatusError struct {
	Registry string // e.g. "npm registry", "maven metadata"
	Status   int
	Subject  string // package or artifact the lookup was for
}

func (e *registryStatusError) Error() string {
	return fmt.Sprintf("%s returned %d for %s", e.Registry, e.Status, e.Subject)
}

// registryStatus returns the HTTP status behind a lookup error, or 0 when
// the error is not a registryStatusError.
func registryStatus(err error) int {
	var se *registryStatusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

// registryCacheEntry stores a cached registry HTTP outcome (200 OK body or 404).
// Only deterministic successes and 404s are cached so transient 429/5xx errors
// are never pinned across workspaces in a monorepo scan.
type registryCacheEntry struct {
	status int
	body   []byte
}

var (
	registryCacheMu sync.RWMutex
	registryCache   = make(map[string]registryCacheEntry)
)

// resetRegistryCache clears the process-wide registry response cache. For tests.
func resetRegistryCache() {
	registryCacheMu.Lock()
	registryCache = make(map[string]registryCacheEntry)
	registryCacheMu.Unlock()
}

// isCacheableRegistryURL reports whether a URL may use the process-wide cache.
// Loopback hosts (httptest servers) are skipped so unit tests remain isolated.
func isCacheableRegistryURL(req *http.Request) bool {
	if req == nil || req.URL == nil || req.Method != http.MethodGet {
		return false
	}
	host := req.URL.Hostname()
	if host == "" || host == "localhost" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return false
	}
	return true
}

func lookupRegistryCache(urlStr, registry, subject string) (*http.Response, error, bool) {
	registryCacheMu.RLock()
	entry, ok := registryCache[urlStr]
	registryCacheMu.RUnlock()
	if !ok {
		return nil, nil, false
	}
	if entry.status == http.StatusOK {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(entry.body)),
			Header:     make(http.Header),
		}, nil, true
	}
	return nil, &registryStatusError{Registry: registry, Status: entry.status, Subject: subject}, true
}

func storeRegistryCache(urlStr string, status int, body []byte) {
	registryCacheMu.Lock()
	registryCache[urlStr] = registryCacheEntry{status: status, body: body}
	registryCacheMu.Unlock()
}

// doRegistryRequest performs a registry GET and returns the response only on
// HTTP 200. A 429 or 5xx is retried exactly once (stringer-jfh.6): a 429
// waits for its Retry-After header when present, capped at the client
// timeout, otherwise registryRetryBackoff; a 5xx waits registryRetryBackoff.
// No other status is retried, and no retry starts when the request context
// would expire before the wait ends. Non-200 results are returned as a
// *registryStatusError; transport errors are wrapped with the request URL.
// For non-loopback GET requests, 200 and 404 outcomes are cached in-process so
// multi-workspace monorepo scans do not re-fetch identical packages per workspace.
func doRegistryRequest(hc *http.Client, req *http.Request, registry, subject string) (*http.Response, error) {
	cacheable := isCacheableRegistryURL(req)
	urlStr := ""
	if cacheable {
		urlStr = req.URL.String()
		if resp, err, hit := lookupRegistryCache(urlStr, registry, subject); hit {
			return resp, err
		}
	}

	ctx := req.Context()
	for attempt := 0; ; attempt++ {
		resp, err := hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetching %s: %w", req.URL, err)
		}
		if resp.StatusCode == http.StatusOK {
			return handleRegistryOK(resp, cacheable, urlStr)
		}
		serr := &registryStatusError{Registry: registry, Status: resp.StatusCode, Subject: subject}
		wait, retry := registryRetryWait(resp, hc.Timeout)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if !retry || attempt > 0 {
			if cacheable && resp.StatusCode == http.StatusNotFound {
				storeRegistryCache(urlStr, http.StatusNotFound, nil)
			}
			return nil, serr
		}
		if err := sleepRegistryRetry(ctx, wait, serr); err != nil {
			return nil, err
		}
		req = req.Clone(ctx)
	}
}

func handleRegistryOK(resp *http.Response, cacheable bool, urlStr string) (*http.Response, error) {
	if !cacheable {
		return resp, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRegistryResponseBytes+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", urlStr, err)
	}
	if len(body) <= maxRegistryResponseBytes {
		storeRegistryCache(urlStr, http.StatusOK, body)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func sleepRegistryRetry(ctx context.Context, wait time.Duration, serr error) error {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= wait {
		return serr // the retry could not finish inside the lookup deadline
	}
	timer := time.NewTimer(wait)
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		timer.Stop()
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return serr
	}
}

// registryRetryWait decides whether a non-200 response is retried and how
// long to wait first. capAt bounds a Retry-After value (0 means the default
// registry timeout).
func registryRetryWait(resp *http.Response, capAt time.Duration) (time.Duration, bool) {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		if capAt <= 0 {
			capAt = defaultRegistryTimeout
		}
		wait := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if wait <= 0 {
			wait = registryRetryBackoff
		}
		return min(wait, capAt), true
	case resp.StatusCode >= 500:
		return registryRetryBackoff, true
	}
	return 0, false
}

// parseRetryAfter reads a Retry-After header given either as delay-seconds
// or as an HTTP-date. It returns 0 for an absent, malformed or past value.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return max(time.Duration(secs)*time.Second, 0)
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// decodeJSONLimited decodes JSON from body into v, reading at most
// maxRegistryResponseBytes. If the body exceeds the cap the decode fails with
// an unexpected-EOF error rather than allocating without bound.
func decodeJSONLimited(body io.Reader, v any) error {
	return json.NewDecoder(io.LimitReader(body, maxRegistryResponseBytes)).Decode(v)
}
