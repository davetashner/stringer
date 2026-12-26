// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDoRegistryRequest_CachesOKAndNotFoundAcrossCalls(t *testing.T) {
	resetRegistryCache()
	t.Cleanup(resetRegistryCache)

	var hits atomic.Int32
	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			if r.URL.Path == "/missing" {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(`{"name":"react"}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	// Non-loopback URL is cached across workspaces.
	for i := 0; i < 3; i++ {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://registry.npmjs.org/react", nil)
		require.NoError(t, err)
		resp, err := doRegistryRequest(hc, req, "npm registry", "react")
		require.NoError(t, err)
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, readErr)
		assert.Equal(t, `{"name":"react"}`, string(body))
	}
	assert.Equal(t, int32(1), hits.Load(), "expected 200 OK to be cached across calls")

	// 404 is also cached.
	for i := 0; i < 2; i++ {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://registry.npmjs.org/missing", nil)
		require.NoError(t, err)
		_, err = doRegistryRequest(hc, req, "npm registry", "missing")
		require.Error(t, err)
		assert.Equal(t, http.StatusNotFound, registryStatus(err))
	}
	assert.Equal(t, int32(2), hits.Load(), "expected 404 to be cached across calls")

	// Loopback URLs are NOT cached so httptest servers stay isolated.
	for i := 0; i < 2; i++ {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1:9999/react", nil)
		require.NoError(t, err)
		resp, err := doRegistryRequest(hc, req, "npm registry", "react")
		require.NoError(t, err)
		_ = resp.Body.Close()
	}
	assert.Equal(t, int32(4), hits.Load(), "expected loopback URLs to bypass cache")
}
