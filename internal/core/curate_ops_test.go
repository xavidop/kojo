package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// submit_curation has every argument the curator writes, an object per
// operation.
func TestSubmitCurationTool(t *testing.T) {
	assert.Equal(t, "submit_curation", submitCuration.Name)
	props := submitCuration.Schema["properties"].(map[string]any)
	assert.ElementsMatch(t, []string{"summary", "operations"}, slices.Collect(maps.Keys(props)))
	item := props["operations"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	assert.ElementsMatch(t, []string{"op", "ids", "id", "content", "topic", "kind", "skill", "server", "url", "path", "flag", "reason",
		"text", "evidence"}, slices.Collect(maps.Keys(item)))
}

func TestParseCuration(t *testing.T) {
	t.Run("more than 30 operations", func(t *testing.T) {
		hand := func(n int) json.RawMessage {
			ops := make([]map[string]any, n)
			for i := range ops {
				ops[i] = map[string]any{"op": "retire", "id": fmt.Sprintf("mem_%d", i), "reason": "stale", "evidence": []string{"M1"}}
			}
			b, err := json.Marshal(map[string]any{"summary": "Retire.", "operations": ops})
			require.NoError(t, err)
			return b
		}
		_, _, err := parseCuration(hand(31))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "31 operations")
		assert.Contains(t, err.Error(), "at most 30")
		_, ops, err := parseCuration(hand(30))
		require.NoError(t, err)
		assert.Len(t, ops, 30)
	})
	t.Run("arguments that do not decode", func(t *testing.T) {
		for _, in := range []string{``, `{`, `{"operations": "merge everything"}`, `{"operations": [{"ids": "M1"}]}`, `[]`} {
			_, _, err := parseCuration(json.RawMessage(in))
			assert.Error(t, err, in)
		}
	})
	t.Run("the fields", func(t *testing.T) {
		summary, ops, err := parseCuration(json.RawMessage(`{"summary": "  Two changes.  ", "operations": [
			{"op": " Rewrite ", "id": "mem_1", "content": "c", "topic": "t", "kind": "fact", "evidence": ["M1"]},
			{"op": "merge", "ids": ["M1", "M2"], "id": "M3", "content": "c", "evidence": ["M1", "M2"]},
			{"op": "for_people", "flag": "F3", "text": "Add a section on deploys.", "content": "not this", "evidence": ["F3"]},
			{"op": "add", "content": "c", "skill": "fix-bug", "url": "https://x.test", "evidence": ["S1"]},
			{"op": "note", "server": "linear", "content": "c", "evidence": ["N1"]},
			{"op": "dismiss", "flag": "f2", "reason": "covered", "evidence": ["F2"]},
			{"op": "file", "path": "build.md", "content": "# Build", "evidence": ["M1"]}
		]}`))
		require.NoError(t, err)
		assert.Equal(t, "Two changes.", summary)
		assert.Equal(t, []store.CurationOp{
			{Op: "rewrite", IDs: []string{"mem_1"}, Content: "c", Topic: "t", Kind: "fact", Evidence: []string{"M1"}},
			{Op: "merge", IDs: []string{"M1", "M2", "M3"}, Content: "c", Evidence: []string{"M1", "M2"}},
			{Op: "for_people", Flag: "F3", Content: "Add a section on deploys.", Evidence: []string{"F3"}},
			{Op: "add", Content: "c", Skill: "fix-bug", URL: "https://x.test", Evidence: []string{"S1"}},
			{Op: "note", Server: "linear", Content: "c", Evidence: []string{"N1"}},
			{Op: "dismiss", Flag: "f2", Reason: "covered", Evidence: []string{"F2"}},
			{Op: "file", Path: "build.md", Content: "# Build", Evidence: []string{"M1"}},
		}, ops)
		_, ops, err = parseCuration(json.RawMessage(`{"summary": "Nothing to change."}`))
		require.NoError(t, err)
		assert.Empty(t, ops)
	})
}

// opKey is the same for the same operation written with other capitals and
// spacing, and differs for anything else it names.
func TestOpKeyIgnoresCaseAndSpacing(t *testing.T) {
	op := store.CurationOp{Op: store.OpMerge, IDs: []string{"mem_b", "mem_a"}, Content: "Run make lint before every push."}
	same := store.CurationOp{ID: "O7", Op: store.OpMerge, IDs: []string{"mem_a", "mem_b"}, Content: "  run MAKE lint\n\tbefore   every push ",
		Topic: "another topic", Kind: store.MemoryProcedure, Evidence: []string{"M9"}}
	assert.Equal(t, opKey(op), opKey(same))
	for name, other := range map[string]store.CurationOp{
		"content": {Op: store.OpMerge, IDs: []string{"mem_a", "mem_b"}, Content: "Run make test before every push."},
		"ids":     {Op: store.OpMerge, IDs: []string{"mem_a", "mem_c"}, Content: op.Content},
		"op":      {Op: store.OpRewrite, IDs: []string{"mem_a", "mem_b"}, Content: op.Content},
		"flag":    {Op: store.OpMerge, IDs: []string{"mem_a", "mem_b"}, Flag: "flg_1", Content: op.Content},
		"server":  {Op: store.OpMerge, IDs: []string{"mem_a", "mem_b"}, Server: "linear", Content: op.Content},
		"path":    {Op: store.OpMerge, IDs: []string{"mem_a", "mem_b"}, Path: "build.md", Content: op.Content},
	} {
		assert.NotEqual(t, opKey(op), opKey(other), name)
	}
	assert.Equal(t, opKey(store.CurationOp{Op: store.OpDismiss, Flag: "flg_1", Reason: "covered"}),
		opKey(store.CurationOp{Op: store.OpDismiss, Flag: "flg_1", Reason: "wrong"}), "a reason is not part of the key")
}

// opsFixture is a pass over curateRepo: memories of every kind in its
// working set, two flags, a note on linear, the servers linear and docs,
// two source results, and proposals people decided.
type opsFixture struct {
	e  *Engine
	in curateInput
	at func(h int) time.Time
	// fact1 to gone are M1 to M10 of the set, skilled M11, oldLesson M12;
	// lessonA1 is also L1, note N1.
	fact1, fact2, proc, legacy, big, lessonA1, lessonA2, lessonB, curated, gone, note *store.Memory
	skilled, oldLesson, personal, other, org                                          *store.Memory
	flag1, flag2                                                                      *store.Flag
	// d1 is the newest proposal a person decided, d3 the third newest.
	d1, d3 *store.Curation
}

const (
	deployLink = "https://wiki.acme.test/@team/deploy"
	reviewURL  = "https://forgejo.acme.test/acme/api/pulls/"
)

// Links S1's result held that an add may not carry: one with a zero-width
// space, one with a bidi override, one with a space, one of 2,049 bytes;
// and one of 2,048 bytes, which it may.
var (
	zeroWidthLink = "https://wiki.acme.test/dep" + string(rune(0x200b)) + "loy"
	overrideLink  = "https://wiki.acme.test/" + string(rune(0x202e)) + "yolped"
	spacedLink    = "https://wiki.acme.test/deploy page"
	longestLink   = "https://wiki.acme.test/" + strings.Repeat("a", 2048-len("https://wiki.acme.test/"))
	tooLongLink   = longestLink + "a"
)

func newOpsFixture(t *testing.T) *opsFixture {
	t.Helper()
	ctx := context.Background()
	f := &opsFixture{e: curateEngine(t, noEmbedder{})}
	base := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	f.at = func(h int) time.Time { return base.Add(time.Duration(h) * time.Hour) }
	mem := func(kind, source, content string, h int) *store.Memory {
		return &store.Memory{Repo: curateRepo, Kind: kind, Source: source, Content: content, CreatedAt: f.at(h)}
	}
	lesson := func(skill, source, url, content string, h int) *store.Memory {
		m := mem(store.MemoryLesson, source, content, h)
		m.Skill, m.URL = skill, url
		return m
	}
	f.fact1 = mem(store.MemoryFact, "session:ses_1", "The deploy script lives in ops/deploy.sh.", 1)
	f.fact2 = mem(store.MemoryFact, "user:ana@acme.test", "Deploys need the staging key from the vault.", 2)
	f.proc = mem(store.MemoryProcedure, "session:ses_2", "To cut a release, tag main and run make release.", 3)
	f.legacy = mem("", "seed", "CI runs on the self-hosted runners.", 4)
	f.big = mem(store.MemoryFact, "seed", strings.Repeat("x", 4000), 5)
	f.lessonA1 = lesson("fix-bug", store.ReviewSource(4, "bo"), reviewURL+"4#issuecomment-1", "Name the failing test in the commit.", 6)
	f.lessonA2 = lesson("fix-bug", store.ReviewSource(5, "al"), reviewURL+"5#issuecomment-2", "Keep a fix to the lines the bug needs.", 7)
	f.lessonB = lesson("write-tests", store.ReviewSource(6, "cy"), reviewURL+"6#issuecomment-3", "Put table tests in one function.", 8)
	// A lesson the curator wrote: its origins are the reviews of what it
	// replaced, one of them lessonA2's comment, recorded earlier.
	f.curated = lesson("fix-bug", store.CuratorSource("cur_old"), "", "Run the linter before pushing a fix.", 9)
	f.curated.Origins = []store.MemoryOrigin{
		{Source: store.ReviewSource(9, "di"), URL: reviewURL + "9#issuecomment-9", At: f.at(-48)},
		{Source: store.ReviewSource(5, "al"), URL: reviewURL + "5#issuecomment-2", At: f.at(5)},
	}
	f.gone = mem(store.MemoryFact, "session:ses_3", "The old build used Jenkins.", 10)
	f.note = mem(store.MemorySource, "user:ana@acme.test", "Issues of the API team are in the API project.", 11)
	f.note.Server = "linear"
	f.personal = mem(store.MemoryFact, "user:ana@acme.test", "Ana likes short commits.", 12)
	f.personal.Person = "email:ana@acme.test"
	f.other = mem(store.MemoryFact, "seed", "The web app is built with Vite.", 13)
	f.other.Repo = "forgejo/acme/web"
	f.org = mem(store.MemoryFact, "seed", "Every repository uses conventional commits.", 14)
	f.org.Repo = ""
	f.skilled = mem(store.MemoryFact, "session:ses_4", "Bug fixes keep the reproduction script in hack/.", 15)
	f.skilled.Skill = "fix-bug"
	// A review lesson an older replica saved without a kind.
	f.oldLesson = lesson("fix-bug", store.ReviewSource(10, "ed"), reviewURL+"10#issuecomment-10", "Link the issue in a fix.", 16)
	f.oldLesson.Kind = ""
	addMemories(t, f.e, f.fact1, f.fact2, f.proc, f.legacy, f.big, f.lessonA1, f.lessonA2, f.lessonB, f.curated, f.gone, f.note,
		f.personal, f.other, f.org, f.skilled, f.oldLesson)
	scope := store.RepoScope(curateRepo)
	f.flag1 = &store.Flag{Scope: scope, Repo: curateRepo, Kind: "wrong", About: store.FlagAboutMemory, Subject: f.fact1.ID, What: "moved"}
	f.flag2 = &store.Flag{Scope: scope, Repo: curateRepo, Kind: "missing", About: store.FlagAboutOther, What: "no word on deploys"}
	require.NoError(t, f.e.Store.AddFlag(ctx, f.flag1))
	require.NoError(t, f.e.Store.AddFlag(ctx, f.flag2))
	_, err := f.e.Config.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://mcp.linear.test/mcp", Tools: []string{"list_issues"}},
		"docs":   {Command: []string{"docs-mcp"}, Tools: []string{"*"}},
	}}, "test", "")
	require.NoError(t, err)

	// The servers the pass was shown are those of the configuration above,
	// as curateSet reads them from the session's snapshot.
	ws := &workingSet{Flags: []store.Flag{*f.flag1, *f.flag2}, Lessons: []store.Memory{*f.lessonA1}, Notes: []store.Memory{*f.note},
		Servers: []curateServer{{Name: "docs", Tools: []string{"*"}}, {Name: "linear", URL: true, Tools: []string{"list_issues"}}},
		// The .factory/memory files a pass in git mode was written against.
		Files: map[string]string{"old.md": "Old notes.\n", "build.md": "# Build\n\nmake\n"}}
	for _, m := range []*store.Memory{f.fact1, f.fact2, f.proc, f.legacy, f.big, f.lessonA1, f.lessonA2, f.lessonB, f.curated, f.gone,
		f.skilled, f.oldLesson} {
		ws.Memories = append(ws.Memories, *m)
	}
	ws.number()
	for ref, id := range map[string]string{"F1": f.flag1.ID, "M1": f.fact1.ID, "M6": f.lessonA1.ID, "M10": f.gone.ID,
		"M11": f.skilled.ID, "M12": f.oldLesson.ID, "L1": f.lessonA1.ID, "N1": f.note.ID} {
		ev, ok := ws.ref(ref)
		require.True(t, ok, ref)
		require.Equal(t, id, ev.FlagID+ev.MemoryID, ref)
	}
	// Retired after the set was built: the checks read the store now.
	require.NoError(t, f.e.Store.RetireMemory(ctx, f.gone.ID, ""))
	refs := append(ws.Evidence,
		store.Evidence{Ref: "S1", Kind: store.EvidenceSource, Server: "linear"},
		store.Evidence{Ref: "S2", Kind: store.EvidenceSource, Server: "linear"})
	f.in = curateInput{Scope: scope, Set: ws, Refs: refs, SourceLinks: map[string][]string{
		"S1": {deployLink, zeroWidthLink, overrideLink, spacedLink, longestLink, tooLongLink},
		"S2": {"https://docs.acme.test/build"},
	}}

	// Proposals, oldest first. Only rejected, applied and partly applied
	// ones were decided by a person; the five newest of those count.
	put := func(scope, status string, ops ...store.CurationOp) *store.Curation {
		c := &store.Curation{Scope: scope, Status: status, Operations: ops}
		require.NoError(t, f.e.Store.PutCuration(ctx, c))
		return c
	}
	addOp := func(content, decision string) store.CurationOp {
		return store.CurationOp{Op: store.OpAdd, Content: content, Kind: store.MemoryFact, Evidence: []string{"M1"}, Decision: decision}
	}
	put(scope, store.CurationRejected, addOp("The staging database is reset every Sunday.", "")) // the sixth newest
	put(scope, store.CurationApplied, addOp("Applied long ago.", store.OpApplied))
	put(scope, store.CurationPartlyApplied, addOp("Declined long ago.", store.OpDeclined))
	put(scope, store.CurationExpired, addOp("Nobody decided this one.", ""))
	put(scope, store.CurationFailed, addOp("This pass failed.", ""))
	put(scope, store.CurationNothing)
	f.d3 = put(scope, store.CurationRejected, addOp("A person rejected this proposal.", ""))
	put(scope, store.CurationApplied, addOp("Applied of late.", store.OpApplied))
	f.d1 = put(scope, store.CurationPartlyApplied,
		addOp("A person approved this one.", store.OpApplied),
		store.CurationOp{Op: store.OpDismiss, Flag: f.flag2.ID, Reason: "covered", Evidence: []string{"F2"}, Decision: store.OpDeclined},
		store.CurationOp{Op: store.OpMerge, IDs: []string{f.fact2.ID, f.fact1.ID}, Content: "Deploys run ops/deploy.sh with the staging key.",
			Kind: store.MemoryFact, Evidence: []string{"M1", "M2"}, Decision: store.OpDeclined})
	put(store.ScopeOrg, store.CurationRejected, addOp("The organization's pass proposed this.", ""))
	return f
}

// numbered gives expected kept operations their IDs, O1 onwards.
func numbered(ops ...store.CurationOp) []store.CurationOp {
	for i := range ops {
		ops[i].ID = fmt.Sprintf("O%d", i+1)
	}
	return ops
}

// ownOrigin is what a memory replaced by an operation leaves in its origins
// when it had none of its own.
func ownOrigin(m *store.Memory) store.MemoryOrigin {
	return store.MemoryOrigin{Source: m.Source, URL: m.URL, At: m.CreatedAt}
}

// Every check of checkCuration, in its order, with the line it writes.
func TestCheckCuration(t *testing.T) {
	f := newOpsFixture(t)
	ev := func(refs ...string) []string { return refs }
	ids := func(refs ...string) []string { return refs }
	merge := func(content string, ids []string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpMerge, IDs: ids, Content: content, Evidence: refs}
	}
	rewrite := func(id, content string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpRewrite, IDs: []string{id}, Content: content, Evidence: refs}
	}
	retire := func(id, reason string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpRetire, IDs: []string{id}, Reason: reason, Evidence: refs}
	}
	add := func(content string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpAdd, Content: content, Evidence: refs}
	}
	note := func(server, content string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpNote, Server: server, Content: content, Evidence: refs}
	}
	dismiss := func(flag, reason string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpDismiss, Flag: flag, Reason: reason, Evidence: refs}
	}
	forPeople := func(flag, text string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpForPeople, Flag: flag, Content: text, Evidence: refs}
	}
	with := func(op store.CurationOp, change func(*store.CurationOp)) store.CurationOp {
		change(&op)
		return op
	}
	fact := func(content string, refs ...string) store.CurationOp {
		return store.CurationOp{Op: store.OpAdd, Content: content, Kind: store.MemoryFact, Evidence: refs}
	}
	long := func(n int) string { return strings.Repeat("y", n) }

	many := func(n int) []string {
		var ids []string
		for i := range n {
			ids = append(ids, fmt.Sprintf("mem_%03d", i))
		}
		return ids
	}

	for _, c := range []struct {
		name string
		git  bool
		// scope is the pass's scope when it is not the fixture's.
		scope   string
		ops     []store.CurationOp
		kept    []store.CurationOp
		dropped []string
	}{
		// 1. The operation exists in this mode.
		{name: "an unknown operation",
			ops:     []store.CurationOp{{Op: "delete", IDs: ids("M1"), Evidence: ev("M1")}, {Op: "", Content: "x", Evidence: ev("M1")}},
			dropped: []string{"operation 1 (delete): there is no such operation", "operation 2 (-): there is no such operation"}},
		{name: "a file without git",
			ops:     []store.CurationOp{{Op: store.OpFile, Path: "build.md", Content: "# Build", Evidence: ev("M1")}},
			dropped: []string{"operation 1 (file): only a repository whose knowledge is in git writes files"}},
		{name: "a note in git mode is a file", git: true,
			ops: []store.CurationOp{note("linear", " Issues are in the Adder project. ", "N1"),
				{Op: store.OpFile, Path: "sources/docs.md", Content: "The docs server has the runbooks.\n", Evidence: ev("M1")},
				note("docs", "The docs again.", "M1")},
			kept: numbered(store.CurationOp{Op: store.OpFile, Path: "sources/linear.md", Content: "Issues are in the Adder project.\n",
				Server: "linear", Kind: store.MemorySource, Evidence: ev("N1")},
				store.CurationOp{Op: store.OpRetire, IDs: []string{f.note.ID}, Path: "sources/linear.md",
					Reason: "Its note is now the file sources/linear.md.", Evidence: ev("N1")},
				store.CurationOp{Op: store.OpFile, Path: "sources/docs.md", Content: "The docs server has the runbooks.\n", Server: "docs",
					Kind: store.MemorySource, Evidence: ev("M1")}),
			dropped: []string{"operation 3 (note): operation 2 already changes the note on docs"}},
		{name: "the files' checks in a pass", git: true,
			ops: []store.CurationOp{{Op: store.OpFile, Path: "../x.md", Content: "x", Evidence: ev("M1")},
				retire("M1", "Folded into build.md.", "M1"),
				with(retire("M2", "Folded.", "M2"), func(op *store.CurationOp) { op.Path = "nowhere.md" }),
				{Op: store.OpRemoveFile, Path: "build.md", Evidence: ev("M1")}},
			kept: numbered(store.CurationOp{Op: store.OpRetire, IDs: []string{f.fact1.ID}, Reason: "Folded into build.md.", Evidence: ev("M1")},
				store.CurationOp{Op: store.OpRemoveFile, Path: "build.md", Evidence: ev("M1")}),
			dropped: []string{"operation 1 (file): its path is not a file under .factory/memory: a clean relative path of letters, digits, '.', '_' and '-' that ends in .md",
				"operation 3 (retire): its path names no file the directory has after the proposal"}},
		{name: "a merge, a rewrite and an add in git mode", git: true,
			ops: []store.CurationOp{merge("x", ids("M1", "M2"), "M1"), rewrite("M3", "x", "M3"), add("x", "M1"),
				{Op: store.OpFile, Path: "build.md", Content: "# Build\n", Evidence: ev("M1")},
				{Op: store.OpRemoveFile, Path: "old.md", Evidence: ev("M4")}},
			kept: numbered(store.CurationOp{Op: store.OpFile, Path: "build.md", Content: "# Build\n", Evidence: ev("M1")},
				store.CurationOp{Op: store.OpRemoveFile, Path: "old.md", Evidence: ev("M4")}),
			dropped: []string{
				"operation 1 (merge): a repository whose knowledge is in git changes it with file operations",
				"operation 2 (rewrite): a repository whose knowledge is in git changes it with file operations",
				"operation 3 (add): a repository whose knowledge is in git changes it with file operations",
			}},

		// 2. Evidence.
		{name: "no evidence left",
			ops:     []store.CurationOp{add("Deploys go through ops/deploy.sh.", "E1", "M99", " "), add("Deploys go through ops/deploy.sh.")},
			dropped: []string{"operation 1 (add): it cites no evidence the pass was shown", "operation 2 (add): it cites no evidence the pass was shown"}},
		{name: "unknown references are left out",
			ops:     []store.CurationOp{add("Deploys go through ops/deploy.sh.", "M1", "X9", "M1", "S7")},
			kept:    numbered(fact("Deploys go through ops/deploy.sh.", "M1")),
			dropped: []string{"operation 1 (add): kept without the 2 references it cites that the pass was not shown"}},
		{name: "references are trimmed and upper-cased",
			ops: []store.CurationOp{{Op: " Merge ", IDs: ids("m1", " M2 "), Content: " Deploys run ops/deploy.sh with the vault's staging key. ",
				Evidence: ev(" m1", "f1 ", "M1")}},
			kept: numbered(store.CurationOp{Op: store.OpMerge, IDs: ids(f.fact1.ID, f.fact2.ID),
				Content: "Deploys run ops/deploy.sh with the vault's staging key.", Kind: store.MemoryFact, Evidence: ev("M1", "F1"),
				Origins: []store.MemoryOrigin{ownOrigin(f.fact1), ownOrigin(f.fact2)}})},

		// 3. Live team memories of the scope, and how many.
		{name: "a personal memory's ID",
			ops:     []store.CurationOp{retire(f.personal.ID, "stale", "M1")},
			dropped: []string{"operation 1 (retire): " + f.personal.ID + " is a personal memory"}},
		{name: "a memory retired since the set was built",
			ops:     []store.CurationOp{rewrite("M10", "The build uses GitHub Actions.", "M10")},
			dropped: []string{"operation 1 (rewrite): " + f.gone.ID + " is retired"}},
		{name: "another repository's memory",
			ops:     []store.CurationOp{merge("x", ids("M1", f.other.ID), "M1")},
			dropped: []string{"operation 1 (merge): " + f.other.ID + " is a memory of another scope"}},
		{name: "the organization's memory in a repository's pass",
			ops:     []store.CurationOp{retire(f.org.ID, "stale", "M1")},
			dropped: []string{"operation 1 (retire): " + f.org.ID + " is a memory of another scope"}},
		{name: "a repository's memory in the organization's pass", scope: store.ScopeOrg,
			ops:     []store.CurationOp{retire(f.fact1.ID, "stale", "M1")},
			dropped: []string{"operation 1 (retire): " + f.fact1.ID + " is a memory of another scope"}},
		{name: "an ID that names nothing",
			ops:     []store.CurationOp{retire("mem_nothing", "stale", "M1"), retire("M77", "stale", "M1")},
			dropped: []string{"operation 1 (retire): mem_nothing is not a memory", "operation 2 (retire): M77 is not a memory"}},
		{name: "a merge of one",
			ops:     []store.CurationOp{merge("x", ids("M1"), "M1"), merge("x", nil, "M1")},
			dropped: []string{"operation 1 (merge): a merge needs two or more memories", "operation 2 (merge): a merge needs two or more memories"}},
		{name: "a merge of more than 150",
			ops: []store.CurationOp{merge("x", many(151), "M1"), merge("x", many(150), "M1")},
			// 150 pass the count and are read; the first names nothing.
			dropped: []string{"operation 1 (merge): it names more than 150 memories", "operation 2 (merge): mem_000 is not a memory"}},
		{name: "two references to one memory",
			ops: []store.CurationOp{merge("x", ids("M6", "L1"), "M6", "L1"), merge("x", ids("M1", f.fact1.ID), "M1"),
				retire("M6", "superseded", "L1")},
			kept: numbered(store.CurationOp{Op: store.OpRetire, IDs: ids(f.lessonA1.ID), Reason: "superseded", Evidence: ev("L1")}),
			dropped: []string{"operation 1 (merge): its ids name one memory: a merge needs two or more",
				"operation 2 (merge): its ids name one memory: a merge needs two or more"}},
		{name: "a rewrite or a retire of more or less than one",
			ops: []store.CurationOp{{Op: store.OpRewrite, IDs: ids("M1", "M2"), Content: "x", Evidence: ev("M1")},
				{Op: store.OpRetire, Reason: "stale", Evidence: ev("M1")}},
			dropped: []string{"operation 1 (rewrite): a rewrite names exactly one memory", "operation 2 (retire): a retire names exactly one memory"}},
		{name: "a retire needs a reason of at most 300 characters",
			ops:  []store.CurationOp{retire("M1", " ", "M1"), retire("M2", long(301), "M2"), retire("M3", long(300), "M3")},
			kept: numbered(store.CurationOp{Op: store.OpRetire, IDs: ids(f.proc.ID), Reason: long(300), Evidence: ev("M3")}),
			dropped: []string{"operation 1 (retire): a retire needs a reason",
				"operation 2 (retire): its reason is longer than 300 characters"}},
		{name: "memories named by operations that name none",
			ops: []store.CurationOp{with(add("x", "M1"), func(o *store.CurationOp) { o.IDs = ids("M1") }),
				with(note("linear", "x", "N1"), func(o *store.CurationOp) { o.IDs = ids("N1") }),
				with(dismiss("F1", "covered", "F1"), func(o *store.CurationOp) { o.IDs = ids("M1") })},
			dropped: []string{"operation 1 (add): only merge, rewrite and retire name memories",
				"operation 2 (note): only merge, rewrite and retire name memories",
				"operation 3 (dismiss): only merge, rewrite and retire name memories"}},
		{name: "a source note in a merge and a rewrite, and retired",
			ops:  []store.CurationOp{merge("x", ids("N1", "M1"), "N1"), rewrite("N1", "x", "N1"), retire("N1", "the project moved", "N1")},
			kept: numbered(store.CurationOp{Op: store.OpRetire, IDs: ids(f.note.ID), Reason: "the project moved", Evidence: ev("N1")}),
			dropped: []string{"operation 1 (merge): " + f.note.ID + " is a note on a source, which only a note operation changes",
				"operation 2 (rewrite): " + f.note.ID + " is a note on a source, which only a note operation changes"}},

		// 4. No memory in two operations.
		{name: "an ID in two operations",
			ops: []store.CurationOp{retire("M2", "stale", "M2"), merge("x", ids("M1", "M2"), "M1"), rewrite("M2", "y", "M2"),
				merge("Deploys use ops/deploy.sh and the staging key.", ids("M1", "M3"), "M1")},
			kept: numbered(store.CurationOp{Op: store.OpRetire, IDs: ids(f.fact2.ID), Reason: "stale", Evidence: ev("M2")},
				store.CurationOp{Op: store.OpMerge, IDs: ids(f.fact1.ID, f.proc.ID), Content: "Deploys use ops/deploy.sh and the staging key.",
					Kind: store.MemoryFact, Evidence: ev("M1"), Origins: []store.MemoryOrigin{ownOrigin(f.fact1), ownOrigin(f.proc)}}),
			dropped: []string{"operation 2 (merge): " + f.fact2.ID + " is already named by operation 1",
				"operation 3 (rewrite): " + f.fact2.ID + " is already named by operation 1"}},
		{name: "a dropped operation names nothing",
			ops: []store.CurationOp{rewrite("M2", "", "M2"), rewrite("M2", "Deploys need the vault's staging key.", "M2")},
			kept: numbered(store.CurationOp{Op: store.OpRewrite, IDs: ids(f.fact2.ID), Content: "Deploys need the vault's staging key.",
				Kind: store.MemoryFact, Evidence: ev("M2"), Origins: []store.MemoryOrigin{ownOrigin(f.fact2)}}),
			dropped: []string{"operation 1 (rewrite): its content is empty"}},

		// 5. Content, topic, kind and skill.
		{name: "content of 2,001 bytes replacing a 4,000-byte row",
			ops: []store.CurationOp{rewrite("M5", long(2001), "M5"), rewrite("M5", " "+long(2000)+"\n", "M5")},
			kept: numbered(store.CurationOp{Op: store.OpRewrite, IDs: ids(f.big.ID), Content: long(2000), Kind: store.MemoryFact,
				Evidence: ev("M5"), Origins: []store.MemoryOrigin{ownOrigin(f.big)}}),
			dropped: []string{"operation 1 (rewrite): its content is 2001 bytes, more than 2000"}},
		{name: "a topic of more than one line or 80 characters",
			ops: []store.CurationOp{with(add("x", "M1"), func(o *store.CurationOp) { o.Topic = "deploy\nnotes" }),
				with(add("x", "M1"), func(o *store.CurationOp) { o.Topic = long(81) }),
				with(add("Deploys go through ops/deploy.sh.", "M1"), func(o *store.CurationOp) { o.Topic = " " + long(80) + " " })},
			kept: numbered(with(fact("Deploys go through ops/deploy.sh.", "M1"), func(o *store.CurationOp) { o.Topic = long(80) })),
			dropped: []string{"operation 1 (add): its topic is not one plain line of at most 80 characters",
				"operation 2 (add): its topic is not one plain line of at most 80 characters"}},
		{name: "a topic with an invisible character",
			ops: []store.CurationOp{with(add("x", "M1"), func(o *store.CurationOp) { o.Topic = "dep\u200bloys" }),
				with(add("y", "M1"), func(o *store.CurationOp) { o.Topic = "\u202esyolped" }),
				with(add("z", "M1"), func(o *store.CurationOp) { o.Topic = "deploys\u00adnotes" })},
			dropped: []string{"operation 1 (add): its topic is not one plain line of at most 80 characters",
				"operation 2 (add): its topic is not one plain line of at most 80 characters",
				"operation 3 (add): its topic is not one plain line of at most 80 characters"}},
		{name: "kinds the model cannot write",
			ops: []store.CurationOp{with(merge("x", ids("M1", "M2"), "M1"), func(o *store.CurationOp) { o.Kind = "source" }),
				with(rewrite("M3", "x", "M3"), func(o *store.CurationOp) { o.Kind = "nonsense" }),
				with(add("x", "M1"), func(o *store.CurationOp) { o.Kind = "lesson" }),
				with(add("x", "M1"), func(o *store.CurationOp) { o.Kind = "a\nvery long kind that goes on and on and on" })},
			dropped: []string{`operation 1 (merge): its kind "source" is not fact or procedure`,
				`operation 2 (rewrite): its kind "nonsense" is not fact or procedure`,
				`operation 3 (add): its kind "lesson" is not fact or procedure`,
				`operation 4 (add): its kind "a very long kind that goes on a…" is not fact or procedure`}},
		{name: "a kind filled by code",
			ops: []store.CurationOp{merge("Deploys run ops/deploy.sh, which needs the staging key.", ids("M1", "M2"), "M1"),
				rewrite("M3", "To cut a release, tag main and run make release from a clean tree.", "M3"),
				merge("CI runs on self-hosted runners; releases are tagged from main.", ids("M4", "M9X"), "M4"),
				with(add("Releases are tagged from main.", "M3"), func(o *store.CurationOp) { o.Kind = " Procedure " }),
				add("The vault holds the staging key.", "M2")},
			kept: numbered(
				store.CurationOp{Op: store.OpMerge, IDs: ids(f.fact1.ID, f.fact2.ID), Content: "Deploys run ops/deploy.sh, which needs the staging key.",
					Kind: store.MemoryFact, Evidence: ev("M1"), Origins: []store.MemoryOrigin{ownOrigin(f.fact1), ownOrigin(f.fact2)}},
				store.CurationOp{Op: store.OpRewrite, IDs: ids(f.proc.ID), Content: "To cut a release, tag main and run make release from a clean tree.",
					Kind: store.MemoryProcedure, Evidence: ev("M3"), Origins: []store.MemoryOrigin{ownOrigin(f.proc)}},
				with(fact("Releases are tagged from main.", "M3"), func(o *store.CurationOp) { o.Kind = store.MemoryProcedure }),
				fact("The vault holds the staging key.", "M2")),
			dropped: []string{"operation 3 (merge): M9X is not a memory"}},
		{name: "a merge of a fact and a procedure with no kind",
			ops: []store.CurationOp{merge("Deploys use ops/deploy.sh; releases are tagged from main.", ids("M1", "M3"), "M1")},
			kept: numbered(store.CurationOp{Op: store.OpMerge, IDs: ids(f.fact1.ID, f.proc.ID),
				Content: "Deploys use ops/deploy.sh; releases are tagged from main.", Kind: store.MemoryFact, Evidence: ev("M1"),
				Origins: []store.MemoryOrigin{ownOrigin(f.fact1), ownOrigin(f.proc)}})},
		{name: "an add's skill",
			ops: []store.CurationOp{with(add("x", "M1"), func(o *store.CurationOp) { o.Skill = "Fix Bug!" }),
				with(add("Bugs come with a failing test.", "M6"), func(o *store.CurationOp) { o.Skill = "fix-bug" })},
			kept:    numbered(with(fact("Bugs come with a failing test.", "M6"), func(o *store.CurationOp) { o.Skill = "fix-bug" })),
			dropped: []string{"operation 1 (add): its skill is not a skill's name"}},
		{name: "a merge or a rewrite keeps the skill its memories share",
			ops: []store.CurationOp{
				with(merge("Deploys use ops/deploy.sh and the vault's staging key.", ids("M1", "M2"), "M1"),
					func(o *store.CurationOp) { o.Skill = "write-tests" }),
				with(rewrite("M11", "Bug fixes keep the reproduction script in hack/repro.", "M11"),
					func(o *store.CurationOp) { o.Skill = "write-tests" }),
				with(merge("Releases are tagged from main; CI runs on self-hosted runners.", ids("M3", "M4"), "M3"),
					func(o *store.CurationOp) { o.Skill = "Not A Skill!" }),
			},
			kept: numbered(
				store.CurationOp{Op: store.OpMerge, IDs: ids(f.fact1.ID, f.fact2.ID), Content: "Deploys use ops/deploy.sh and the vault's staging key.",
					Kind: store.MemoryFact, Evidence: ev("M1"), Origins: []store.MemoryOrigin{ownOrigin(f.fact1), ownOrigin(f.fact2)}},
				store.CurationOp{Op: store.OpRewrite, IDs: ids(f.skilled.ID), Content: "Bug fixes keep the reproduction script in hack/repro.",
					Kind: store.MemoryFact, Skill: "fix-bug", Evidence: ev("M11"), Origins: []store.MemoryOrigin{ownOrigin(f.skilled)}},
				store.CurationOp{Op: store.OpMerge, IDs: ids(f.proc.ID, f.legacy.ID), Content: "Releases are tagged from main; CI runs on self-hosted runners.",
					Kind: store.MemoryFact, Evidence: ev("M3"), Origins: []store.MemoryOrigin{ownOrigin(f.proc), ownOrigin(f.legacy)}})},

		// 6. Lessons stay lessons.
		{name: "a merge of lessons of two skills",
			ops:     []store.CurationOp{merge("x", ids("M6", "M8"), "M6")},
			dropped: []string{"operation 1 (merge): it merges lessons of more than one skill"}},
		{name: "a merge of a lesson and a fact",
			ops: []store.CurationOp{merge("x", ids("M1", "L1"), "L1"), merge("x", ids("M6", "M2"), "M6")},
			dropped: []string{"operation 1 (merge): it merges lessons with memories that are not lessons",
				"operation 2 (merge): it merges lessons with memories that are not lessons"}},
		{name: "a merge of a lesson and a review's row without a kind",
			// Its kind decides, not its source: a row an older replica saved
			// from a review without a kind is not a lesson.
			ops:     []store.CurationOp{merge("Name the failing test and link the issue.", ids("M6", "M12"), "M6", "M12")},
			dropped: []string{"operation 1 (merge): it merges lessons with memories that are not lessons"}},
		{name: "a rewrite of a lesson with kind fact",
			ops: []store.CurationOp{with(rewrite("M7", " Keep a fix to the lines the bug needs, and say why. ", "M7"),
				func(o *store.CurationOp) { o.Kind, o.Skill, o.Topic = "fact", "write-tests", "fixes" })},
			kept: numbered(store.CurationOp{Op: store.OpRewrite, IDs: ids(f.lessonA2.ID), Content: "Keep a fix to the lines the bug needs, and say why.",
				Topic: "fixes", Kind: store.MemoryLesson, Skill: "fix-bug", Evidence: ev("M7"), Origins: []store.MemoryOrigin{ownOrigin(f.lessonA2)}})},
		{name: "a merge of two lessons of one skill",
			ops: []store.CurationOp{with(merge("Name the failing test, and keep a fix small.", ids("L1", "M7"), "L1", "M7"),
				func(o *store.CurationOp) { o.Kind = "source" })},
			kept: numbered(store.CurationOp{Op: store.OpMerge, IDs: ids(f.lessonA1.ID, f.lessonA2.ID),
				Content: "Name the failing test, and keep a fix small.", Kind: store.MemoryLesson, Skill: "fix-bug", Evidence: ev("L1", "M7"),
				Origins: []store.MemoryOrigin{ownOrigin(f.lessonA1), ownOrigin(f.lessonA2)}})},
		{name: "a merge with a lesson the curator wrote",
			ops: []store.CurationOp{merge("Keep a fix small and lint it before pushing.", ids("M7", "M9"), "M7", "M9")},
			kept: numbered(store.CurationOp{Op: store.OpMerge, IDs: ids(f.lessonA2.ID, f.curated.ID),
				Content: "Keep a fix small and lint it before pushing.", Kind: store.MemoryLesson, Skill: "fix-bug", Evidence: ev("M7", "M9"),
				// lessonA2's comment once, at the earlier time the curated
				// lesson recorded; the curated row itself is no review.
				Origins: []store.MemoryOrigin{
					{Source: f.lessonA2.Source, URL: f.lessonA2.URL, At: f.at(5)},
					f.curated.Origins[0],
				}})},

		// 7. Notes.
		{name: "a note for a server that does not exist",
			ops:     []store.CurationOp{note("jira", "Issues are in Jira.", "N1"), note(" ", "Issues are in Jira.", "N1")},
			dropped: []string{"operation 1 (note): it names no MCP server of this scope", "operation 2 (note): it names no MCP server of this scope"}},
		{name: "two notes for one server",
			ops: []store.CurationOp{with(note(" linear ", " Issues of the API team are in the API project; bugs carry the bug label. ", "N1", "S1"),
				func(o *store.CurationOp) { o.Kind, o.Skill, o.Topic = "fact", "fix-bug", "linear" }),
				note("linear", "Issues are in Linear.", "N1"),
				note("docs", "The docs server holds the runbooks.", "M1")},
			kept: numbered(
				store.CurationOp{Op: store.OpNote, Server: "linear", Content: "Issues of the API team are in the API project; bugs carry the bug label.",
					Topic: "linear", Kind: store.MemorySource, Evidence: ev("N1", "S1")},
				store.CurationOp{Op: store.OpNote, Server: "docs", Content: "The docs server holds the runbooks.", Kind: store.MemorySource,
					Evidence: ev("M1")}),
			dropped: []string{"operation 2 (note): operation 1 already changes the note on linear"}},
		{name: "a note and the retire of that server's note",
			ops:     []store.CurationOp{retire("N1", "outdated", "N1"), note("linear", "Issues are in Linear.", "N1")},
			kept:    numbered(store.CurationOp{Op: store.OpRetire, IDs: ids(f.note.ID), Reason: "outdated", Evidence: ev("N1")}),
			dropped: []string{"operation 2 (note): operation 1 already changes the note on linear"}},

		// 8. Decisions on flags.
		{name: "a dismiss of a flag that is not shown",
			ops: []store.CurationOp{dismiss("F9", "covered", "F1"), dismiss("", "covered", "F1"), forPeople(f.flag1.ID, "x", "F1"),
				dismiss("M1", "covered", "F1"), forPeople("L1", "x", "F1")},
			dropped: []string{"operation 1 (dismiss): F9 is not a flag the pass was shown", "operation 2 (dismiss): it names no flag",
				"operation 3 (for_people): " + f.flag1.ID + " is not a flag the pass was shown",
				"operation 4 (dismiss): M1 is not a flag the pass was shown", "operation 5 (for_people): L1 is not a flag the pass was shown"}},
		{name: "two decisions for one flag",
			ops: []store.CurationOp{dismiss(" f1 ", " M1 already says it. ", "F1"), forPeople("F1", "Add a section on deploys.", "F1"),
				forPeople("F2", " Add a deploy section to AGENTS.md. ", "F2")},
			kept: numbered(store.CurationOp{Op: store.OpDismiss, Flag: f.flag1.ID, Reason: "M1 already says it.", Evidence: ev("F1")},
				store.CurationOp{Op: store.OpForPeople, Flag: f.flag2.ID, Content: "Add a deploy section to AGENTS.md.", Evidence: ev("F2")}),
			dropped: []string{"operation 2 (for_people): operation 1 already decides F1"}},
		{name: "a dismiss's reason and a for_people text",
			ops: []store.CurationOp{dismiss("F1", "", "F1"), dismiss("F1", long(301), "F1"), forPeople("F2", " ", "F2"),
				forPeople("F2", long(2001), "F2")},
			dropped: []string{"operation 1 (dismiss): a dismiss needs a reason", "operation 2 (dismiss): its reason is longer than 300 characters",
				"operation 3 (for_people): its text is empty", "operation 4 (for_people): its text is 2001 bytes, more than 2000"}},

		// 9. An add's link.
		{name: "a url that no cited source held",
			ops: []store.CurationOp{with(add("Deploys are described on the team wiki.", "M1"), func(o *store.CurationOp) { o.URL = deployLink }),
				with(add("The build is described in the docs.", "S2"), func(o *store.CurationOp) { o.URL = deployLink }),
				with(add("Deploy steps are on the wiki page.", "M1", "S1"), func(o *store.CurationOp) { o.URL = " " + deployLink + " " })},
			kept: numbered(fact("Deploys are described on the team wiki.", "M1"), fact("The build is described in the docs.", "S2"),
				// As the source gave it, mention and all: what writes the link
				// into a chat message or a pull request defuses it there.
				with(fact("Deploy steps are on the wiki page.", "M1", "S1"), func(o *store.CurationOp) { o.URL = deployLink })),
			dropped: []string{"operation 1 (add): kept without its url, which no source it cites gave",
				"operation 2 (add): kept without its url, which no source it cites gave"}},
		{name: "a url with an invisible character, white space or over 2,048 bytes",
			ops: []store.CurationOp{with(add("Deploys are on the wiki.", "S1"), func(o *store.CurationOp) { o.URL = zeroWidthLink }),
				with(add("Deploy steps are on the wiki.", "S1"), func(o *store.CurationOp) { o.URL = overrideLink }),
				with(add("The deploy page is on the wiki.", "S1"), func(o *store.CurationOp) { o.URL = spacedLink }),
				with(add("The wiki has a long deploy page.", "S1"), func(o *store.CurationOp) { o.URL = tooLongLink }),
				with(add("The wiki has the longest deploy page.", "S1"), func(o *store.CurationOp) { o.URL = longestLink })},
			kept: numbered(fact("Deploys are on the wiki.", "S1"), fact("Deploy steps are on the wiki.", "S1"),
				fact("The deploy page is on the wiki.", "S1"), fact("The wiki has a long deploy page.", "S1"),
				with(fact("The wiki has the longest deploy page.", "S1"), func(o *store.CurationOp) { o.URL = longestLink })),
			dropped: []string{"operation 1 (add): kept without its url, which holds white space or a control or format character",
				"operation 2 (add): kept without its url, which holds white space or a control or format character",
				"operation 3 (add): kept without its url, which holds white space or a control or format character",
				"operation 4 (add): kept without its url, which is longer than 2048 bytes"}},
		{name: "javascript: as a url",
			ops: []store.CurationOp{with(add("Deploys are on the wiki.", "S1"), func(o *store.CurationOp) { o.URL = "javascript:alert(1)" }),
				with(add("The merge carries no link.", "M1", "M2"), func(o *store.CurationOp) { o.URL = "ftp://wiki.acme.test/deploy" })},
			kept: numbered(fact("Deploys are on the wiki.", "S1"), fact("The merge carries no link.", "M1", "M2")),
			dropped: []string{"operation 1 (add): kept without its url, which is not an http or https link",
				"operation 2 (add): kept without its url, which is not an http or https link"}},
		{name: "fields an operation does not take are left out",
			ops: []store.CurationOp{{Op: store.OpRetire, IDs: ids("M4"), Reason: "stale", Content: "x", Topic: "t", Kind: "fact",
				Skill: "fix-bug", Server: "linear", URL: deployLink, Path: "a.md", Flag: "F1", Evidence: ev("M4"), Decision: store.OpApplied,
				New: ids("mem_x"), Origins: []store.MemoryOrigin{{Source: "x"}}}},
			kept: numbered(store.CurationOp{Op: store.OpRetire, IDs: ids(f.legacy.ID), Reason: "stale", Evidence: ev("M4")})},

		// 10. Declined before.
		{name: "an operation a person declined",
			ops: []store.CurationOp{
				merge("deploys run OPS/deploy.sh   with the staging key", ids("M2", "M1"), "M1"),
				dismiss("F2", "Already in AGENTS.md.", "F2"),
				add("A person rejected this proposal", "M3"),
				add("The staging database is reset every Sunday.", "M2"),
				add("A person approved this one.", "M2"),
				add("Nobody decided this one.", "M2"),
				add("This pass failed.", "M2"),
				add("The organization's pass proposed this.", "M2"),
			},
			kept: numbered(fact("The staging database is reset every Sunday.", "M2"), fact("A person approved this one.", "M2"),
				fact("Nobody decided this one.", "M2"), fact("This pass failed.", "M2"), fact("The organization's pass proposed this.", "M2")),
			dropped: []string{"operation 1 (merge): a person turned the same operation down in proposal " + f.d1.ID,
				"operation 2 (dismiss): a person turned the same operation down in proposal " + f.d1.ID,
				"operation 3 (add): a person turned the same operation down in proposal " + f.d3.ID}},
		// After 10: an operation the hand-in has kept already.
		{name: "an operation repeated in one hand-in",
			ops: []store.CurationOp{add("Deploys go through ops/deploy.sh."), add("Deploys go through ops/deploy.sh.", "M1"),
				add("  deploys go through OPS/deploy.sh", "M2"), add("Releases go through ops/deploy.sh.", "M3")},
			kept: numbered(fact("Deploys go through ops/deploy.sh.", "M1"), fact("Releases go through ops/deploy.sh.", "M3")),
			// The position is the hand-in's, as in every line.
			dropped: []string{"operation 1 (add): it cites no evidence the pass was shown",
				"operation 3 (add): it repeats operation 2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := f.in
			in.Git = c.git
			in.Scope = cmp.Or(c.scope, in.Scope)
			kept, dropped, err := f.e.checkCuration(context.Background(), in, c.ops)
			require.NoError(t, err)
			assert.Equal(t, c.kept, kept)
			assert.Equal(t, c.dropped, dropped)
		})
	}
}

// What the checks read of the store is read now, and a store that fails is
// an error, not a dropped operation.
func TestCheckCurationStoreFailure(t *testing.T) {
	f := newOpsFixture(t)
	e := &Engine{Store: memoryReadFails{f.e.Store}, Config: f.e.Config, Log: slog.New(slog.DiscardHandler)}
	_, _, err := e.checkCuration(context.Background(), f.in, []store.CurationOp{{Op: store.OpRetire, IDs: []string{"M1"}, Reason: "x",
		Evidence: []string{"M1"}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection reset")

	e = &Engine{Store: curationListFails{f.e.Store}, Config: f.e.Config, Log: slog.New(slog.DiscardHandler)}
	_, _, err = e.checkCuration(context.Background(), f.in, []store.CurationOp{{Op: store.OpRetire, IDs: []string{"M1"}, Reason: "x",
		Evidence: []string{"M1"}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection reset")
}

type memoryReadFails struct{ store.Store }

func (memoryReadFails) GetMemory(context.Context, string) (*store.Memory, error) {
	return nil, errors.New("connection reset")
}

type curationListFails struct{ store.Store }

func (curationListFails) ListCurations(context.Context, store.CurationFilter) ([]store.Curation, error) {
	return nil, errors.New("connection reset")
}

// The proposals people decided are the five newest rejected, applied or
// partly applied ones of the scope, and what they turned down is every
// operation of a rejected one and the declined ones of the others.
func TestDecidedCurations(t *testing.T) {
	f := newOpsFixture(t)
	decided, err := f.e.decidedCurations(context.Background(), f.in.Scope)
	require.NoError(t, err)
	require.Len(t, decided, 5)
	assert.Equal(t, f.d1.ID, decided[0].ID)
	assert.Equal(t, f.d3.ID, decided[2].ID)
	for _, c := range decided {
		assert.Contains(t, []string{store.CurationRejected, store.CurationApplied, store.CurationPartlyApplied}, c.Status)
	}
	var turned []string
	for _, c := range decided {
		for _, op := range turnedDown(c) {
			turned = append(turned, op.Op+" "+op.Content)
		}
	}
	assert.Equal(t, []string{"dismiss ", "merge Deploys run ops/deploy.sh with the staging key.", "add A person rejected this proposal.",
		"add Declined long ago."}, turned)
}

// A proposal rejected because its pull request closed unmerged turned down
// only the operations that waited for it and those the approver declined:
// not the ones applied at approval, nor one declined because what it named
// had changed. What later passes see of an operation is the curator's own
// text and topic, never an approver's edit.
func TestTurnedDownIsWhatWasTurnedDown(t *testing.T) {
	closed := store.Curation{Status: store.CurationRejected, Reason: knowledgeClosed, Operations: []store.CurationOp{
		{ID: "op1", Op: store.OpDismiss, Flag: "flag_1", Reason: "Answered.", Decision: store.OpApplied},
		{ID: "op2", Op: store.OpFile, Path: ".factory/memory/tests.md", Content: "Ana's words.", Original: "The curator's words.",
			EditedBy: "ana@acme.test", Decision: store.OpDeclined},
		{ID: "op3", Op: store.OpRetire, IDs: []string{"mem_1"}, Reason: "Stale.", Decision: store.OpDeclined,
			Note: "mem_1 changed since the proposal was written"},
		{ID: "op4", Op: store.OpAdd, Topic: "Ana's topic", OriginalTopic: "deploys", Content: "Deploys need the key.",
			EditedBy: "ana@acme.test", Decision: store.OpDeclined},
	}}
	var got []string
	for _, op := range turnedDown(closed) {
		got = append(got, op.ID+" "+op.Topic+" "+op.Content)
	}
	assert.Equal(t, []string{"op2  The curator's words.", "op4 deploys Deploys need the key."}, got)

	rejected := store.Curation{Status: store.CurationRejected, Operations: []store.CurationOp{
		{ID: "op1", Op: store.OpAdd, Topic: "tests", Content: "The tests run with sh test.sh."},
	}}
	require.Len(t, turnedDown(rejected), 1, "a person's rejection turns down every operation")

	ws := &workingSet{}
	text := curatePromptText(&store.Curation{Scope: store.ScopeOrg}, ws, turnedDown(closed), "", curateCut{})
	assert.Contains(t, text, "The curator's words.")
	assert.NotContains(t, text, "Ana's")
	assert.NotContains(t, text, "Answered.")
	assert.NotContains(t, text, "Stale.")
}

// The proposal's page tells a pull request closed without merging from a
// proposal kōjō ended by its reason, which it compares with these words
// (CLOSED_UNMERGED in the dashboard's components/knowledge.js): with other
// words there, every closed pull request would read "Ended by kōjō".
func TestTheDashboardKnowsTheClosedReason(t *testing.T) {
	js, err := os.ReadFile(filepath.Join("..", "dashboard", "web", "js", "components", "knowledge.js"))
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^const CLOSED_UNMERGED = '([^'\\]*)';$`).FindSubmatch(js)
	require.NotNil(t, m, "CLOSED_UNMERGED is one plain string")
	assert.Equal(t, knowledgeClosed, string(m[1]))
}
