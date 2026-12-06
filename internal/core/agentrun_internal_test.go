package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
)

// The probe finds what each CLI would load from the workspace. Instruction
// files are text (ruling R20): at the root, and at the top of a directory
// RepoPaths names (.claude/CLAUDE.md, .agents/AGENTS.md), they count for
// nothing. Anything else in such a directory counts, a file of an
// instruction file's name further down (.claude/agents/CLAUDE.md is a
// subagent), a directory or a link of that name, and hidden files included.
func TestAgentProbeSkipsInstructionFiles(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the probe needs sh on the host: this test did not run")
	}
	cases := []struct {
		name   string
		engine string
		files  map[string]string
		dirs   []string
		links  map[string]string
		want   []string
	}{
		{name: "root instruction files", engine: "claude-code", files: map[string]string{"CLAUDE.md": "x", "AGENTS.md": "x", "GEMINI.md": "x"}},
		{name: "claude memory in .claude", engine: "claude-code", files: map[string]string{".claude/CLAUDE.md": "x", ".claude/CLAUDE.local.md": "x"}},
		{name: "an empty .claude", engine: "claude-code", dirs: []string{".claude"}},
		{name: "settings in .claude", engine: "claude-code", files: map[string]string{".claude/CLAUDE.md": "x", ".claude/settings.json": "{}"},
			want: []string{".claude"}},
		{name: "a subagent named CLAUDE.md", engine: "claude-code", files: map[string]string{".claude/agents/CLAUDE.md": "x"},
			want: []string{".claude"}},
		{name: "a directory named CLAUDE.md", engine: "claude-code", dirs: []string{".claude/CLAUDE.md"}, want: []string{".claude"}},
		{name: "a link named CLAUDE.md", engine: "claude-code", dirs: []string{".claude"}, links: map[string]string{".claude/CLAUDE.md": "/etc/hosts"},
			want: []string{".claude"}},
		{name: "a hidden file", engine: "claude-code", files: map[string]string{".claude/.x": "x"}, want: []string{".claude"}},
		{name: "mcp file", engine: "claude-code", files: map[string]string{".mcp.json": "{}"}, want: []string{".mcp.json"}},
		{name: "agy rules files", engine: "agy", files: map[string]string{".agents/AGENTS.md": "x", ".agents/GEMINI.md": "x", "AGENTS.md": "x"}},
		{name: "agy hooks", engine: "agy", files: map[string]string{".agents/AGENTS.md": "x", ".agents/hooks.json": "{}"},
			want: []string{".agents/hooks.json", ".agents"}},
		{name: "agy rules directory", engine: "agy", files: map[string]string{".agents/rules/style.md": "x"}, want: []string{".agents"}},
		{name: "agy legacy rules", engine: "agy", files: map[string]string{".agent/rules/style.md": "x"}, want: []string{".agent"}},
		{name: "codex config", engine: "codex", files: map[string]string{".codex/AGENTS.md": "x", ".codex/config.toml": ""}, want: []string{".codex"}},
		{name: "codex instructions only", engine: "codex", files: map[string]string{".codex/AGENTS.md": "x"}},
		{name: "grok config", engine: "grok", files: map[string]string{".grok/config.toml": "", ".cursor/mcp.json": "{}"},
			want: []string{".grok", ".cursor/mcp.json"}},
	}
	ctx := context.Background()
	drv := fake.NewLocal(t.TempDir())
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sb, err := drv.Create(ctx, sandbox.SandboxSpec{Image: "probe"})
			require.NoError(t, err)
			root, err := drv.HostPath(sb.ID(), sandbox.WorkspacePath)
			require.NoError(t, err)
			for _, d := range c.dirs {
				require.NoError(t, os.MkdirAll(filepath.Join(root, d), 0o755))
			}
			for name, content := range c.files {
				p := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
				require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
			}
			for name, target := range c.links {
				require.NoError(t, os.Symlink(target, filepath.Join(root, name)))
			}
			ad, ok := agents.Get(c.engine)
			require.True(t, ok)
			got, err := agentProbe(ctx, sb, ad.RepoPaths())
			require.NoError(t, err)
			if c.want == nil {
				assert.Empty(t, got.paths)
			} else {
				assert.Equal(t, c.want, got.paths)
			}
		})
	}
}
