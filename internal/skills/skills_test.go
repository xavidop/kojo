package skills_test

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	builtin "github.com/xavidop/kojo/skills"
)

func TestBuiltinSkillsLoad(t *testing.T) {
	got, problems := skills.LoadDir(builtin.FS, ".")
	require.Empty(t, problems, "every built-in skill must parse and validate")
	names := make([]string, 0, len(got))
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	assert.Equal(t, []string{"build-feature", "daily-digest", "dependency-review", "docs-sync", "fix-bug", "flaky-test-hunt", "port-sdk", "release-watch",
		"reproduce-bug", "review-pr", "security-audit", "stale-issue-triage", "triage", "write-tests"}, names)

	// The built-in kits must fit the allowlist a new install starts with.
	limits := config.DefaultEgress(nil)
	limits.AllowedHosts = append(limits.AllowedHosts, "api.osv.dev", "vuln.go.dev")
	for name, s := range got {
		assert.NoError(t, s.CheckLimits(limits), name)
		assert.NotEmpty(t, s.Description, name)
	}
	assert.True(t, got["fix-bug"].Writes())
	assert.True(t, got["build-feature"].Writes())
	assert.Equal(t, 120, got["build-feature"].Steps())
	assert.False(t, got["review-pr"].Writes(), "a review cannot change the workspace")
	assert.False(t, got["triage"].Writes())
	assert.False(t, got["security-audit"].Writes(), "an audit reports, it does not change code")
	assert.True(t, got["security-audit"].Confidential, "an audit's findings are not posted in public")
	assert.False(t, got["daily-digest"].NeedsSandbox())
	assert.True(t, got["fix-bug"].NeedsSandbox())
	assert.Equal(t, "strong", got["fix-bug"].Tier())

	wt := got["write-tests"]
	require.NotNil(t, wt)
	assert.True(t, wt.Writes())
	assert.Equal(t, "strong", wt.Tier())
	assert.True(t, wt.Kit.NeedsDocker)
	assert.Equal(t, []string{"TEST_CMD"}, wt.Outputs, "NEW_TESTS_CMD is optional: a refactor has none")
	assert.True(t, wt.HasOnBase())

	ds := got["docs-sync"]
	require.NotNil(t, ds)
	assert.True(t, ds.Writes())
	assert.Equal(t, "fast", ds.Tier())
	assert.False(t, ds.Kit.NeedsDocker)
	assert.NotContains(t, ds.Tools, "set_output", "DOCS_CHECK_CMD comes from the request, never from the model")
}

const skillMD = `---
name: fix-bug
description: Write a minimal, tested fix for a reproduced bug.
model_tier: strong
tools: [read_file, edit_file, exec, git_diff]
kit: ./kit.yaml
---

You receive a bug report and a failing reproduction test.
`

func TestParse(t *testing.T) {
	s, err := skills.Parse(map[string]string{
		"SKILL.md": skillMD,
		"goals.yaml": `max_attempts: 3
checks:
  - name: reproduction passes
    run: make test-one TEST=${REPRO_TEST}
constraints:
  max_changed_lines: 300
  forbidden_paths: ["**/*_repro_test.go", ".github/**"]
  allowed_paths: ["@tests", "docs/**"]
judge:
  rubric: |
    - Fix addresses the root cause.
`,
		"kit.yaml": `image: golang:1.25
resources: { cpu: 4, memory: 8Gi, disk: 40Gi }
needs_docker: true
egress:
  allow: [proxy.golang.org, github.com]
credentials:
  - name: github
    hosts: [github.com]
    scope: contents:read
`,
	})
	require.NoError(t, err)
	assert.Equal(t, "fix-bug", s.Name)
	assert.Equal(t, "You receive a bug report and a failing reproduction test.", s.Instructions)
	assert.Equal(t, 3, s.Attempts())
	assert.Equal(t, "golang:1.25", s.Kit.Image)
	assert.Equal(t, "4", s.Kit.Resources.CPU)
	assert.True(t, s.Kit.NeedsDocker)
	assert.Equal(t, []string{"REPRO_TEST"}, s.Goals.Checks[0].Vars())
	assert.Equal(t, []string{skills.TestsPattern, "docs/**"}, s.Goals.Constraints.AllowedPaths)

	cmd, unset := s.Goals.Checks[0].Expand(map[string]string{"REPRO_TEST": "pkg/x_test.go; rm -rf /"})
	assert.Empty(t, unset)
	assert.Equal(t, `make test-one TEST='pkg/x_test.go; rm -rf /'`, cmd, "values are quoted, never shell syntax")
	_, unset = s.Goals.Checks[0].Expand(nil)
	assert.Equal(t, []string{"REPRO_TEST"}, unset)

	spec := s.Spec("ses_1", "default:image", 0)
	assert.Equal(t, "golang:1.25", spec.Image)
	assert.Equal(t, []string{"proxy.golang.org", "github.com"}, spec.Policy.EgressAllow)
}

func TestParseRejects(t *testing.T) {
	cases := map[string]map[string]string{
		"no front matter":   {"SKILL.md": "just text"},
		"unknown key":       {"SKILL.md": "---\nname: a\ndescription: d\nmodel: x\n---\nbody"},
		"unknown tool":      {"SKILL.md": "---\nname: a\ndescription: d\ntools: [rm_rf]\n---\nbody"},
		"bad name":          {"SKILL.md": "---\nname: Fix Bug\ndescription: d\n---\nbody"},
		"no description":    {"SKILL.md": "---\nname: a\n---\nbody"},
		"no instructions":   {"SKILL.md": "---\nname: a\ndescription: d\n---\n"},
		"missing kit":       {"SKILL.md": "---\nname: a\ndescription: d\nkit: ./other.yaml\n---\nbody"},
		"wildcard egress":   {"SKILL.md": "---\nname: a\ndescription: d\n---\nbody", "kit.yaml": "egress:\n  allow: ['*']\n"},
		"cred host blocked": {"SKILL.md": "---\nname: a\ndescription: d\n---\nbody", "kit.yaml": "credentials:\n  - name: github\n    hosts: [github.com]\n"},
		"empty check":       {"SKILL.md": "---\nname: a\ndescription: d\n---\nbody", "goals.yaml": "checks:\n  - name: x\n    run: ''\n"},
		"output no tool":    {"SKILL.md": "---\nname: a\ndescription: d\noutputs: [X]\n---\nbody"},
		"bad allowed path":  {"SKILL.md": "---\nname: a\ndescription: d\n---\nbody", "goals.yaml": "constraints:\n  allowed_paths: ['[']\n"},
		"unknown class":     {"SKILL.md": "---\nname: a\ndescription: d\n---\nbody", "goals.yaml": "constraints:\n  allowed_paths: ['@docs']\n"},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := skills.Parse(files)
			assert.Error(t, err)
		})
	}
}

func TestCheckLimits(t *testing.T) {
	s, err := skills.Parse(map[string]string{
		"SKILL.md": "---\nname: a\ndescription: d\n---\nbody",
		"kit.yaml": "egress:\n  allow: [api.example.com, '*.internal.example.com', evil.test]\ncredentials:\n  - name: vault\n",
	})
	require.NoError(t, err)
	err = s.CheckLimits(config.EgressLimits{AllowedHosts: []string{"*.example.com"}, AllowedCredentials: []string{"github"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "evil.test")
	assert.Contains(t, err.Error(), "vault")
	assert.NotContains(t, err.Error(), "api.example.com", "a host inside an approved wildcard is fine")
	assert.NotContains(t, err.Error(), "internal.example.com", "a narrower wildcard is fine")

	err = s.CheckLimits(config.EgressLimits{AllowedHosts: []string{"api.example.com", "evil.test", "x.internal.example.com"}, AllowedCredentials: []string{"vault"}})
	require.Error(t, err, "a wildcard is not covered by single hosts")
	assert.Contains(t, err.Error(), "*.internal.example.com")
}

// TestCheckLimitsPorts: a kit's host:port is inside the limits only when
// they name that port; an entry without a port is for 443 and 80.
func TestCheckLimitsPorts(t *testing.T) {
	s, err := skills.Parse(map[string]string{
		"SKILL.md": "---\nname: a\ndescription: d\n---\nbody",
		"kit.yaml": "egress:\n  allow: ['registry.example.com:5000', '*.cache.example.com:8443', plain.example.com]\n",
	})
	require.NoError(t, err)
	require.NoError(t, s.CheckLimits(config.EgressLimits{AllowedHosts: []string{
		"registry.example.com:5000", "*.example.com:8443", "plain.example.com",
	}}))

	err = s.CheckLimits(config.EgressLimits{AllowedHosts: []string{"registry.example.com", "*.cache.example.com", "plain.example.com:443"}})
	require.Error(t, err, "limits without the port do not cover it")
	assert.Contains(t, err.Error(), "registry.example.com:5000")
	assert.Contains(t, err.Error(), "*.cache.example.com:8443")
	assert.Contains(t, err.Error(), "plain.example.com", "a limit on 443 alone does not cover 443 and 80")

	_, err = skills.Parse(map[string]string{
		"SKILL.md": "---\nname: a\ndescription: d\n---\nbody",
		"kit.yaml": "egress:\n  allow: ['registry.example.com:http']\n",
	})
	require.Error(t, err, "a port is a number")
}

func TestSkillMetaMCP(t *testing.T) {
	s, err := skills.Parse(map[string]string{
		"SKILL.md": "---\nname: a\ndescription: d\nmcp: [linear, github-tools]\n---\nbody",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"linear", "github-tools"}, s.MCP)

	_, err = skills.Parse(map[string]string{
		"SKILL.md": "---\nname: a\ndescription: d\nmcp: [Bad_Name]\n---\nbody",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Bad_Name")

	_, err = skills.Parse(map[string]string{
		"SKILL.md": "---\nname: a\ndescription: d\nmcp: [linear, linear]\n---\nbody",
	})
	require.Error(t, err, "a server named twice")
}
