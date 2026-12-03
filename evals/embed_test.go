package evals_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFixturesAreNotGitIgnored fails when git ignores a file under fixtures/.
// The fixtures are embedded, so an ignored file is in a local build and
// missing from every checkout: the case passes here and fails in CI. That is
// how the fixtures' bin/ directories went missing once, behind a bin/ pattern
// meant for the repository root.
func TestFixturesAreNotGitIgnored(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: cannot check that git keeps every fixture file")
	}
	if err := exec.Command("git", "rev-parse", "--is-inside-work-tree").Run(); err != nil {
		t.Skipf("not in a git work tree (%v): cannot check that git keeps every fixture file", err)
	}
	out, err := exec.Command("git", "ls-files", "--others", "--ignored", "--exclude-standard", "--", "fixtures").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)),
		"git ignores these fixture files, so a checkout does not have them; change .gitignore")
}
