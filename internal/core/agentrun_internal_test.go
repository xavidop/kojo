package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// The probe finds what each CLI would load from the workspace. Instruction
// files are text (ruling R20): at the root, and at the top of a directory
// RepoPaths names (.claude/CLAUDE.md, .agents/AGENTS.md), they count for
// nothing. Anything else in such a directory counts, a file of an
// instruction file's name further down (.claude/agents/CLAUDE.md is a
// subagent), a directory or a link of that name, and hidden files included.
// A directory the probe cannot list counts too (ruling R20a).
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
		modes  map[string]os.FileMode // set last
		asUser bool                   // root reads any directory: the case means nothing then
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
		{name: "a .claude it cannot list", engine: "claude-code", files: map[string]string{".claude/settings.json": "{}"},
			modes: map[string]os.FileMode{".claude": 0o311}, want: []string{".claude"}},
		{name: "a .claude it cannot list, with memory only", engine: "claude-code", files: map[string]string{".claude/CLAUDE.md": "x"},
			modes: map[string]os.FileMode{".claude": 0o311}, asUser: true, want: []string{".claude"}},
		{name: "a .claude it cannot search", engine: "claude-code", files: map[string]string{".claude/CLAUDE.md": "x"},
			modes: map[string]os.FileMode{".claude": 0o644}, asUser: true, want: []string{".claude"}},
		{name: "an .agents it cannot list", engine: "agy", files: map[string]string{".agents/AGENTS.md": "x"},
			modes: map[string]os.FileMode{".agents": 0o311}, asUser: true, want: []string{".agents"}},
	}
	ctx := context.Background()
	drv := fake.NewLocal(t.TempDir())
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.asUser && os.Geteuid() == 0 {
				t.Skip("root lists any directory: this case did not run")
			}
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
			for name, mode := range c.modes {
				p := filepath.Join(root, name)
				require.NoError(t, os.Chmod(p, mode))
				t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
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

// gettingDriver counts the sandboxes looked up.
type gettingDriver struct {
	*fake.Driver
	gets atomic.Int32
}

func (d *gettingDriver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	d.gets.Add(1)
	return d.Driver.Get(ctx, id)
}

// finalize reads nothing out of a sandbox, and so publishes nothing, while
// the checkpoint names a CLI's run that may still be running: the backstop
// of ruling R22, behind runAgent and runSkill ending the session. The error
// is transient, so the session is retried, a skill's start killing the run.
func TestFinalizeRefusesWhileACLIRunMayBeRunning(t *testing.T) {
	ctx := context.Background()
	drv := &gettingDriver{Driver: fake.New()}
	sb, err := drv.Create(ctx, sandbox.SandboxSpec{Image: "x"})
	require.NoError(t, err)
	r := &run{e: &Engine{Driver: drv}, ses: &store.Session{ID: "ses_1", Repo: "github/acme/adder"},
		st:  &state{AgentRun: "ar_1", Current: sb.ID(), BaseSHA: "0123456789abcdef0123456789abcdef01234567", Summary: "Done."},
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	err = r.finalize(ctx)
	require.ErrorIs(t, err, errCleanup)
	assert.Contains(t, err.Error(), "ar_1")
	assert.True(t, isTransient(err))
	assert.Nil(t, r.ses.Result, "no result was recorded")
	assert.Zero(t, drv.gets.Load(), "nothing was read out of the sandbox")
}

// An interrupted run whose sandbox is gone went with it: the record is
// cleared and no skill is told of changes that no longer exist. A sandbox
// the driver cannot look up ends the session instead (errCleanup), with
// the record kept for the retry.
func TestAnInterruptedRunWhoseSandboxIsGone(t *testing.T) {
	ctx := context.Background()
	drv := fake.New()
	sb, err := drv.Create(ctx, sandbox.SandboxSpec{Image: "x"})
	require.NoError(t, err)
	gone := sb.ID()
	require.NoError(t, drv.Destroy(ctx, gone))
	newRun := func(d sandbox.Driver) *run {
		return &run{e: &Engine{Driver: d, Store: memory.New()}, ses: &store.Session{ID: "ses_1"},
			st:  &state{AgentRun: "ar_1", AgentRunSandbox: gone, AgentRunSkill: "change"},
			log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	}

	r := newRun(drv)
	require.NoError(t, r.stopInterruptedRun(ctx))
	assert.Empty(t, r.st.AgentRun)
	assert.Empty(t, r.st.AgentRunSandbox)
	assert.Empty(t, r.st.AgentRunSkill)
	assert.Empty(t, r.st.Interrupted)

	r = newRun(failingGet{drv})
	err = r.stopInterruptedRun(ctx)
	require.ErrorIs(t, err, errCleanup)
	assert.True(t, isTransient(err))
	assert.Equal(t, "ar_1", r.st.AgentRun, "the record stays until the kill worked")
	assert.Equal(t, gone, r.st.AgentRunSandbox)
}

// failingGet is a driver that cannot say whether a sandbox exists.
type failingGet struct{ sandbox.Driver }

func (failingGet) Get(context.Context, string) (sandbox.Sandbox, error) {
	return nil, errors.New("the driver did not answer")
}

// noPolicy is a driver whose sandboxes take no policy.
type noPolicy struct{ sandbox.Driver }

func (d noPolicy) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	sb, err := d.Driver.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return noPolicyBox{sb}, nil
}

type noPolicyBox struct{ sandbox.Sandbox }

func (noPolicyBox) ApplyPolicy(context.Context, sandbox.Policy) error {
	return errors.New("the proxy is away")
}

// After the kill, the interrupted run's sandbox gets its skill's policy
// again, so the engine's host and key are out of it. When that fails the
// session ends and is retried (errCleanup) with the record kept: the key
// may still be usable there.
func TestAnInterruptedRunsSandboxPolicyIsPutBack(t *testing.T) {
	ctx := context.Background()
	drv := fake.NewLocal(t.TempDir())
	sb, err := drv.Create(ctx, sandbox.SandboxSpec{Image: "x"})
	require.NoError(t, err)
	widened := sandbox.Policy{EgressAllow: []string{"registry.example.com", "api.anthropic.com"},
		Credentials: []sandbox.CredentialRef{{Name: "anthropic", Hosts: []string{"api.anthropic.com"}}}}
	require.NoError(t, sb.ApplyPolicy(ctx, widened))
	sk := &skills.Skill{Name: "change", Kit: skills.Kit{Egress: skills.Egress{Allow: []string{"registry.example.com"}}}}
	newRun := func(d sandbox.Driver, skill string) *run {
		return &run{e: &Engine{Driver: d, Store: memory.New()}, ses: &store.Session{ID: "ses_1"},
			set: &skills.Set{Skills: map[string]*skills.Skill{"change": sk}},
			st:  &state{AgentRun: "ar_1", AgentRunSandbox: sb.ID(), AgentRunSkill: skill},
			log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	}
	policy := func() sandbox.Policy {
		pols := drv.Policies()
		require.NotEmpty(t, pols)
		require.Equal(t, sb.ID(), pols[len(pols)-1].SandboxID)
		return pols[len(pols)-1].Policy
	}

	r := newRun(noPolicy{drv}, "change")
	err = r.stopInterruptedRun(ctx)
	require.ErrorIs(t, err, errCleanup)
	assert.True(t, isTransient(err))
	assert.Equal(t, "ar_1", r.st.AgentRun, "the record stays until the policy is back")
	assert.Empty(t, r.st.Interrupted)

	r = newRun(drv, "change")
	require.NoError(t, r.stopInterruptedRun(ctx))
	assert.Equal(t, sandbox.Policy{EgressAllow: []string{"registry.example.com"}}, policy(), "the skill's policy, without the engine")
	assert.Empty(t, r.st.AgentRun)
	assert.Equal(t, "change", r.st.Interrupted)

	// A skill the session no longer resolves: nothing is allowed until a
	// skill runs there.
	require.NoError(t, sb.ApplyPolicy(ctx, widened))
	r = newRun(drv, "removed")
	require.NoError(t, r.stopInterruptedRun(ctx))
	assert.Empty(t, policy().EgressAllow)
	assert.Empty(t, policy().Credentials)
}
