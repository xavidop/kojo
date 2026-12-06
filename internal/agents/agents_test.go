package agents

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Instruction files carry text, not tools, hooks, servers, plugins or
// settings, so no adapter lists them among the paths that make a skill fall
// back to kōjō's own agent (ruling R20). The core's probe skips them at the
// top of a directory these paths name.
func TestNoAdapterListsInstructionFiles(t *testing.T) {
	instructions := map[string]bool{}
	for _, f := range InstructionFiles {
		instructions[strings.ToLower(f)] = true
	}
	for _, f := range []string{"CLAUDE.md", "CLAUDE.local.md", "Claude.md", "AGENTS.md", "Agents.md", "AGENT.md", "GEMINI.md"} {
		assert.Contains(t, InstructionFiles, f, "R20 names it")
	}
	require.ElementsMatch(t, []string{"agy", "claude-code", "codex", "grok"}, Names())
	for _, name := range Names() {
		a, _ := Get(name)
		paths := a.RepoPaths()
		assert.NotEmpty(t, paths, name)
		for _, p := range paths {
			assert.False(t, instructions[strings.ToLower(path.Base(p))], "%s lists %s", name, p)
		}
	}
}
