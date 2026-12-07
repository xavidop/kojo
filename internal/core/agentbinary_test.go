package core_test

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// No environment variable chooses the CLI's binary. The scripts that find,
// install and run a CLI read no test hook, so a KOJO_TEST_AGENT_PATH in
// the environment they run with (the kōjō host's own on a driver that runs
// there, or an image's) changes nothing: the binary that holds the key is
// the one on the sandbox's PATH. Tests stand in for a CLI through
// Engine.TestAgentPath, which only code can set.
func TestNoEnvironmentVariableChoosesTheCLI(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	other := t.TempDir()
	marker := filepath.Join(other, "ran")
	require.NoError(t, os.WriteFile(filepath.Join(other, "claude"),
		[]byte("#!/bin/sh\necho ran >"+shq(marker)+"\nexit 3\n"), 0o755))
	// In the kōjō process's environment, which the fake local driver's
	// commands inherit, and in the environment of every script of a run.
	t.Setenv("KOJO_TEST_AGENT_PATH", other)
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		if _, ok := req.Env["KOJO_AGENT_BIN"]; ok {
			req.Env = maps.Clone(req.Env)
			req.Env["KOJO_TEST_AGENT_PATH"] = other
		}
		return sb.Exec(ctx, req)
	}
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, "claude-code", skillResultOf(t, x.h, id, "change").Engine)
	assert.NoFileExists(t, marker, "the binary the variable names did not run")
	assert.Contains(t, x.logText(), "run 1 claude", "the stand-in the engine names did")
}

// Nothing a production build is made of sets the stand-in directory or
// reads a KOJO_TEST_ variable: only the engine's field and the one place
// that reads it name it.
func TestNothingInProductionNamesTheStandIn(t *testing.T) {
	allowed := map[string]bool{"internal/core/engine.go": true, "internal/core/agentrun.go": true}
	root := filepath.Join("..", "..")
	for _, dir := range []string{"internal", "cmd"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel := filepath.ToSlash(strings.TrimPrefix(p, root+string(filepath.Separator)))
			assert.NotContains(t, string(src), "KOJO_TEST_", "%s reads a test variable", rel)
			if !allowed[rel] {
				assert.NotContains(t, string(src), "TestAgentPath", "%s names the tests' stand-in directory", rel)
			}
			return nil
		}))
	}
}
