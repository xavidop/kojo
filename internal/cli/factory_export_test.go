package cli_test

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/skills"
	builtin "github.com/xavidop/kojo/skills"
)

const exportRepo = "github/acme/api"

// fixBugFiles is the built-in fix-bug skill with a script added, as a
// dashboard copy of it would hold.
func fixBugFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{"scripts/run.sh": "#!/bin/sh\nmake test\n"}
	require.NoError(t, fs.WalkDir(builtin.FS, "fix-bug", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(builtin.FS, p)
		files[strings.TrimPrefix(p, "fix-bug/")] = string(b)
		return err
	}))
	return files
}

func exportObjects(t *testing.T) []config.ExportObject {
	t.Helper()
	repo := "repo:" + exportRepo
	return []config.ExportObject{
		{Scope: "org", Object: "settings/merge_policy", Content: map[string]any{"mode": "draft_only", "trigger_permission": "write"}},
		{Scope: "org", Object: "settings/skills_source", Content: map[string]any{"org": "dashboard", "repo": "git"}},
		{Scope: "org", Object: "skill/triage", Content: map[string]any{"files": map[string]any{
			"SKILL.md": "---\nname: triage\ndescription: The org's triage.\ntools: [get_issue, comment]\n---\nTriage.\n"}}},
		{Scope: "org", Object: "settings/egress", Content: map[string]any{"allow": []any{"proxy.golang.org"}}},
		{Scope: repo, Object: "skill/fix-bug", Content: map[string]any{"files": fixBugFiles(t)}},
		{Scope: repo, Object: "skill/old", Content: map[string]any{"deleted": true}},
		{Scope: repo, Object: "settings/merge_policy", Content: map[string]any{
			"mode": "ask", "merge_method": "rebase", "trigger_permission": "maintain", "approval_timeout": "30m",
			"risk": map[string]any{"max_changed_lines": 200}}},
		{Scope: repo, Object: "schedules", Content: map[string]any{"schedules": []any{
			map[string]any{"name": "nightly", "cron": "0 3 * * *", "skill": "fix-bug", "prompt": "Fix the flakiest test."},
			map[string]any{"name": "weekly", "cron": "@weekly", "timezone": "Europe/Madrid", "skill": "triage", "enabled": false},
		}}},
		{Scope: repo, Object: "settings/egress", Content: map[string]any{"allow": []any{"registry.npmjs.org"}}},
		{Scope: "repo:github/acme/other", Object: "skill/fix-bug", Content: map[string]any{"files": map[string]any{"SKILL.md": "other"}}},
	}
}

// exportServer serves objects as GET /api/v1/config/export does.
func exportServer(t *testing.T, objects []config.ExportObject) []string {
	t.Helper()
	doc, err := yaml.Marshal(config.Export{Version: 1, Objects: objects})
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/config/export" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(doc)
	}))
	t.Cleanup(srv.Close)
	return []string{"--server", srv.URL, "--token", "secret-token"}
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	}))
	return out
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestConfigExportFactoryRepoScope(t *testing.T) {
	base := exportServer(t, exportObjects(t))
	dir := filepath.Join(t.TempDir(), ".factory")

	code, out, errOut := run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:"+exportRepo)...)
	require.Equal(t, cli.ExitOK, code, errOut)

	tree := readTree(t, dir)
	assert.ElementsMatch(t, []string{
		"skills/fix-bug/SKILL.md", "skills/fix-bug/goals.yaml", "skills/fix-bug/kit.yaml", "skills/fix-bug/scripts/run.sh",
		"factory.yaml", "schedules.yaml",
	}, keys(tree), "only this scope's skills, merge policy and schedules; no deleted skill")
	assert.Equal(t, fixBugFiles(t)["SKILL.md"], tree["skills/fix-bug/SKILL.md"])
	assert.Equal(t, os.FileMode(0o755), mode(t, filepath.Join(dir, "skills/fix-bug/scripts/run.sh")), "a script stays executable")
	assert.Equal(t, os.FileMode(0o644), mode(t, filepath.Join(dir, "skills/fix-bug/goals.yaml")))
	assert.Contains(t, tree["factory.yaml"], "mode: ask")
	assert.NotContains(t, tree["factory.yaml"], "trigger_permission", ".factory/factory.yaml cannot set it")

	for _, line := range []string{
		"written    skills/fix-bug/SKILL.md",
		"written    skills/fix-bug/scripts/run.sh",
		"written    factory.yaml",
		"written    schedules.yaml",
		"settings/egress",
		"trigger_permission maintain is not written",
		"the org's (write)",
		"kojo config apply -i -",
		"an edit of them made in kōjō opens a pull request",
	} {
		assert.Contains(t, out, line)
	}
	assert.NotContains(t, out, "puts the files back", "edits in kōjō no longer get lost at the next read")
	assert.NotContains(t, out, "skill/triage", "the org's objects are not this scope's")

	// The delete document the next steps print is one kojo config apply takes.
	i := strings.Index(out, "version: 1")
	require.Positive(t, i, out)
	doc := out[i : strings.Index(out[i:], "EOF")+i]
	var e config.Export
	require.NoError(t, yaml.Unmarshal([]byte(unindent(doc)), &e), doc)
	require.Len(t, e.Objects, 1)
	assert.Equal(t, "repo:"+exportRepo, e.Objects[0].Scope)
	assert.Equal(t, "skill/fix-bug", e.Objects[0].Object)
	assert.Equal(t, map[string]any{"deleted": true}, e.Objects[0].Content)

	// Again: nothing changes.
	code, out, errOut = run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:"+exportRepo)...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "unchanged  skills/fix-bug/SKILL.md")
	assert.NotContains(t, out, "written ")

	// A file edited by hand is not overwritten, and nothing else is written.
	edited := filepath.Join(dir, "skills/fix-bug/goals.yaml")
	require.NoError(t, os.WriteFile(edited, []byte("# mine\n"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(dir, "schedules.yaml")))
	code, _, errOut = run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:"+exportRepo)...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "skills/fix-bug/goals.yaml")
	assert.Contains(t, errOut, "--force")
	assert.NoFileExists(t, filepath.Join(dir, "schedules.yaml"), "a refusal writes nothing")
	b, err := os.ReadFile(edited)
	require.NoError(t, err)
	assert.Equal(t, "# mine\n", string(b))

	// --force replaces it; a file the export does not name is left alone.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("ours"), 0o644))
	code, out, errOut = run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:"+exportRepo, "--force")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "replaced   skills/fix-bug/goals.yaml")
	assert.Contains(t, out, "written    schedules.yaml")
	assert.Equal(t, fixBugFiles(t)["goals.yaml"], readTree(t, dir)["skills/fix-bug/goals.yaml"])
	assert.FileExists(t, filepath.Join(dir, "README.md"))
}

// What the export writes is what kōjō reads back from .factory/.
func TestFactoryExportRoundTrip(t *testing.T) {
	objects := exportObjects(t)
	base := exportServer(t, objects)
	dir := t.TempDir()
	code, _, errOut := run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:"+exportRepo)...)
	require.Equal(t, cli.ExitOK, code, errOut)

	loaded, problems := skills.LoadDir(os.DirFS(dir), "skills")
	assert.Empty(t, problems)
	require.Contains(t, loaded, "fix-bug")
	assert.Equal(t, fixBugFiles(t), loaded["fix-bug"].Files)

	f, err := eval.LoadFactory(dir, builtin.FS)
	require.NoError(t, err)
	assert.Contains(t, f.Skills, "fix-bug")
	require.NoError(t, f.Close())

	raw, err := os.ReadFile(filepath.Join(dir, "factory.yaml"))
	require.NoError(t, err)
	var factory skills.FactoryFile
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	require.NoError(t, dec.Decode(&factory))
	require.NotNil(t, factory.MergePolicy)
	assert.Equal(t, "ask", factory.MergePolicy.Mode)
	assert.Equal(t, "rebase", factory.MergePolicy.MergeMethod)
	assert.Equal(t, "30m0s", factory.MergePolicy.ApprovalTimeout.D().String())
	assert.Equal(t, 200, factory.MergePolicy.Risk.MaxChangedLines)
	assert.Empty(t, factory.MergePolicy.TriggerPermission)
	require.NoError(t, factory.MergePolicy.Validate())

	raw, err = os.ReadFile(filepath.Join(dir, "schedules.yaml"))
	require.NoError(t, err)
	got, err := skills.ParseSchedules(raw)
	require.NoError(t, err)
	off := false
	assert.Equal(t, []config.Schedule{
		{Name: "nightly", Cron: "0 3 * * *", Skill: "fix-bug", Prompt: "Fix the flakiest test."},
		{Name: "weekly", Cron: "@weekly", Timezone: "Europe/Madrid", Skill: "triage", Enabled: &off},
	}, got.Schedules)
}

func TestConfigExportFactoryOrgScope(t *testing.T) {
	base := exportServer(t, exportObjects(t))
	dir := t.TempDir()
	code, out, errOut := run(t, append(base, "config", "export", "--factory", dir, "--scope", "org")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, []string{"skills/triage/SKILL.md"}, keys(readTree(t, dir)), "the org scope has skills only")
	assert.Contains(t, out, "settings/merge_policy", "the org's merge policy stays in the dashboard")
	assert.Contains(t, out, "skills_repo")
}

func TestConfigExportFactoryRefusals(t *testing.T) {
	base := exportServer(t, exportObjects(t))
	dir := t.TempDir()

	code, _, errOut := run(t, append(base, "config", "export", "--factory", dir)...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--scope")

	code, _, errOut = run(t, append(base, "config", "export", "--factory", dir, "--scope", "org", "-o", "x.yaml")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--output")

	code, _, errOut = run(t, append(base, "config", "export", "--scope", "org")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--factory")

	code, _, errOut = run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:acme")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "forge/owner/name")

	code, _, errOut = run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:github/acme/nothing")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "no object")

	// A file path from the export that would land outside the directory
	// stops the export before anything is written.
	for _, bad := range []string{"../x", "/etc/x", "a/../../x", `a\b`, "", "a//b", "./a"} {
		objects := []config.ExportObject{
			{Scope: "org", Object: "skill/good", Content: map[string]any{"files": map[string]any{"SKILL.md": "---\nname: good\n---\n"}}},
			{Scope: "org", Object: "skill/evil", Content: map[string]any{"files": map[string]any{bad: "x", "SKILL.md": "x"}}},
		}
		out := t.TempDir()
		code, _, errOut := run(t, append(exportServer(t, objects), "config", "export", "--factory", out, "--scope", "org")...)
		assert.Equal(t, cli.ExitFailed, code, "%q: %s", bad, errOut)
		assert.Contains(t, errOut, "skill/evil", bad)
		assert.Empty(t, readTree(t, out), "%q: nothing written", bad)
	}
	// A file that would also be a directory.
	clash := []config.ExportObject{{Scope: "org", Object: "skill/evil", Content: map[string]any{"files": map[string]any{
		"SKILL.md": "x", "lib": "x", "lib-a": "x", "lib/b.sh": "x"}}}}
	out := t.TempDir()
	code, _, errOut = run(t, append(exportServer(t, clash), "config", "export", "--factory", out, "--scope", "org")...)
	assert.Equal(t, cli.ExitFailed, code, errOut)
	assert.Contains(t, errOut, "skills/evil/lib is both a file and a directory")
	assert.Empty(t, readTree(t, out))

	for _, bad := range []string{"..", "a/b", ".", `a\b`} {
		objects := []config.ExportObject{{Scope: "org", Object: "skill/" + bad, Content: map[string]any{"files": map[string]any{"SKILL.md": "x"}}}}
		out := t.TempDir()
		code, _, errOut := run(t, append(exportServer(t, objects), "config", "export", "--factory", out, "--scope", "org")...)
		assert.Equal(t, cli.ExitFailed, code, "%q: %s", bad, errOut)
		assert.Empty(t, readTree(t, out), "%q: nothing written", bad)
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// unindent removes the indentation the command prints a document with.
func unindent(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimPrefix(l, "    ")
	}
	return strings.Join(lines, "\n")
}
