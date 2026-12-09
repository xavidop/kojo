package dashboard

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// The pure parts of the knowledge pages (components/knowledge.js), run
// under Node as the other forms' are (runJS in settingsforms_test.go).

// A curator's proposal is shown in four sections, in a fixed order, each
// holding its operations in the proposal's order: memory changes, files,
// flags dismissed, and what is for people.
func TestKnowledgeUIGroupsOperationsIntoFourSections(t *testing.T) {
	type section struct {
		ID         string   `json:"id"`
		Title      string   `json:"title"`
		Operations []string `json:"operations"`
	}
	var got [][]section
	runJS(t, "components/knowledge.js's groupOperations", `const { groupOperations } = await import('./components/knowledge.js');
const ops = ['for_people', 'remove_file', 'note', 'dismiss', 'merge', 'file', 'retire', 'add', 'rewrite', 'dismiss']
  .map((op, i) => ({ id: 'O' + (i + 1), op }));
const ids = (sections) => sections.map((s) => ({ id: s.id, title: s.title, operations: s.operations.map((o) => o.id) }));
console.log(JSON.stringify([ids(groupOperations({ operations: ops })), ids(groupOperations({}))]));`, &got)
	require.Len(t, got, 2)
	assert.Equal(t, []section{
		{ID: "memory", Title: "Memory changes", Operations: []string{"O3", "O5", "O7", "O8", "O9"}},
		{ID: "files", Title: "Files", Operations: []string{"O2", "O6"}},
		{ID: "dismissed", Title: "Flags dismissed", Operations: []string{"O4", "O10"}},
		{ID: "people", Title: "For people", Operations: []string{"O1"}},
	}, got[0])
	for _, s := range got[1] {
		assert.Empty(t, s.Operations, "a proposal with no operations has empty sections: %s", s.ID)
	}
	assert.Len(t, got[1], 4)
}

// What "Approve selected" and "Approve all" send: all when every
// operation is ticked and none was edited, else the ticked IDs in the
// proposal's order and only the edits that change a ticked operation's
// text. A file, a removal, and in git mode any text but a for_people
// item's, are never edited here: the approve call refuses those edits.
func TestKnowledgeUISelectionIsTheApproveBody(t *testing.T) {
	var got []any
	runJS(t, "components/knowledge.js's selection", `const { selection } = await import('./components/knowledge.js');
const p = { git: false, operations: [
  { id: 'O1', op: 'merge', content: 'Releases are cut on Tuesdays.', topic: 'release' },
  { id: 'O2', op: 'retire', ids: ['mem_1'] },
  { id: 'O3', op: 'for_people', flag: 'flag_1', content: 'Change the runbook.' },
  { id: 'O4', op: 'add', content: 'Hotfixes branch from the release tag.', topic: 'release' },
] };
const git = { git: true, operations: [
  { id: 'O1', op: 'file', path: 'testing.md', content: '# Testing\n' },
  { id: 'O2', op: 'remove_file', path: 'deploys.md' },
  { id: 'O3', op: 'for_people', flag: 'flag_2', content: 'Fix the README.' },
  { id: 'O4', op: 'note', server: 'linear', content: 'Search the project.' },
] };
const all = ['O1', 'O2', 'O3', 'O4'];
console.log(JSON.stringify([
  selection(p, new Set(all), {}),
  selection(p, all, { O1: { content: '  Releases are cut on Tuesdays.  ', topic: 'release' } }),
  selection(p, ['O3', 'O1'], {}),
  selection(p, new Set(all), { O1: { content: 'Releases are cut every Tuesday.', topic: 'release' } }),
  selection(p, ['O1', 'O3'], { O1: { topic: 'releases' }, O3: { content: 'Change the runbook: page with /page.', topic: 'x' }, O4: { content: 'Not ticked.' } }),
  selection(p, ['O2'], { O2: { content: 'A retire has no text.' } }),
  selection(p, [], {}),
  selection(git, new Set(all), { O1: { content: '# Changed\n' }, O2: { content: 'x' }, O4: { content: 'Search the label.' } }),
  selection(git, ['O1', 'O3'], { O1: { content: '# Changed\n' }, O3: { content: 'Fix the README: run make docs.' } }),
]));`, &got)
	require.Len(t, got, 9)
	assert.Equal(t, map[string]any{"all": true}, got[0], "every operation ticked, none edited")
	assert.Equal(t, map[string]any{"all": true}, got[1], "an edit that changes nothing but white space is no edit")
	assert.Equal(t, map[string]any{"operations": []any{"O1", "O3"}}, got[2], "the proposal's order, not the ticks'")
	assert.Equal(t, map[string]any{"operations": []any{"O1", "O2", "O3", "O4"},
		"edits": map[string]any{"O1": map[string]any{"content": "Releases are cut every Tuesday."}}}, got[3],
		"every operation ticked with an edit names them all: an approve body has all or operations, never both")
	assert.Equal(t, map[string]any{"operations": []any{"O1", "O3"}, "edits": map[string]any{
		"O1": map[string]any{"topic": "releases"},
		"O3": map[string]any{"content": "Change the runbook: page with /page."},
	}}, got[4], "only changed fields; a for_people item has no topic; an operation not ticked is not edited")
	assert.Equal(t, map[string]any{"operations": []any{"O2"}}, got[5], "a retire has no text to edit")
	assert.Nil(t, got[6], "nothing ticked is nothing to approve")
	assert.Equal(t, map[string]any{"all": true}, got[7], "a file, a removal and a note in git mode are never edited here")
	assert.Equal(t, map[string]any{"operations": []any{"O1", "O3"},
		"edits": map[string]any{"O3": map[string]any{"content": "Fix the README: run make docs."}}}, got[8],
		"in git mode a for_people item's text is the only one edited")
}

// A file's diff against the files the proposal was written for: an added,
// a removed and a changed line, unchanged lines beyond the context folded,
// and a new or a removed file.
func TestKnowledgeUILineDiff(t *testing.T) {
	type row struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type diff struct {
		Rows    []row `json:"rows"`
		Added   int   `json:"added"`
		Removed int   `json:"removed"`
	}
	var got []diff
	runJS(t, "components/knowledge.js's lineDiff", `const { lineDiff } = await import('./components/knowledge.js');
const strip = (d) => ({ added: d.added, removed: d.removed, rows: d.rows.map((r) => ({ type: r.type, text: r.text })) });
const long = Array.from({ length: 12 }, (_, i) => 'line ' + (i + 1)).join('\n') + '\n';
console.log(JSON.stringify([
  strip(lineDiff('a\nb\n', 'a\nb\nc\n')),
  strip(lineDiff('a\nb\nc\n', 'a\nc\n')),
  strip(lineDiff('a\nb\nc\n', 'a\nB\nc\n')),
  strip(lineDiff(long, long.replace('line 6\n', 'line six\n'), 1)),
  strip(lineDiff(undefined, 'new\n')),
  strip(lineDiff('gone\n', '')),
  strip(lineDiff('same\n', 'same\n')),
]));`, &got)
	require.Len(t, got, 7)
	assert.Equal(t, diff{Added: 1, Rows: []row{{"eq", "a"}, {"eq", "b"}, {"add", "c"}}}, got[0], "an added line")
	assert.Equal(t, diff{Removed: 1, Rows: []row{{"eq", "a"}, {"del", "b"}, {"eq", "c"}}}, got[1], "a removed line")
	assert.Equal(t, diff{Added: 1, Removed: 1, Rows: []row{{"eq", "a"}, {"del", "b"}, {"add", "B"}, {"eq", "c"}}}, got[2], "a changed line")
	assert.Equal(t, diff{Added: 1, Removed: 1, Rows: []row{
		{"skip", "4 unchanged lines"}, {"eq", "line 5"}, {"del", "line 6"}, {"add", "line six"}, {"eq", "line 7"}, {"skip", "5 unchanged lines"},
	}}, got[3], "unchanged lines beyond the context are folded")
	assert.Equal(t, diff{Added: 1, Rows: []row{{"add", "new"}}}, got[4], "a new file")
	assert.Equal(t, diff{Removed: 1, Rows: []row{{"del", "gone"}}}, got[5], "a removed file")
	assert.Equal(t, 0, got[6].Added+got[6].Removed, "no change")
}

// Every kind of evidence a proposal can cite, a skill proposal's and a
// curator's, has words of its own on the proposal pages.
func TestKnowledgeUIEvidenceLabelKnowsEveryKind(t *testing.T) {
	var got struct {
		Labels  map[string]string `json:"labels"`
		Unknown string            `json:"unknown"`
		Proto   string            `json:"proto"`
	}
	runJS(t, "components/knowledge.js's evidenceLabel", `const { evidenceLabel, EVIDENCE_LABELS } = await import('./components/knowledge.js');
const labels = {};
for (const k of Object.keys(EVIDENCE_LABELS)) labels[k] = evidenceLabel(k);
console.log(JSON.stringify({ labels, unknown: evidenceLabel('new_kind'), proto: String(evidenceLabel('constructor')) }));`, &got)
	kinds := []string{store.EvidenceCritic, store.EvidenceLesson, store.EvidencePullRequest, store.EvidenceFlag, store.EvidenceMessage,
		store.EvidencePlanRevision, store.EvidenceFollowUp, store.EvidenceTrace, store.EvidenceMemory, store.EvidenceNote, store.EvidenceSource}
	for _, k := range kinds {
		assert.NotEmpty(t, got.Labels[k], "evidence of kind %s has no words of its own", k)
	}
	assert.Len(t, got.Labels, len(kinds), "a label for a kind the store does not have")
	assert.Equal(t, "new kind", got.Unknown, "a kind the page does not know is shown by its name")
	assert.Equal(t, "constructor", got.Proto, "a kind is looked up as a key of its own, not through the object's prototype")
}

// The Flags tab's filters as the flags listing's query: empty filters are
// left out, a status other than the four is no filter (the tab's "any
// status"), and the listing asks for up to 200.
func TestKnowledgeUIFlagQuery(t *testing.T) {
	var got []map[string]any
	runJS(t, "components/knowledge.js's flagQuery", `const { flagQuery } = await import('./components/knowledge.js');
console.log(JSON.stringify([
  flagQuery({}),
  flagQuery({ repo: 'github/acme/api', skill: ' fix-bug ', status: 'open' }),
  flagQuery({ repo: '', skill: '', status: 'all', about: 'memory' }),
  flagQuery({ status: 'dismissed' }),
]));`, &got)
	require.Len(t, got, 4)
	assert.Equal(t, map[string]any{"limit": 200.0}, got[0])
	assert.Equal(t, map[string]any{"repo": "github/acme/api", "skill": "fix-bug", "status": "open", "limit": 200.0}, got[1])
	assert.Equal(t, map[string]any{"about": "memory", "limit": 200.0}, got[2])
	assert.Equal(t, map[string]any{"status": "dismissed", "limit": 200.0}, got[3])
}

// Where the pages link: S<n> is the n-th call of a source's tool among the
// session's steps, whatever order the steps came in; a retired memory was
// folded into a file or replaced by a memory; a flag's proposal is a
// curator's or a skill's by its ID; and a memory's source is put in words,
// with a page of the dashboard or a review's address.
func TestKnowledgeUIReferencesAndOrigins(t *testing.T) {
	var got map[string]any
	runJS(t, "components/knowledge.js's sourceStep, replacedBy, proposalPath and origin", `const k = await import('./components/knowledge.js');
const steps = [
  { id: 'st3', seq: 3, kind: 'tool', name: 'linear__list_issues' },
  { id: 'st1', seq: 1, kind: 'tool', name: 'memory_search' },
  { id: 'st2', seq: 2, kind: 'tool', name: 'linear__get_issue' },
  { id: 'st4', seq: 4, kind: 'exec', name: 'lint__all' },
];
console.log(JSON.stringify({
  s1: k.sourceStep(steps, 'S1')?.id ?? null,
  s2: k.sourceStep(steps, 'S2')?.id ?? null,
  s3: k.sourceStep(steps, 'S3'),
  s0: k.sourceStep(steps, 'S0'),
  notS: k.sourceStep(steps, 'M1'),
  file: k.replacedBy({ superseded_by: 'git:testing.md' }),
  memory: k.replacedBy({ superseded_by: 'mem_2' }),
  none: k.replacedBy({}),
  cur: k.proposalPath('cur_1'),
  prp: k.proposalPath('prp_1'),
  session: k.origin({ source: 'session:ses_1' }),
  user: k.origin({ source: 'user:bo@acme.test' }),
  curator: k.origin({ source: 'curator:cur_1' }),
  review: k.origin({ source: 'review:12:ana:x', url: 'https://github.test/acme/api/pull/12' }),
  nothing: k.origin({}),
}));`, &got)
	assert.Equal(t, "st2", got["s1"])
	assert.Equal(t, "st3", got["s2"])
	assert.Nil(t, got["s3"], "an exec step is no source's call")
	assert.Nil(t, got["s0"])
	assert.Nil(t, got["notS"])
	assert.Equal(t, map[string]any{"file": ".factory/memory/testing.md"}, got["file"])
	assert.Equal(t, map[string]any{"memory": "mem_2"}, got["memory"])
	assert.Nil(t, got["none"])
	assert.Equal(t, "/memory/proposals/cur_1", got["cur"])
	assert.Equal(t, "/skills/proposals/prp_1", got["prp"])
	assert.Equal(t, map[string]any{"text": "a session", "href": "/sessions/ses_1"}, got["session"])
	assert.Equal(t, map[string]any{"text": "added by bo@acme.test"}, got["user"])
	assert.Equal(t, map[string]any{"text": "a curator’s proposal", "href": "/memory/proposals/cur_1"}, got["curator"])
	assert.Equal(t, map[string]any{"text": "a review of #12 by ana:x", "url": "https://github.test/acme/api/pull/12"}, got["review"])
	assert.Equal(t, map[string]any{"text": ""}, got["nothing"])
}

// What Settings › Knowledge saves: only the keys that are set (an unset
// key is the default, or the organisation's for a repository), flags only
// for the organisation and git only for a repository; and what it will
// not save: a source with no server, and one whose about is over 500
// characters.
func TestKnowledgeUISettingsFormSavesWhatIsSet(t *testing.T) {
	var got struct {
		Values   []map[string]any `json:"values"`
		Problems []string         `json:"problems"`
	}
	runJS(t, "settings/knowledge.js's cleanKnowledge and problems", `const { cleanKnowledge, problems } = await import('./settings/knowledge.js');
const empty = { flags: undefined, enabled: undefined, every: '', cooldown: '', expire: '', notify: '', sources: [], git: undefined };
const full = { flags: false, enabled: true, every: '168h0m0s', cooldown: '12h', expire: '', notify: ' slack:C0ENG ',
  sources: [{ server: 'linear', about: '  Issues and their discussions.  ', tools: ['get_issue'] }, { server: 'wiki', about: '', tools: [] }], git: 'pull_request' };
console.log(JSON.stringify({
  values: [cleanKnowledge(empty, { inRepo: false }), cleanKnowledge(full, { inRepo: false }), cleanKnowledge(full, { inRepo: true }),
    cleanKnowledge({ ...empty, enabled: false }, { inRepo: true })],
  problems: [
    problems(full),
    problems({ ...empty, sources: [{ server: 'linear', about: 'x' }, { server: '', about: '' }] }),
    problems({ ...empty, sources: [{ server: 'linear', about: 'é'.repeat(500) }] }),
    problems({ ...empty, sources: [{ server: 'linear', about: 'é'.repeat(501) }] }),
    problems({ ...empty, sources: [{ server: 'linear' }, { server: 'linear' }] }),
  ],
}));`, &got)
	require.Len(t, got.Values, 4)
	assert.Equal(t, map[string]any{}, got.Values[0], "nothing set is nothing saved")
	assert.Equal(t, map[string]any{"flags": false, "curate": map[string]any{
		"enabled": true, "every": "168h0m0s", "cooldown": "12h", "notify": "slack:C0ENG",
		"sources": []any{map[string]any{"server": "linear", "about": "Issues and their discussions.", "tools": []any{"get_issue"}}, map[string]any{"server": "wiki"}},
	}}, got.Values[1], "the organisation has no git key")
	assert.Equal(t, map[string]any{"git": "pull_request", "curate": map[string]any{
		"enabled": true, "every": "168h0m0s", "cooldown": "12h", "notify": "slack:C0ENG",
		"sources": []any{map[string]any{"server": "linear", "about": "Issues and their discussions.", "tools": []any{"get_issue"}}, map[string]any{"server": "wiki"}},
	}}, got.Values[2], "a repository has no flags key")
	assert.Equal(t, map[string]any{"curate": map[string]any{"enabled": false}}, got.Values[3], "a repository's off is saved: it turns off what the organisation turned on")
	require.Len(t, got.Problems, 5)
	assert.Empty(t, got.Problems[0])
	assert.Equal(t, "Source 2 names no server: choose one, or remove the row.", got.Problems[1])
	assert.Empty(t, got.Problems[2], "500 characters, counted as characters and not bytes")
	assert.Equal(t, "The source linear says what to look for in 501 characters: at most 500.", got.Problems[3])
	assert.Equal(t, "linear is a source twice: keep one row for it.", got.Problems[4])
}
