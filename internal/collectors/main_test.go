// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"os"
	"testing"

	"github.com/davetashner/stringer/internal/testable"
)

func TestMain(m *testing.M) {
	testable.ClearGitIdentityEnv()
	os.Exit(m.Run())
}
