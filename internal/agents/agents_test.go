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

// The command an adapter gives runs the binary the adapter names, which is
// the one the core looks for and installs. agy's is run by sh (its prompt is
// an argument), and its script names it.
func TestEveryCommandRunsTheAdaptersBinary(t *testing.T) {
	for _, name := range Names() {
		a, _ := Get(name)
		argv := a.Command(Config{Home: "/h", PromptFile: "/h/prompt.md"})
		require.NotEmpty(t, argv, name)
		if argv[0] == "sh" {
			require.Greater(t, len(argv), 2, name)
			assert.Contains(t, argv[2], "exec "+a.Binary()+" ", name)
			continue
		}
		assert.Equal(t, a.Binary(), argv[0], name)
	}
}
