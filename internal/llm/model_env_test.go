// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package llm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewAnthropicProvider_ModelEnvOverride(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_MODEL", "claude-opus-4-7")

	p, err := NewAnthropicProvider()
	require.NoError(t, err)
	assert.Equal(t, "claude-opus-4-7", p.model)

	// Explicit WithModel wins over ANTHROPIC_MODEL.
	p2, err := NewAnthropicProvider(WithModel("custom-model"))
	require.NoError(t, err)
	assert.Equal(t, "custom-model", p2.model)
}
