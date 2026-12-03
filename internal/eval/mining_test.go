package eval

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/store"
)

func TestIsTestPath(t *testing.T) {
	tests := []string{
		"pkg/calc/add_test.go", "tests/test_add.py", "app/test_views.py", "app/views_test.py", "conftest.py",
		"src/add.test.ts", "src/add.spec.js", "web/__tests__/App.jsx", "spec/models/user_spec.rb", "test/user_test.rb",
		"src/test/java/com/acme/AddTest.java", "app/src/AddTests.kt", "Sources/CalcTests.swift", "lib/add_test.dart",
		"test/add_test.exs", "src/add_unittest.cc", "tests/integration.rs", "t/basic.t", "test/add.bats",
		"internal/eval/testdata/case.yaml", "web/__snapshots__/App.snap", "Tests/AddTests.cs",
	}
	code := []string{
		"pkg/calc/add.go", "src/add.ts", "app/views.py", "lib/testing_tools.go", "README.md", "contest.py",
		"src/latest.js", "attest/main.go", "test.go", "Makefile", "src/main/java/com/acme/Add.java", "src/lib.rs",
	}
	for _, p := range tests {
		assert.True(t, IsTestPath(p), p)
	}
	for _, p := range code {
		assert.False(t, IsTestPath(p), p)
	}
}

func TestClosingIssues(t *testing.T) {
	cases := []struct {
		forge, body string
		want        []IssueRef
	}{
		{"github", "Fixes #12", []IssueRef{{Number: 12}}},
		{"github", "This closes #3.\n\nresolved: #4", []IssueRef{{Number: 3}, {Number: 4}}},
		{"github", "Fixes acme/api#7 and fixes other/repo#8", []IssueRef{{Number: 7}, {Repo: "other/repo", Number: 8}}},
		{"github", "Fixes https://github.com/acme/api/issues/9", []IssueRef{{Number: 9}}},
		{"github", "Fixes #1, #2", []IssueRef{{Number: 1}}},
		{"github", "Fixes #5\nAlso FIXES #5", []IssueRef{{Number: 5}}},
		{"github", "Refs #4, see #5; prefix #6", nil},
		{"github", "the fix is in #4", nil},
		{"github", "Fixing #4", nil},
		{"forgejo", "Closed #2", []IssueRef{{Number: 2}}},
		{"gitlab", "Closes #1, #2 and #3", []IssueRef{{Number: 1}, {Number: 2}, {Number: 3}}},
		{"gitlab", "Implements issue #4", []IssueRef{{Number: 4}}},
		{"gitlab", "Fixing https://gitlab.com/acme/api/-/issues/5", []IssueRef{{Number: 5}}},
		{"gitlab", "Resolves group/sub/api#6", []IssueRef{{Repo: "group/sub/api", Number: 6}}},
	}
	for _, c := range cases {
		repo := "acme/api"
		assert.Equal(t, c.want, ClosingIssues(c.forge, repo, c.body), "%s: %q", c.forge, c.body)
	}
}

const sampleDiff = `diff --git a/calc.sh b/calc.sh
index 1111111..2222222 100644
--- a/calc.sh
+++ b/calc.sh
@@ -1 +1 @@
--- old comment line that starts with two dashes
+add() { echo $(( $1 + $2 )); }
diff --git a/tests/test_add.sh b/tests/test_add.sh
new file mode 100644
--- /dev/null
+++ b/tests/test_add.sh
@@ -0,0 +1 @@
+test
diff --git a/old name.txt b/new name.txt
similarity index 100%
rename from old name.txt
rename to new name.txt
diff --git a/img.png b/img.png
index 3333333..4444444 100644
Binary files a/img.png and b/img.png differ
diff --git "a/caf\303\251.go" "b/caf\303\251.go"
deleted file mode 100644
--- "a/caf\303\251.go"
+++ /dev/null
@@ -1 +0,0 @@
-package x
`

func TestDiffPaths(t *testing.T) {
	assert.Equal(t, []string{"calc.sh", "tests/test_add.sh", "old name.txt", "new name.txt", "img.png", "café.go"}, diffPaths(sampleDiff))
	code := filterDiff(sampleDiff, func(p string) bool { return !IsTestPath(p) })
	assert.Contains(t, code, "+add() {")
	assert.NotContains(t, code, "+test")
	plain := "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n--- a/y_test.go\n+++ b/y_test.go\n@@ -1 +1 @@\n-c\n+d\n"
	assert.Equal(t, []string{"x.go", "y_test.go"}, diffPaths(plain), "a diff without git headers")
}

func TestHistoryPassRate(t *testing.T) {
	cases := func(states ...string) []store.EvalCase {
		var out []store.EvalCase
		for _, s := range states {
			out = append(out, store.EvalCase{History: &store.HistoryCase{State: s}})
		}
		return out
	}
	assert.InDelta(t, 0.5, historyPassRate(cases(store.CasePass, store.CaseFail, store.CaseInvalid, store.CaseSkipped)), 1e-9)
	assert.InDelta(t, 1.0/3, historyPassRate(cases(store.CasePass, store.CaseFail, store.CaseError)), 1e-9)
	assert.Zero(t, historyPassRate(cases(store.CaseInvalid)))
}
