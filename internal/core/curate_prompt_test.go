package core

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
)

// promptSet is a working set of a repository's pass, numbered.
func promptSet(memories []store.Memory, why map[string]string, flags []store.Flag, lessons, notes []store.Memory,
	servers []curateServer) *workingSet {
	ws := &workingSet{Memories: memories, Why: why, Flags: flags, Lessons: lessons, Notes: notes, Servers: servers}
	if ws.Why == nil {
		ws.Why = map[string]string{}
	}
	for _, m := range memories {
		if ws.Why[m.ID] == "" {
			ws.Why[m.ID] = whyUnreviewed
		}
	}
	ws.number()
	return ws
}

var leftOut = regexp.MustCompile(`Left out of this message for room, so neither shown nor to be cited: ([^\n]*)\.`)

// leftOutLine is the prompt's line on what it left out, without its
// lead, or "".
func leftOutLine(prompt string) string {
	if m := leftOut.FindStringSubmatch(prompt); m != nil {
		return m[1]
	}
	return ""
}

func refsOf(ws *workingSet) []string {
	var out []string
	for _, ev := range ws.Evidence {
		out = append(out, ev.Ref)
	}
	return out
}

func TestTheCuratorsPromptIsBounded(t *testing.T) {
	c := &store.Curation{Scope: "repo:forgejo/acme/adder"}
	emoji := "\U0001F600" // four bytes

	t.Run("a set within the bound is shown whole", func(t *testing.T) {
		ws := promptSet([]store.Memory{{ID: "mem_a", Content: "Releases are tagged from main."}}, nil,
			[]store.Flag{{ID: "flag_a", Kind: "missing", About: store.FlagAboutRepository, What: "Nothing says how to deploy."}}, nil, nil, nil)
		prompt := curatePrompt(c, ws, nil, "")
		assert.Empty(t, leftOutLine(prompt))
		assert.Equal(t, []string{"F1", "M1"}, refsOf(ws))
		assert.True(t, strings.HasPrefix(prompt, "This pass reviews the team memory of the repository forgejo/acme/adder.\n\n"))
		assert.NotContains(t, prompt, "earlier-proposals", "no fence for what nobody turned down")
	})

	t.Run("what people turned down goes first, from the oldest", func(t *testing.T) {
		var earlier []store.Curation
		for p := range 5 {
			var ops []store.CurationOp
			for o := range 30 {
				ops = append(ops, store.CurationOp{Op: store.OpAdd, Topic: "t", Content: fmt.Sprintf("P%d-O%d ", p, o) + strings.Repeat(emoji, 200)})
			}
			earlier = append(earlier, store.Curation{ID: fmt.Sprintf("cur_%d", 9-p), Status: store.CurationRejected, Operations: ops})
		}
		// About 117 KiB of turned-down operations, and 20 KiB of memory.
		ws := promptSet([]store.Memory{{ID: "mem_a", Content: strings.Repeat("r", 20<<10)}}, nil,
			[]store.Flag{{ID: "flag_a", Kind: "missing", About: store.FlagAboutRepository, What: "Nothing says how to deploy."}}, nil,
			[]store.Memory{{ID: "mem_n", Server: "docs", Content: "The docs server holds the runbooks."}},
			[]curateServer{{Name: "docs", URL: true, Tools: []string{"search", "fetch"}}})
		prompt := curatePrompt(c, ws, earlier, "")
		require.LessOrEqual(t, len(prompt), curatePromptBytes)
		shown := strings.Count(prompt, "declined: add t: P")
		assert.Positive(t, shown)
		assert.Less(t, shown, 150)
		assert.Equal(t, fmt.Sprintf("%d operations people turned down", 150-shown), leftOutLine(prompt))
		assert.Contains(t, prompt, "declined: add t: P0-O0 ", "the newest proposal's stay")
		assert.NotContains(t, prompt, "P4-O29 ", "the oldest go first")
		assert.Len(t, ws.Notes, 1, "nothing else was left out")
		assert.False(t, ws.Servers[0].ToolsLeftOut)
		assert.Equal(t, []string{"F1", "M1", "N1"}, refsOf(ws))
	})

	t.Run("then notes, tool lists, memories, lessons, and flags last", func(t *testing.T) {
		var flags []store.Flag
		for i := range 40 {
			flags = append(flags, store.Flag{ID: fmt.Sprintf("flag_%02d", i), Kind: "wrong", About: store.FlagAboutRepository,
				What: strings.Repeat(emoji, maxFlagWhat), Correction: strings.Repeat(emoji, maxFlagCorrection),
				HowKnown: strings.Repeat(emoji, maxFlagHowKnown)})
		}
		var memories []store.Memory
		why := map[string]string{"mem_00": whyFlagged}
		for i := range 11 {
			memories = append(memories, store.Memory{ID: fmt.Sprintf("mem_%02d", i), Content: strings.Repeat("m", 1000)})
		}
		var lessons, notes []store.Memory
		for i := range 5 {
			lessons = append(lessons, store.Memory{ID: fmt.Sprintf("les_%02d", i), Kind: store.MemoryLesson, Content: strings.Repeat("l", 1000)})
		}
		for i := range 3 {
			notes = append(notes, store.Memory{ID: fmt.Sprintf("note_%02d", i), Kind: store.MemorySource, Server: "docs",
				Content: strings.Repeat("n", 1000)})
		}
		var tools []string
		for i := range 50 {
			tools = append(tools, fmt.Sprintf("tool_with_a_long_name_%02d", i))
		}
		servers := []curateServer{{Name: "docs", URL: true, Tools: tools}, {Name: "linear", URL: true, Tools: []string{"*"}}}
		ws := promptSet(memories, why, flags, lessons, notes, servers)

		prompt := curatePrompt(c, ws, nil, "")
		require.LessOrEqual(t, len(prompt), curatePromptBytes)
		kept := len(ws.Flags)
		require.Positive(t, kept)
		require.Less(t, kept, 40)
		assert.Equal(t, flags[:kept], ws.Flags, "flags are left out from the end")
		assert.Empty(t, ws.Notes)
		assert.Empty(t, ws.Memories, "the flagged memory went last of the memories")
		assert.Empty(t, ws.Why)
		assert.Empty(t, ws.Lessons)
		assert.True(t, ws.Servers[0].ToolsLeftOut)
		assert.False(t, ws.Servers[1].ToolsLeftOut, "every tool is shorter than saying it was left out")
		assert.Contains(t, prompt, "docs (url server): its tools are left out for room")
		assert.Contains(t, prompt, "linear (url server): every tool")
		assert.Equal(t, fmt.Sprintf("3 notes on sources, 1 server's tool list, 11 memories, 5 lessons, %d flags", 40-kept), leftOutLine(prompt))
		var want []string
		for i := range kept {
			want = append(want, fmt.Sprintf("F%d", i+1))
		}
		assert.Equal(t, want, refsOf(ws), "what was left out cannot be cited")
		assert.NotContains(t, prompt, "les_00")
		assert.NotContains(t, prompt, "note_00")
		assert.NotContains(t, prompt, "mem_00")
	})

	t.Run("a near duplicate goes with the memory it names, and a flagged memory stays", func(t *testing.T) {
		memories := []store.Memory{
			{ID: "mem_f", Content: "Flagged: " + strings.Repeat("f", 1000)},
			{ID: "mem_big", Content: strings.Repeat("b", 100<<10)},
			{ID: "mem_c", Content: strings.Repeat("c", 10<<10)},
			{ID: "mem_d", Content: strings.Repeat("d", 10<<10)},
		}
		why := map[string]string{"mem_f": whyFlagged, "mem_c": whyNear + "mem_d", "mem_d": whyNear + "mem_c"}
		lessons := []store.Memory{{ID: "les_a", Kind: store.MemoryLesson, Content: "Always run the tests."}}
		ws := promptSet(memories, why, nil, lessons, nil, nil)
		prompt := curatePrompt(c, ws, nil, "")
		require.LessOrEqual(t, len(prompt), curatePromptBytes)
		assert.Equal(t, []string{"mem_f", "mem_big"}, []string{ws.Memories[0].ID, ws.Memories[1].ID})
		assert.Len(t, ws.Memories, 2)
		assert.NotContains(t, prompt, "near duplicate of", "no line names a memory that is not shown")
		assert.Len(t, ws.Lessons, 1)
		assert.Equal(t, "2 memories", leftOutLine(prompt))
		assert.Equal(t, []string{"M1", "M2", "L1"}, refsOf(ws))

		// Further over the bound: the unflagged memory goes too, before
		// the lesson and the flagged memory.
		memories[1].Content = strings.Repeat("b", 130<<10)
		ws = promptSet(memories, map[string]string{"mem_f": whyFlagged, "mem_c": whyNear + "mem_d", "mem_d": whyNear + "mem_c"}, nil,
			lessons, nil, nil)
		prompt = curatePrompt(c, ws, nil, "")
		require.LessOrEqual(t, len(prompt), curatePromptBytes)
		require.Len(t, ws.Memories, 1)
		assert.Equal(t, "mem_f", ws.Memories[0].ID)
		assert.Len(t, ws.Lessons, 1)
		assert.Equal(t, "3 memories", leftOutLine(prompt))
	})

	t.Run("the sources are counted and never left out", func(t *testing.T) {
		// The most sources an object may hold, each described in the most
		// characters, of four bytes each.
		set := &mcpSet{}
		var sources []config.CurateSource
		var defs []models.ToolDef
		for i := range config.MaxCurateSources {
			name := fmt.Sprintf("source-%d", i)
			sources = append(sources, config.CurateSource{Server: name, About: strings.Repeat(emoji, config.MaxSourceAbout)})
			set.servers = append(set.servers, config.NamedMCPServer{Name: name})
			defs = append(defs, models.ToolDef{Name: name + mcpSep + "search"})
		}
		text := sourcesText(set, sources, defs)
		assert.Greater(t, len(text), 16000, "about 16 KB")
		var flags []store.Flag
		for i := range 40 {
			flags = append(flags, store.Flag{ID: fmt.Sprintf("flag_%02d", i), Kind: "wrong", About: store.FlagAboutRepository,
				What: strings.Repeat(emoji, maxFlagWhat), Correction: strings.Repeat(emoji, maxFlagCorrection)})
		}
		without := promptSet(nil, nil, slices.Clone(flags), nil, nil, nil)
		require.LessOrEqual(t, len(curatePrompt(c, without, nil, "")), curatePromptBytes)

		ws := promptSet(nil, nil, slices.Clone(flags), nil, nil, nil)
		prompt := curatePrompt(c, ws, nil, text)
		require.LessOrEqual(t, len(prompt), curatePromptBytes)
		assert.Contains(t, prompt, text, "whole")
		assert.Less(t, len(ws.Flags), len(without.Flags), "the sources take the room of flags")
		assert.Equal(t, fmt.Sprintf("%d flags", 40-len(ws.Flags)), leftOutLine(prompt))
	})

	t.Run("lessons go before a memory a flag names", func(t *testing.T) {
		memories := []store.Memory{
			{ID: "mem_f", Content: strings.Repeat("f", 30<<10)},
			{ID: "mem_x", Content: "Releases are tagged from main."},
		}
		var lessons []store.Memory
		for i := range 20 {
			lessons = append(lessons, store.Memory{ID: fmt.Sprintf("les_%02d", i), Kind: store.MemoryLesson, Content: strings.Repeat("l", 5<<10)})
		}
		ws := promptSet(memories, map[string]string{"mem_f": whyFlagged}, nil, lessons, nil, nil)
		prompt := curatePrompt(c, ws, nil, "")
		require.LessOrEqual(t, len(prompt), curatePromptBytes)
		require.Len(t, ws.Memories, 1)
		assert.Equal(t, "mem_f", ws.Memories[0].ID)
		assert.Less(t, len(ws.Lessons), 20)
		assert.Equal(t, lessons[:len(ws.Lessons)], ws.Lessons, "lessons are left out from the end")
		assert.Equal(t, fmt.Sprintf("1 memory, %d lessons", 20-len(ws.Lessons)), leftOutLine(prompt))
	})
}
