// Package testpaths says which files of a change are tests. An eval from a
// repository's history splits a fix into its tests, which the skill never
// sees and which judge its result, and the rest; the goal critic's
// allowed_paths entry @tests matches the same files. The rules are kept
// here, in one place, so mining, scoring and the critic agree.
package testpaths

import (
	"path"
	"strings"
)

// testDirs are directory names whose files are tests or test data.
var testDirs = map[string]bool{
	"test": true, "tests": true, "__tests__": true, "__test__": true, "spec": true, "specs": true,
	"testdata": true, "test-data": true, "test_data": true, "__snapshots__": true, "__mocks__": true,
	"androidTest": true, "e2e": true,
}

// testSuffixes are file name endings of test files, by language.
var testSuffixes = []string{
	// Go
	"_test.go",
	// Python
	"_test.py",
	// JavaScript and TypeScript
	".test.js", ".test.jsx", ".test.ts", ".test.tsx", ".test.mjs", ".test.cjs", ".test.mts", ".test.cts",
	".spec.js", ".spec.jsx", ".spec.ts", ".spec.tsx", ".spec.mjs", ".spec.cjs", ".spec.mts", ".spec.cts",
	// Ruby
	"_spec.rb", "_test.rb",
	// JVM and .NET
	"Test.java", "Tests.java", "IT.java", "Test.kt", "Tests.kt", "Spec.kt", "Test.scala", "Spec.scala", "Suite.scala",
	"Test.groovy", "Spec.groovy", "Test.cs", "Tests.cs", "Test.fs", "Tests.fs",
	// PHP, Swift, Dart, Elixir, Haskell
	"Test.php", "Tests.swift", "Test.swift", "_test.dart", "_test.exs", "Spec.hs", "Test.hs",
	// C and C++
	"_test.c", "_test.cc", "_test.cpp", "_unittest.cc", "_unittest.cpp", "_tests.c", "_tests.cpp",
	// Rust (tests outside tests/), Lua, Shell, Perl
	"_test.rs", "_tests.rs", "_spec.lua", "_test.lua", "_test.sh", ".bats", ".t",
}

// testPrefixes are file name beginnings of test files, with the extensions
// they go with.
var testPrefixes = map[string][]string{
	"test_": {".py", ".rb", ".sh", ".c", ".cc", ".cpp", ".lua"},
	"Test":  {".java", ".kt", ".cs", ".php"},
}

// Is reports whether a repository path is a test file: under a
// test directory (test/, tests/, __tests__/, spec/, testdata/, ...), or
// named as the common languages name their tests (*_test.go, test_*.py,
// *.test.ts, *.spec.js, *_spec.rb, *Test.java, ...), or a test helper
// such as conftest.py. Tests that live inside a source file (Rust's
// #[cfg(test)] modules, Python doctests) cannot be told apart: such a file
// is code.
func Is(p string) bool {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	dir, name := path.Split(p)
	for _, seg := range strings.Split(strings.TrimSuffix(dir, "/"), "/") {
		if testDirs[seg] {
			return true
		}
	}
	if name == "conftest.py" {
		return true
	}
	for _, s := range testSuffixes {
		if strings.HasSuffix(name, s) && len(name) > len(s) {
			return true
		}
	}
	for prefix, exts := range testPrefixes {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		for _, ext := range exts {
			if strings.HasSuffix(name, ext) {
				return true
			}
		}
	}
	return false
}
