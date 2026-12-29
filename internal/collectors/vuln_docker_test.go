// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/signal"
)

func TestParseDockerfileEOL_DetectsEOLAndSkipsSafe(t *testing.T) {
	df := `# Multi-stage Dockerfile
ARG BASE_VER=22
FROM --platform=linux/amd64 docker.io/library/node:18-alpine AS builder
WORKDIR /app

FROM builder AS test
RUN npm test

FROM python:3.9.19-slim@sha256:abcdef1234567890
FROM ubuntu:20.04
FROM debian:buster-slim
FROM alpine:3.17
FROM golang:1.21-alpine

# Supported or non-applicable images (must NOT trigger)
FROM node:22-alpine
FROM python:3.12-slim
FROM python:3.90-slim
FROM ubuntu:24.04
FROM debian:bookworm-slim
FROM alpine:3.21
FROM golang:1.24
FROM node:${BASE_VER}-alpine
FROM scratch
FROM localhost:5000/custom-app
FROM node:latest
`
	sigs := parseDockerfileEOL("Dockerfile", []byte(df))
	require.Len(t, sigs, 6)

	titles := make([]string, len(sigs))
	for i, s := range sigs {
		assert.Equal(t, "vuln", s.Source)
		assert.Equal(t, "eol-base-image", s.Kind)
		assert.Equal(t, "Dockerfile", s.FilePath)
		assert.InDelta(t, 0.85, s.Confidence, 0.001)
		assert.Contains(t, s.Tags, "docker")
		assert.Contains(t, s.Tags, "eol-base-image")
		titles[i] = s.Title
	}

	assert.Equal(t, []string{
		"EOL container base image: node:18-alpine",
		"EOL container base image: python:3.9.19-slim",
		"EOL container base image: ubuntu:20.04",
		"EOL container base image: debian:buster-slim",
		"EOL container base image: alpine:3.17",
		"EOL container base image: golang:1.21-alpine",
	}, titles)
	assert.Equal(t, 3, sigs[0].Line)
}

func TestVulnCollector_DockerfileOnly_NoOSVRequired(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "services", "api")
	require.NoError(t, os.MkdirAll(sub, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "Dockerfile"), []byte("FROM node:16-slim\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM php:8.1-fpm\n"), 0o600))

	// Even with a failing OSV client, Dockerfile-only repos do not touch OSV.
	c := &VulnCollector{osv: &mockOSVClient{}}
	sigs, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)
	require.Len(t, sigs, 2)

	assert.Equal(t, "Containerfile", sigs[0].FilePath)
	assert.Contains(t, sigs[0].Title, "php:8.1-fpm")
	assert.Equal(t, "services/api/Dockerfile", sigs[1].FilePath)
	assert.Contains(t, sigs[1].Title, "node:16-slim")

	m, ok := c.Metrics().(*VulnMetrics)
	require.True(t, ok)
	assert.Equal(t, 2, m.TotalVulns)
	assert.False(t, m.Unavailable)
}
