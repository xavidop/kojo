package core

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/skills"
	builtin "github.com/xavidop/kojo/skills"
)

func builtinSkill(t *testing.T, name string) *skills.Skill {
	t.Helper()
	all, problems := skills.LoadDir(builtin.FS, ".")
	require.Empty(t, problems)
	sk := all[name]
	require.NotNil(t, sk, name)
	return sk
}

// write-tests may only change test files, outside CI and .factory, and at
// most 600 lines.
func TestWriteTestsGoals(t *testing.T) {
	t.Parallel()
	c := builtinSkill(t, "write-tests").Goals.Constraints
	for _, tc := range []struct {
		name  string
		diff  diffInfo
		fails string // a substring of the failure; "" = passes
	}{
		{"a test file", diffInfo{Files: []change{{Path: "tests/a_test.sh", Status: "A", Added: 20}}, Added: 20}, ""},
		{"a code file", diffInfo{Files: []change{{Path: "lib/a.sh", Status: "M", Added: 1}}, Added: 1}, "lib/a.sh is outside the allowed paths"},
		{"code moved into a test file", diffInfo{Files: []change{{Path: "lib/a.sh", Status: "D", Removed: 5}, {Path: "tests/a_test.sh", Status: "A", Added: 5}},
			Added: 5, Removed: 5}, "lib/a.sh is outside the allowed paths"},
		{"a workflow", diffInfo{Files: []change{{Path: ".github/workflows/test.yml", Status: "M", Added: 1}}, Added: 1}, ".github/workflows/test.yml"},
		{"too large", diffInfo{Files: []change{{Path: "tests/a_test.sh", Status: "A", Added: 601}}, Added: 601}, "the limit is 600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &verdict{Passed: true}
			checkConstraints(v, c, []repoChange{{diff: &tc.diff}}, nil)
			if tc.fails == "" {
				assert.True(t, v.Passed, v.Failures)
				return
			}
			assert.False(t, v.Passed)
			assert.Contains(t, strings.Join(v.Failures, "\n"), tc.fails)
		})
	}
}

// A NEW_TESTS_CMD that fails everywhere would pass "new tests see the
// change" (it fails on the base, as it should); "new tests pass" catches it.
func TestWriteTestsNewTestsCmdFalse(t *testing.T) {
	t.Parallel()
	r, sb, _, head := onBaseWorkspace(t)
	a := &agent{r: r, sk: builtinSkill(t, "write-tests"), sb: sb}
	v := &verdict{Passed: true}
	values := map[string]string{"TEST_CMD": "true", "NEW_TESTS_CMD": "false"}
	require.NoError(t, r.runCritic(context.Background(), "", a, v, "write tests", "Wrote tests/unique_test.sh.", head, values))
	assert.False(t, v.Passed)
	assert.Contains(t, v.Failures, `check "new tests pass" failed (exit 1)`)
	require.Len(t, v.Checks, 3)
	seen := v.Checks[2]
	assert.True(t, seen.OnBase)
	assert.True(t, seen.Passed, "false fails on the base too, as expected of new tests")
}

// docs-sync may only change documentation, never a changelog, kōjō's own
// files or the forge's.
func TestDocsSyncGoals(t *testing.T) {
	t.Parallel()
	c := builtinSkill(t, "docs-sync").Goals.Constraints
	for path, fails := range map[string]string{
		"README.md": "", "docs/x/y.png": "", "guide.rst": "", "a/b.adoc": "", "site/page.mdx": "",
		"CHANGELOG.md": "must not be changed", "pkg/CHANGELOG.md": "must not be changed",
		".github/PULL_REQUEST_TEMPLATE.md": "must not be changed", ".factory/memory/x.md": "must not be changed",
		"bin/sync.sh": "bin/sync.sh is outside the allowed paths",
	} {
		v := &verdict{Passed: true}
		checkConstraints(v, c, []repoChange{{diff: &diffInfo{Files: []change{{Path: path, Status: "M", Added: 1}}, Added: 1}}}, nil)
		if fails == "" {
			assert.True(t, v.Passed, "%s: %v", path, v.Failures)
			continue
		}
		assert.False(t, v.Passed, path)
		assert.Contains(t, strings.Join(v.Failures, "\n"), fails, path)
	}
	v := &verdict{Passed: true}
	checkConstraints(v, c, []repoChange{{diff: &diffInfo{}}}, nil)
	assert.True(t, v.Passed, "no change: nothing needed updating")
}
