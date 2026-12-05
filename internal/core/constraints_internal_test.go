package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/skills"
)

func TestAllowedPaths(t *testing.T) {
	t.Parallel()
	tests := map[string]skills.Constraints{"tests": {AllowedPaths: []string{"@tests"}},
		"docs": {AllowedPaths: []string{"**/*.md", "docs/**"}}, "valued": {AllowedPaths: []string{"${DOCS_DIR}/**"}}}
	for _, tc := range []struct {
		name   string
		c      string
		files  []change
		values map[string]string
		fails  []string // substrings, one per expected failure; nil = passes
	}{
		{"test files only", "tests", []change{{Path: "tests/a_test.sh", Status: "A"}, {Path: "pkg/x_test.go", Status: "M"}}, nil, nil},
		{"a code file", "tests", []change{{Path: "lib/a.sh", Status: "M"}}, nil, []string{"lib/a.sh is outside the allowed paths (@tests)"}},
		{"both sides of a rename", "tests", []change{{Path: "lib/a.sh", Status: "D"}, {Path: "tests/a_test.sh", Status: "A"}}, nil, []string{"lib/a.sh is outside"}},
		{"a deletion", "tests", []change{{Path: "lib/old.sh", Status: "D"}}, nil, []string{"lib/old.sh is outside"}},
		{"globs", "docs", []change{{Path: "README.md", Status: "M"}, {Path: "docs/x/y.txt", Status: "A"}, {Path: "bin/x.sh", Status: "M"}}, nil, []string{"bin/x.sh is outside"}},
		{"a value", "valued", []change{{Path: "handbook/a.txt", Status: "A"}}, map[string]string{"DOCS_DIR": "handbook"}, nil},
		{"every value unset", "valued", []change{{Path: "README.md", Status: "M"}}, nil, []string{"README.md is outside the allowed paths", "DOCS_DIR has no value"}},
		{"no list", "", []change{{Path: "lib/a.sh", Status: "M"}}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &verdict{Passed: true}
			checkConstraints(v, tests[tc.c], []repoChange{{diff: &diffInfo{Files: tc.files}}}, tc.values)
			assert.Equal(t, len(tc.fails) == 0, v.Passed, v.Failures)
			for _, want := range tc.fails {
				assert.Contains(t, strings.Join(v.Failures, "\n"), want)
			}
		})
	}

	t.Run("a linked repository", func(t *testing.T) {
		v := &verdict{Passed: true}
		web := &linkedRepo{Name: "web", Writable: true}
		checkConstraints(v, tests["tests"], []repoChange{
			{diff: &diffInfo{}},
			{linked: web, diff: &diffInfo{Files: []change{{Path: "tests/a_test.sh", Status: "A"}}}},
		}, nil)
		assert.True(t, v.Passed, v.Failures)

		v = &verdict{Passed: true}
		checkConstraints(v, tests["tests"], []repoChange{
			{linked: web, diff: &diffInfo{Files: []change{{Path: "src/a.ts", Status: "M"}}}},
		}, nil)
		assert.False(t, v.Passed)
		assert.Contains(t, strings.Join(v.Failures, "\n"), web.dir()+"/src/a.ts is outside the allowed paths (@tests)")
	})
}
