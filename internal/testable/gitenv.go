// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package testable

import (
	"fmt"
	"os"
)

// ClearGitIdentityEnv unsets the git author and committer variables inherited
// from the caller. They take precedence over the user.name and user.email that
// fixture repositories configure, so author assertions would otherwise depend
// on the environment. Call it from TestMain; it panics if a variable cannot be
// unset.
func ClearGitIdentityEnv() {
	for _, key := range []string{
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
	} {
		if err := os.Unsetenv(key); err != nil {
			panic(fmt.Sprintf("unset %s: %v", key, err))
		}
	}
}
