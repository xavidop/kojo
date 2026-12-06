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
// back to kōjō's own agent.
func TestNoAdapterListsInstructionFiles(t *testing.T) {
	instructions := []string{"claude.md", "claude.local.md", "agents.md", "agent.md", "gemini.md"}
	require.ElementsMatch(t, []string{"agy", "claude-code", "codex", "grok"}, Names())
	for _, name := range Names() {
		a, _ := Get(name)
		paths := a.RepoPaths()
		assert.NotEmpty(t, paths, name)
		for _, p := range paths {
			assert.NotContains(t, instructions, strings.ToLower(path.Base(p)), "%s lists %s", name, p)
		}
	}
}
