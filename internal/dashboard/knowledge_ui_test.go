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

// The Memory page sends the API only what it offers itself: a kind of the
// team view's select (never source, which the API refuses with q, nor an
// unknown one), an enabled repository, a skill's name, a flag status of
// the select, retired as the checkbox writes it. Anything else of the
// address is dropped, and the page shows its default for it.
func TestKnowledgeUIMemoryFiltersKeepOnlyWhatThePageOffers(t *testing.T) {
	type filters struct {
		Tab     string `json:"tab"`
		View    string `json:"view"`
		Repo    string `json:"repo"`
		Skill   string `json:"skill"`
		Kind    string `json:"kind"`
		Retired bool   `json:"retired"`
		Q       string `json:"q"`
		Status  string `json:"status"`
	}
	var got []filters
	runJS(t, "components/knowledge.js's memoryFilters", `const { memoryFilters } = await import('./components/knowledge.js');
const repos = ['github/acme/api', 'github/acme/web'];
const f = (qs, r = repos) => memoryFilters(new URLSearchParams(qs), r);
console.log(JSON.stringify([
  f(''),
  f('kind=source&q=deploys'),
  f('kind=bogus'),
  f('kind=procedure&repo=github/acme/api&skill=fix-bug&q=%20tests%20'),
  f('view=mine&kind=fact&retired=1&q=mine'),
  f('view=lessons&kind=fact'),
  f('retired=1&q=deploys'),
  f('retired=true'),
  f('tab=flags&status=bogus&repo=github/evil/x&skill=Fix%20Bug&about=memory&limit=9999'),
  f('tab=flags&status=all'),
  f('tab=flags&status=dismissed&repo=github/acme/web'),
  f('tab=sources&repo=github/acme/api', null),
  f('tab=bogus&view=bogus'),
]));`, &got)
	def := filters{Tab: "memories", View: "team", Status: "open"}
	with := func(change func(*filters)) filters {
		f := def
		change(&f)
		return f
	}
	require.Len(t, got, 13)
	assert.Equal(t, def, got[0])
	assert.Equal(t, with(func(f *filters) { f.Q = "deploys" }), got[1], "kind=source is never sent, so q is never sent with it")
	assert.Equal(t, def, got[2], "an unknown kind is dropped")
	assert.Equal(t, with(func(f *filters) { f.Kind, f.Repo, f.Skill, f.Q = "procedure", "github/acme/api", "fix-bug", "tests" }), got[3])
	assert.Equal(t, with(func(f *filters) { f.View, f.Q = "mine", "mine" }), got[4], "a person's own memories have no kind select and no retired ones")
	assert.Equal(t, with(func(f *filters) { f.View = "lessons" }), got[5], "the lessons view has no kind select")
	assert.Equal(t, with(func(f *filters) { f.Retired = true }), got[6], "retired memories are listed, not searched")
	assert.Equal(t, def, got[7], "the checkbox writes retired=1")
	assert.Equal(t, with(func(f *filters) { f.Tab = "flags" }), got[8], "an unknown status, repository and skill name are dropped, and about and limit are not read")
	assert.Equal(t, with(func(f *filters) { f.Tab, f.Status = "flags", "all" }), got[9])
	assert.Equal(t, with(func(f *filters) { f.Tab, f.Status, f.Repo = "flags", "dismissed", "github/acme/web" }), got[10])
	assert.Equal(t, with(func(f *filters) { f.Tab = "sources" }), got[11], "a repository is dropped when the enabled ones could not be read")
	assert.Equal(t, def, got[12])
}

// The banner of a decided proposal names who did what and when from the
// answer's own fields: an approval in git mode is decided_by at
// updated_at; a pull request that merged or closed is closed_at, with the
// approver beside it and no time of approval (which the answer no longer
// has); a git-mode approval that chose no file was applied at once and is
// worded as one, pull request record or not; a close leaves undone what
// waited for the merge and says what the approval applied; a person's
// rejection is decided_by at closed_at with the reason; an expiry names
// nobody.
func TestKnowledgeUIOutcomeWordsNameWhoDidWhatAndWhen(t *testing.T) {
	type banner struct {
		Kind  string `json:"kind"`
		Title string `json:"title"`
		Text  string `json:"text"`
	}
	var got map[string]banner
	runJS(t, "components/knowledge.js's outcomeWords", `const { outcomeWords } = await import('./components/knowledge.js');
const words = (p) => {
  const o = outcomeWords(p);
  if (!o) return null;
  const text = o.parts.map((x) => (typeof x === 'string' ? x : x.time ? '<' + x.time + '>' : x.pr ? '<pr>' : x.quote ? '<q:' + x.quote + '>' : '<?>')).join('');
  return { kind: o.kind, title: o.title, text };
};
const pr = { number: 12, url: 'https://github.test/acme/api/pull/12' };
console.log(JSON.stringify({
  waiting: words({ status: 'approved', git: true, decided_by: 'ana@acme.test', updated_at: 'T1', pull_request: pr,
    operations: [{ id: 'O1', op: 'file', decision: 'approved' }] }),
  nobody: words({ status: 'approved', git: true, updated_at: 'T1', pull_request: pr }),
  store: words({ status: 'applied', git: false, decided_by: 'ana@acme.test', updated_at: 'T2', closed_at: 'T2',
    operations: [{ id: 'O1', op: 'merge', decision: 'applied' }] }),
  merged: words({ status: 'applied', git: true, decided_by: 'ana@acme.test', updated_at: 'T3', closed_at: 'T3', pull_request: pr,
    operations: [{ id: 'O1', op: 'file', decision: 'applied' }] }),
  part: words({ status: 'partly_applied', git: true, decided_by: 'ana@acme.test', closed_at: 'T4', pull_request: pr,
    operations: [{ id: 'O1', op: 'file', decision: 'applied' }, { id: 'O2', op: 'dismiss', decision: 'declined' }] }),
  closed: words({ status: 'rejected', git: true, decided_by: 'ana@acme.test', reason: 'its pull request was closed without merging',
    note: 'The checks in code left out:\n- operation 3 (add): it repeats operation 1', closed_at: 'T5', pull_request: pr, operations: [{ id: 'O1', op: 'file', decision: 'declined' }, { id: 'O2', op: 'dismiss', decision: 'declined' }] }),
  rejected: words({ status: 'rejected', git: true, decided_by: 'bo@acme.test', reason: 'The two memories differ on purpose.',
    closed_at: 'T6', pull_request: pr, operations: [{ id: 'O1', op: 'file' }] }),
  bare: words({ status: 'rejected', git: false, decided_by: 'bo@acme.test', reason: 'They differ on purpose', closed_at: 'T8', operations: [] }),
  expired: words({ status: 'expired', closed_at: 'T7', note: 'Nobody decided it within 336h0m0s: nothing was applied.', operations: [{ id: 'O1', op: 'merge' }] }),
  ready: words({ status: 'ready', operations: [] }),
  // In git mode an approval that chose no file is applied at once: no pull
  // request merged, whether or not an earlier attempt left a record.
  gitStore: words({ status: 'applied', git: true, decided_by: 'bob', updated_at: 'T9', closed_at: 'T9',
    operations: [{ id: 'O1', op: 'file', decision: 'declined' }, { id: 'O2', op: 'merge', decision: 'applied' }] }),
  earlier: words({ status: 'partly_applied', git: true, decided_by: 'bob', updated_at: 'T10', closed_at: 'T10',
    pull_request: { number: 7, url: 'https://github.test/acme/api/pull/7' },
    operations: [{ id: 'O1', op: 'file', decision: 'declined' }, { id: 'O2', op: 'dismiss', decision: 'applied' }] }),
  // What the approval applied at once stays applied when the pull request
  // closes, and is said beside what waits for it.
  closedSome: words({ status: 'rejected', git: true, decided_by: 'ana@acme.test', reason: 'its pull request was closed without merging',
    closed_at: 'T5', pull_request: pr, operations: [{ id: 'O1', op: 'file', decision: 'declined' }, { id: 'O2', op: 'dismiss', decision: 'applied' }] }),
  // kōjō ended it: its repository's forge left the configuration.
  forgeGone: words({ status: 'rejected', git: true, decided_by: 'ana@acme.test', closed_at: 'T11', pull_request: pr,
    reason: "its repository's forge forgejo is no longer configured: nothing can read or close its pull request",
    note: 'The checks in code left out:\n- operation 3 (add): it repeats operation 1',
    operations: [{ id: 'O1', op: 'file', decision: 'declined', note: "its repository's forge forgejo is no longer configured: nothing can read or close its pull request" },
      { id: 'O2', op: 'dismiss', decision: 'applied' }] }),
  // Its pull request merged into another branch than the default one:
  // what waited for it is declined with a note that says so.
  elsewhere: words({ status: 'partly_applied', git: true, decided_by: 'ana@acme.test', closed_at: 'T12', pull_request: pr,
    operations: [{ id: 'O1', op: 'file', decision: 'declined', note: 'the pull request was merged into release, not into the default branch main' },
      { id: 'O2', op: 'dismiss', decision: 'applied' }] }),
  waitingSome: words({ status: 'approved', git: true, decided_by: 'ana@acme.test', updated_at: 'T1', pull_request: pr,
    operations: [{ id: 'O1', op: 'file', decision: 'approved' }, { id: 'O2', op: 'retire', decision: 'approved' },
      { id: 'O3', op: 'for_people', decision: 'applied' }, { id: 'O4', op: 'dismiss', decision: 'applied' }] }),
}));`, &got)
	assert.Equal(t, banner{Title: "Approved: it waits for its pull request",
		Text: "ana@acme.test approved it <T1>. Its changes to files wait for <pr>: they take effect when it merges into the default branch, and closing it unmerged leaves them undone."}, got["waiting"])
	assert.Equal(t, "A person approved it <T1>. Its changes to files wait for <pr>: they take effect when it merges into the default branch, and closing it unmerged leaves them undone.", got["nobody"].Text)
	assert.Equal(t, "ana@acme.test approved it <T1>. Its changes to files, and the memories it retires, wait for <pr>: they take effect when it merges into the default branch, and closing it unmerged leaves them undone. The operations marked applied or handed over below took effect at the approval.", got["waitingSome"].Text)
	assert.Equal(t, banner{Kind: "ok", Title: "Applied", Text: "ana@acme.test approved it <T2>, and it was applied then."}, got["store"])
	assert.Equal(t, banner{Kind: "ok", Title: "Applied", Text: "Applied <T3>, when <pr> merged. ana@acme.test approved it."}, got["merged"],
		"the merge's time is not the approval's")
	assert.Equal(t, banner{Kind: "ok", Title: "Partly applied",
		Text: "Applied in part <T4>, when <pr> merged. ana@acme.test approved it. The operations that were not applied are struck through below, each with the reason."}, got["part"])
	assert.Equal(t, banner{Title: "Its pull request was closed without merging",
		Text: "ana@acme.test approved it; <pr> was then closed without merging <T5>, so the changes to files and any memories it was to retire were not applied."}, got["closed"],
		"the approver did not turn it down")
	assert.Equal(t, "ana@acme.test approved it; <pr> was then closed without merging <T5>, so the changes to files and any memories it was to retire were not applied. The operations marked applied below took effect at the approval.", got["closedSome"].Text,
		"the dismiss applied at the approval is not contradicted")
	assert.Equal(t, banner{Kind: "ok", Title: "Applied", Text: "bob approved it <T9>, and it was applied then."}, got["gitStore"],
		"applied at the approval, not by a merge")
	assert.Equal(t, banner{Kind: "ok", Title: "Partly applied",
		Text: "bob approved it <T10>, and it was applied in part then. The operations that were not applied are struck through below, each with the reason."}, got["earlier"],
		"an earlier attempt's pull request did not merge")
	assert.Equal(t, banner{Title: "Rejected",
		Text: "bo@acme.test turned it down <T6>: <q:The two memories differ on purpose.> Later passes see which operations were turned down, not the reason."}, got["rejected"])
	assert.Equal(t, "bo@acme.test turned it down <T8>: <q:They differ on purpose>. Later passes see which operations were turned down, not the reason.", got["bare"].Text)
	assert.Equal(t, banner{Title: "Expired", Text: "Expired <T7>. Nobody decided it within 336h0m0s: nothing was applied."}, got["expired"])
	assert.Equal(t, banner{Title: "Ended by kōjō",
		Text: "ana@acme.test approved it; kōjō ended it <T11>: its repository's forge forgejo is no longer configured: nothing can read or close its pull request. The changes to files and any memories it was to retire were not applied. The operations marked applied below took effect at the approval."},
		got["forgeGone"], "not a pull request closed without merging")
	assert.Equal(t, banner{Title: "Merged into another branch",
		Text: "ana@acme.test approved it; <pr> then merged into another branch than the default one <T12>, so the changes to files and any memories it was to retire were not applied. The operations marked applied below took effect at the approval."},
		got["elsewhere"], "not applied at the approval, and not by a merge into the default branch")
	assert.Equal(t, banner{}, got["ready"], "a ready proposal with no note has no banner")
}

// A ticked operation whose box a person emptied stops the approval, with
// the reason at that operation, and nothing is sent: the server keeps
// kōjō's text for an empty field, and cannot remove a topic.
func TestKnowledgeUIAnEmptiedBoxStopsTheApproval(t *testing.T) {
	var got []any
	runJS(t, "components/knowledge.js's approvalProblems and selection", `const { approvalProblems, selection } = await import('./components/knowledge.js');
const p = { git: false, operations: [
  { id: 'O1', op: 'merge', content: 'Releases are cut on Tuesdays.', topic: 'release' },
  { id: 'O2', op: 'add', content: 'Hotfixes branch from the release tag.' },
  { id: 'O3', op: 'for_people', flag: 'flag_1', content: 'Change the runbook.' },
  { id: 'O4', op: 'retire', ids: ['mem_1'] },
] };
const git = { git: true, operations: [{ id: 'O1', op: 'note', server: 'linear', content: 'Search the project.' }] };
console.log(JSON.stringify([
  approvalProblems(p, ['O1'], { O1: { content: '   ' } }),
  approvalProblems(p, ['O1'], { O1: { topic: '' } }),
  approvalProblems(p, ['O2'], { O2: { topic: '' } }),
  approvalProblems(p, ['O3'], { O3: { content: '' } }),
  approvalProblems(p, ['O2'], { O1: { content: '' } }),
  approvalProblems(p, ['O4'], { O4: { content: '' } }),
  approvalProblems(git, ['O1'], { O1: { content: '' } }),
  approvalProblems(p, ['O1'], { O1: { content: 'Releases are cut every Tuesday.', topic: 'releases' } }),
  selection(p, ['O1', 'O3'], { O1: { content: '' } }),
  selection(p, ['O1', 'O2', 'O3', 'O4'], { O3: { content: ' ' } }),
  selection(p, ['O1', 'O3'], { O1: { content: 'Releases are cut every Tuesday.' } }),
  approvalProblems(p, ['O2'], { O2: { content: '', topic: '' } }),
]));`, &got)
	require.Len(t, got, 12)
	textEmpty := func(untick string) map[string]any {
		return map[string]any{"field": "content", "message": "The text is empty: write it, or " + untick + ". An empty box would store kōjō’s text, which this page no longer shows."}
	}
	assert.Equal(t, map[string]any{"O1": textEmpty("untick the operation")}, got[0])
	assert.Equal(t, map[string]any{"O1": map[string]any{"field": "topic", "message": "The topic is empty, and a topic cannot be removed here: write one, or untick the operation."}}, got[1])
	assert.Equal(t, map[string]any{}, got[2], "a topic kōjō left empty and the box left empty is no change")
	assert.Equal(t, map[string]any{"O3": textEmpty("untick “Handed over”")}, got[3])
	assert.Equal(t, map[string]any{}, got[4], "an operation that is not ticked is not approved")
	assert.Equal(t, map[string]any{}, got[5], "a retire has no box")
	assert.Equal(t, map[string]any{}, got[6], "in git mode a note has no box here")
	assert.Equal(t, map[string]any{}, got[7])
	assert.Nil(t, got[8], "nothing is sent while a ticked box is empty")
	assert.Nil(t, got[9], "approving all sends nothing either")
	assert.Equal(t, map[string]any{"operations": []any{"O1", "O3"},
		"edits": map[string]any{"O1": map[string]any{"content": "Releases are cut every Tuesday."}}}, got[10])
	assert.Equal(t, map[string]any{"O2": textEmpty("untick the operation")}, got[11],
		"the emptied text is the problem, not the topic kōjō left empty in the box before it")
}

// One rule says which clicks on a link the router follows in place, for
// the router and for a dialog that closes when the page changes: a link
// of the dashboard, with the main button and no modifier, that no other
// handler took; not the server's /api/ and /auth/ paths, another origin,
// a target or a download.
func TestKnowledgeUIAppLinkIsTheRoutersRule(t *testing.T) {
	var got map[string]any
	runJS(t, "router.js's appLink", `const { appLink } = await import('./router.js');
const here = 'https://kojo.example/memory?tab=sources';
const link = (href, attrs = {}) => ({ href, target: attrs.target || '', hasAttribute: (n) => n === 'download' && !!attrs.download });
const click = (a, e = {}) => ({ defaultPrevented: false, button: 0, metaKey: false, ctrlKey: false, shiftKey: false, altKey: false,
  target: { closest: (sel) => (sel === 'a[href]' ? a : null) }, ...e });
console.log(JSON.stringify({
  app: appLink(click(link('/sessions/ses_1?step=st_2#top')), here),
  absolute: appLink(click(link('https://kojo.example/memory/proposals/cur_1')), here),
  api: appLink(click(link('/api/v1/memory')), here),
  auth: appLink(click(link('https://kojo.example/auth/logout')), here),
  other: appLink(click(link('https://github.test/acme/api/pull/12')), here),
  ctrl: appLink(click(link('/sessions'), { ctrlKey: true }), here),
  meta: appLink(click(link('/sessions'), { metaKey: true }), here),
  shift: appLink(click(link('/sessions'), { shiftKey: true }), here),
  alt: appLink(click(link('/sessions'), { altKey: true }), here),
  middle: appLink(click(link('/sessions'), { button: 1 }), here),
  prevented: appLink(click(link('/sessions'), { defaultPrevented: true }), here),
  blank: appLink(click(link('/sessions', { target: '_blank' })), here),
  download: appLink(click(link('/sessions', { download: true })), here),
  none: appLink(click(null), here),
}));`, &got)
	assert.Equal(t, "/sessions/ses_1?step=st_2", got["app"])
	assert.Equal(t, "/memory/proposals/cur_1", got["absolute"])
	for _, k := range []string{"api", "auth", "other", "ctrl", "meta", "shift", "alt", "middle", "prevented", "blank", "download", "none"} {
		assert.Nil(t, got[k], k)
	}
}

// Settings › Knowledge reads a duration's hours exactly, and saves the
// hours a box holds exactly as typed, which settings/knowledge takes as a
// Go duration; what is not a number of hours within the key's bounds is
// said at the box and stops the save, where it used to be rounded to
// whole hours without a word.
func TestKnowledgeUIDurationsAreNotRounded(t *testing.T) {
	var got map[string]any
	runJS(t, "settings/knowledge.js's hours, durationOf and problems", `const { hours, durationOf, problems } = await import('./settings/knowledge.js');
const every = { min: 24, max: 720 };
console.log(JSON.stringify({
  hours: ['168h0m0s', '36h30m0s', '36.5h', '90m', '1h30m', '', '0s', 'soon', '12', '1h30', undefined].map((d) => hours(d) ?? null),
  oneSecond: hours('1h0m1s') === 1 + 1 / 3600,
  durations: ['', ' 48 ', '36.5', '24', '720', '720.5', '23.5', '1e3', '-48', '48h', undefined].map((t) => durationOf(t, every)),
  problems: [
    problems({ sources: [], durationErrors: { cooldown: '0.5 hours is outside 1 to 168.' } }),
    problems({ sources: [], durationErrors: { every: '' } }),
  ],
}));`, &got)
	assert.Equal(t, []any{168.0, 36.5, 36.5, 1.5, 1.5, nil, nil, nil, nil, nil, nil}, got["hours"])
	assert.Equal(t, true, got["oneSecond"], "hours are not rounded")
	bad := map[string]any{"error": "Write a number of hours from 24 to 720."}
	assert.Equal(t, []any{
		map[string]any{"value": ""},
		map[string]any{"value": "48h"},
		map[string]any{"value": "36.5h"},
		map[string]any{"value": "24h"},
		map[string]any{"value": "720h"},
		map[string]any{"error": "720.5 hours is outside 24 to 720."},
		map[string]any{"error": "23.5 hours is outside 24 to 720."},
		bad, bad, bad,
		bad,
	}, got["durations"])
	assert.Equal(t, []any{"Cooldown: 0.5 hours is outside 1 to 168.", ""}, got["problems"])
}

// Which operations a person edits on the page, the words and colour of
// each status of a curator's proposal, and why a pass ran.
func TestKnowledgeUIEditableStatusAndWhy(t *testing.T) {
	var got map[string]any
	runJS(t, "components/knowledge.js's editable, curationStatus and whyWords", `const k = await import('./components/knowledge.js');
const row = { git: false };
const git = { git: true };
const ops = ['merge', 'rewrite', 'add', 'note', 'retire', 'dismiss', 'file', 'remove_file', 'for_people', 'bogus'];
console.log(JSON.stringify({
  row: ops.map((op) => k.editable(row, { op })),
  git: ops.map((op) => k.editable(git, { op })),
  none: k.editable(row, undefined),
  status: ['proposing', 'ready', 'approved', 'applied', 'partly_applied', 'rejected', 'nothing_to_propose', 'failed', 'expired', 'some_new', '', 'constructor']
    .map((s) => k.curationStatus(s)),
  why: [{ why: 'flag' }, { why: 'unreviewed' }, { why: 'time' }, { why: 'manual', requested_by: 'ana@acme.test' }, { why: 'manual' }, { why: 'new_reason' }, {}, null]
    .map((c) => k.whyWords(c)),
}));`, &got)
	assert.Equal(t, []any{true, true, true, true, false, false, false, false, true, false}, got["row"])
	assert.Equal(t, []any{false, false, false, false, false, false, false, false, true, false}, got["git"],
		"in git mode only a for_people item's text is edited here: the rest is edited in the pull request")
	assert.Equal(t, false, got["none"])
	assert.Equal(t, []any{
		[]any{"being written", "signal"}, []any{"ready for review", "warn"}, []any{"waits for its pull request", "ink"},
		[]any{"applied", "ok"}, []any{"partly applied", "ok"}, []any{"rejected", "line"}, []any{"nothing to propose", "line"},
		[]any{"failed", "fail"}, []any{"expired", "line"}, []any{"some new", "line"}, []any{"unknown", "line"}, []any{"constructor", "line"},
	}, got["status"])
	assert.Equal(t, []any{
		"flags no pass had read", "memories no pass had reviewed", "time since the last pass, with memories added since",
		"asked for by ana@acme.test", "asked for by hand", "new_reason", "the periodic check", "the periodic check",
	}, got["why"])
}

// The Pull request row names a pull request as the proposal's only when
// it is: a git-mode approval that chose no file was applied at once, and a
// record an earlier attempt left is that attempt's, not merged.
func TestKnowledgeUIPullRequestRow(t *testing.T) {
	var got map[string]any
	runJS(t, "components/knowledge.js's pullRequestRow", `const { pullRequestRow } = await import('./components/knowledge.js');
const pr = { number: 7, url: 'https://github.test/acme/api/pull/7' };
console.log(JSON.stringify({
  waiting: pullRequestRow({ status: 'approved', git: true, pull_request: pr, operations: [{ op: 'file', decision: 'approved' }] }),
  merged: pullRequestRow({ status: 'applied', git: true, pull_request: pr, operations: [{ op: 'file', decision: 'applied' }] }),
  earlier: pullRequestRow({ status: 'partly_applied', git: true, pull_request: pr,
    operations: [{ op: 'file', decision: 'declined' }, { op: 'dismiss', decision: 'applied' }] }),
  elsewhere: pullRequestRow({ status: 'partly_applied', git: true, pull_request: pr,
    operations: [{ op: 'file', decision: 'declined', note: 'the pull request was merged into release, not into the default branch main' },
      { op: 'retire', decision: 'declined', note: 'the pull request was merged into release, not into the default branch main' },
      { op: 'dismiss', decision: 'applied' }] }),
  ready: pullRequestRow({ status: 'ready', git: true, operations: [] }),
  decided: pullRequestRow({ status: 'rejected', git: true, operations: [] }),
}));`, &got)
	assert.Equal(t, map[string]any{"number": 7.0, "url": "https://github.test/acme/api/pull/7", "note": ""}, got["waiting"])
	assert.Equal(t, map[string]any{"number": 7.0, "url": "https://github.test/acme/api/pull/7", "note": ""}, got["merged"])
	assert.Equal(t, map[string]any{"number": 7.0, "url": "https://github.test/acme/api/pull/7",
		"note": "an earlier attempt's, not merged: this approval was applied at once"}, got["earlier"])
	// The proposal's own pull request, merged into another branch: its
	// operations on files are declined with a note, which an approval
	// never gives one in git mode.
	assert.Equal(t, map[string]any{"number": 7.0, "url": "https://github.test/acme/api/pull/7",
		"note": "merged into another branch than the default one: nothing that waited for it was applied"}, got["elsewhere"])
	assert.Equal(t, map[string]any{"text": "none yet"}, got["ready"])
	assert.Equal(t, map[string]any{"text": "none"}, got["decided"])
}
