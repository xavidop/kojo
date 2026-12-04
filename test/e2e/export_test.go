//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// exportSkill is the dashboard skill the export scenario saves on the demo
// repository: its files, one of them a script.
const exportSkill = "e2e-export"

var exportSkillFiles = map[string]string{
	"SKILL.md": "---\nname: " + exportSkill + "\ndescription: Count the lines of the demo program, for the export scenario of test/e2e.\n" +
		"model_tier: fast\ntools: [read_file, list_files, exec]\nmax_steps: 5\n---\n\nRun `sh scripts/count.sh` and report the number it prints.\n",
	"goals.yaml":       "max_attempts: 1\nconstraints:\n  no_changes: true\njudge:\n  rubric: |\n    - The report gives the number the script printed.\n",
	"scripts/count.sh": "#!/bin/sh\n# Counts the lines of the demo program.\nwc -l < lib/mean.sh\n",
}

// buildKojo builds the kojo binary of the working tree into a directory of
// the test.
func buildKojo(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "kojo")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "github.com/xavidop/kojo/cmd/kojo").CombinedOutput()
	require.NoError(t, err, "go build: %s", out)
	return bin
}

// kojoCLI runs the binary against the stack, with the API token in the
// environment rather than on the command line, and returns its exit code
// and output.
func (s stack) kojoCLI(t *testing.T, bin string, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"--server", s.kojoURL}, args...)...)
	cmd.Env = append(os.Environ(), "KOJO_TOKEN="+s.kojoToken)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, out.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), out.String()
	}
	require.NoError(t, err, "run kojo %v", args)
	return -1, ""
}

// TestConfigExportToFactory: a repository whose skill, merge policy and
// schedule were made in the dashboard moves them to git. kojo config export
// --factory writes them as .factory/ files with the right modes, leaves out
// what factory.yaml cannot set, reports a second run unchanged, and will not
// overwrite a file someone edited unless asked to.
func TestConfigExportToFactory(t *testing.T) {
	s := theStack(t, false)
	s.enableRepo(t)
	scope := "repo:" + s.repo

	// What the dashboard holds for the repository, put back as it was when
	// the test ends.
	s.keepObject(t, scope, "settings/merge_policy", map[string]any{"inherit": true})
	s.putObject(t, scope, "settings/merge_policy", map[string]any{"mode": "draft_only", "trigger_permission": "admin", "merge_method": "squash"},
		"e2e: a merge policy to export")
	s.keepObject(t, scope, "schedules", map[string]any{"schedules": []any{}})
	off := false
	s.putObject(t, scope, "schedules", map[string]any{"schedules": []any{map[string]any{
		"name": "e2e-export", "cron": "0 3 1 1 *", "skill": "triage", "prompt": "Triage the open issues.", "enabled": off,
	}}}, "e2e: a schedule to export")
	apply := func(content map[string]any) {
		t.Helper()
		s.kojo(t, http.MethodPost, "/config/apply", map[string]any{"version": 1, "objects": []any{
			map[string]any{"scope": scope, "object": "skill/" + exportSkill, "content": content},
		}}, nil)
	}
	t.Cleanup(func() { apply(map[string]any{"files": map[string]string{}, "deleted": true}) })
	apply(map[string]any{"files": exportSkillFiles})

	bin := buildKojo(t)
	dir := filepath.Join(t.TempDir(), ".factory")
	export := func(extra ...string) (int, string) {
		return s.kojoCLI(t, bin, append([]string{"config", "export", "--factory", dir, "--scope", scope}, extra...)...)
	}

	// First run: every file written.
	code, out := export()
	require.Equal(t, 0, code, out)
	want := map[string]fs.FileMode{
		"factory.yaml":                                0o644,
		"schedules.yaml":                              0o644,
		"skills/" + exportSkill + "/SKILL.md":         0o644,
		"skills/" + exportSkill + "/goals.yaml":       0o644,
		"skills/" + exportSkill + "/scripts/count.sh": 0o755,
	}
	for path, mode := range want {
		assert.Regexp(t, `(?m)^written\s+`+path+`$`, out)
		info, err := os.Stat(filepath.Join(dir, path))
		require.NoError(t, err, path)
		assert.Equal(t, mode, info.Mode().Perm(), "%s: a file that starts with #! is executable, the rest 0644", path)
	}
	var written []string
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			written = append(written, filepath.ToSlash(rel))
		}
		return err
	}))
	assert.Len(t, written, len(want), "nothing but the scope's files: %v", written)
	for name, content := range exportSkillFiles {
		got, err := os.ReadFile(filepath.Join(dir, "skills", exportSkill, name))
		require.NoError(t, err)
		assert.Equal(t, content, string(got), name)
	}

	// factory.yaml: the merge policy without trigger_permission, which the
	// command says it left out.
	raw, err := os.ReadFile(filepath.Join(dir, "factory.yaml"))
	require.NoError(t, err)
	var factory map[string]map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &factory), "%s", raw)
	require.Contains(t, factory, "merge_policy", "%s", raw)
	assert.Equal(t, "draft_only", factory["merge_policy"]["mode"])
	assert.NotContains(t, factory["merge_policy"], "trigger_permission")
	assert.NotContains(t, string(raw), "trigger_permission")
	assert.Contains(t, out, "trigger_permission admin is not written")

	var schedules map[string][]map[string]any
	raw, err = os.ReadFile(filepath.Join(dir, "schedules.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &schedules), "%s", raw)
	require.Len(t, schedules["schedules"], 1)
	assert.Equal(t, "e2e-export", schedules["schedules"][0]["name"])
	assert.Equal(t, false, schedules["schedules"][0]["enabled"])

	// Second run: nothing changed.
	code, out = export()
	require.Equal(t, 0, code, out)
	for path := range want {
		assert.Regexp(t, `(?m)^unchanged\s+`+path+`$`, out)
	}
	assert.NotRegexp(t, `(?m)^(written|replaced)\s`, out)

	// A hand edit is refused without --force, and nothing is written.
	factoryPath := filepath.Join(dir, "factory.yaml")
	edited := "# edited by hand\n" + string(mustRead(t, factoryPath))
	require.NoError(t, os.WriteFile(factoryPath, []byte(edited), 0o644))
	code, out = export()
	assert.Equal(t, 1, code, "a file that differs fails the command: %s", out)
	assert.Contains(t, out, "nothing was written")
	assert.Contains(t, out, "factory.yaml")
	assert.Equal(t, edited, string(mustRead(t, factoryPath)), "the hand edit is still there")

	// With --force the export wins, and only that file is replaced.
	code, out = export("--force")
	require.Equal(t, 0, code, out)
	assert.Regexp(t, `(?m)^replaced\s+factory\.yaml$`, out)
	assert.Regexp(t, `(?m)^unchanged\s+schedules\.yaml$`, out)
	assert.False(t, strings.HasPrefix(string(mustRead(t, factoryPath)), "# edited by hand"))
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}
