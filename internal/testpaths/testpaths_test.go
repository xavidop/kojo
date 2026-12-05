package testpaths

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIs(t *testing.T) {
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
		assert.True(t, Is(p), p)
	}
	for _, p := range code {
		assert.False(t, Is(p), p)
	}
}
