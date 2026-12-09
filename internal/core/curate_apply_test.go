package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
)

// approver is the person who decides the proposals of these tests.
const approver = "ana@acme.test"

// applyHarness is a curate harness whose metrics are on a registry of their
// own.
func applyHarness(t *testing.T, recordings string) (*harness, *prometheus.Registry) {
	t.Helper()
	h, _ := curateHarness(t, recordings)
	reg := prometheus.NewRegistry()
	h.engine.Metrics = core.NewMetrics(reg)
	return h, reg
}

// readyCuration stores a ready proposal of the repository's scope, as a
// pass leaves one: its operations numbered O1, O2, ..., the memories and
// flags it was shown, and their references (F<n>, then M<n>).
func (h *harness) readyCuration(memories, flags []string, ops ...store.CurationOp) *store.Curation {
	h.t.Helper()
	var ev []store.Evidence
	for i, id := range flags {
		ev = append(ev, store.Evidence{Ref: fmt.Sprintf("F%d", i+1), Kind: store.EvidenceFlag, FlagID: id})
	}
	for i, id := range memories {
		ev = append(ev, store.Evidence{Ref: fmt.Sprintf("M%d", i+1), Kind: store.EvidenceMemory, MemoryID: id})
	}
	for i := range ops {
		ops[i].ID = fmt.Sprintf("O%d", i+1)
	}
	c := &store.Curation{Scope: curateScope, Status: store.CurationReady, Trigger: core.TriggerManual, Why: "manual",
		WorkingSet: memories, Flags: flags, Evidence: ev, Operations: ops, ReadyAt: time.Now().UTC()}
	require.NoError(h.t, h.store.PutCuration(context.Background(), c))
	return c
}

// teamFlag raises an open flag of the repository's scope.
func (h *harness) teamFlag(id, about, subject string, at time.Time) *store.Flag {
	h.t.Helper()
	f := &store.Flag{ID: id, Scope: curateScope, Repo: repoID, Kind: "wrong", About: about, Subject: subject,
		What: "What the flag " + id + " says.", RequestKind: store.KindMention, Engine: "kojo", CreatedAt: at}
	require.NoError(h.t, h.store.AddFlag(context.Background(), f))
	return f
}

func (h *harness) memory(id string) *store.Memory {
	h.t.Helper()
	m, err := h.store.GetMemory(context.Background(), id)
	require.NoError(h.t, err)
	return m
}

// curated lists the memories a proposal wrote, retired or not, newest first.
func (h *harness) curated(curationID string) []store.Memory {
	h.t.Helper()
	list, err := h.store.ListMemory(context.Background(), store.MemoryFilter{Repo: repoID, Exact: true,
		Source: store.CuratorSource(curationID), Retired: store.RetiredAll})
	require.NoError(h.t, err)
	notes, err := h.store.ListMemory(context.Background(), store.MemoryFilter{Repo: repoID, Exact: true, Kind: store.MemorySource,
		Source: store.CuratorSource(curationID), Retired: store.RetiredAll})
	require.NoError(h.t, err)
	return append(list, notes...)
}

// searched are the IDs a subagent's memory_search finds for query.
func (h *harness) searched(query string) []string {
	h.t.Helper()
	hits, err := h.engine.MemorySearch(context.Background(), repoID, query)
	require.NoError(h.t, err)
	ids := make([]string, len(hits))
	for i, m := range hits {
		ids[i] = m.ID
	}
	return ids
}

// auditDetail is the detail of the one audit entry with action.
func (h *harness) auditDetail(action string) (store.AuditEntry, map[string]any) {
	h.t.Helper()
	entries, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: action})
	require.NoError(h.t, err)
	require.Len(h.t, entries, 1, action)
	var detail map[string]any
	require.NoError(h.t, json.Unmarshal(entries[0].Detail, &detail))
	return entries[0], detail
}

// operation is the operation of c with the ID id.
func operation(t *testing.T, c *store.Curation, id string) store.CurationOp {
	t.Helper()
	for _, op := range c.Operations {
		if op.ID == id {
			return op
		}
	}
	t.Fatalf("the proposal has no operation %s", id)
	return store.CurationOp{}
}

// unchanged checks that a decision that was refused left the proposal ready
// at its version, and wrote no memory.
func (h *harness) unchanged(c *store.Curation) {
	h.t.Helper()
	got := h.curation(c.ID)
	assert.Equal(h.t, store.CurationReady, got.Status)
	assert.Equal(h.t, c.Version, got.Version)
	for _, op := range got.Operations {
		assert.Empty(h.t, op.Decision, op.ID)
		assert.Empty(h.t, op.EditedBy, op.ID)
	}
	assert.Empty(h.t, h.curated(c.ID), "nothing is written")
}

const curateSeven = `
- purpose: curate
  turns:
    - tool_calls:
        - name: submit_curation
          input:
            summary: "Seven changes to the team memory."
            operations:
              - { op: merge, ids: [mem_deploy1, mem_deploy2], topic: deploys, kind: procedure, content: "Deploy with the deploy job, which runs on main.", evidence: [F1] }
              - { op: rewrite, id: mem_tests, topic: testing, content: "Run the tests with sh test.sh.", evidence: [F1] }
              - { op: retire, id: mem_staging, reason: "The staging server was shut down.", evidence: [F1] }
              - { op: add, topic: changelog, content: "The changelog is CHANGES.md.", evidence: [F1] }
              - { op: note, server: linear, topic: linear, content: "Linear holds the API team's issues: search them by label.", evidence: [F1] }
              - { op: dismiss, flag: F2, reason: "The README covers it.", evidence: [F2] }
              - { op: for_people, flag: F3, text: "Say in AGENTS.md how to run the linter.", evidence: [F3] }
`

// putLinear configures the url MCP server linear for the organization.
func (h *harness) putLinear() {
	h.t.Helper()
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://mcp.linear.test/mcp", Tools: []string{"list_issues"}},
		"docs":   {URL: "https://mcp.docs.test/mcp", Tools: []string{"search"}},
	}}, "test", "")
	require.NoError(h.t, err)
}

// Approving every operation of a pass's proposal applies each of the seven
// kinds: what replaces memories is written by the curator and reviewed,
// what it replaced is retired and points at it, so search no longer finds
// it, and the flags are used or dismissed.
func TestApproveAll(t *testing.T) {
	h, reg := applyHarness(t, curateSeven)
	ctx := context.Background()
	now := time.Now()
	h.putLinear()
	h.remember(
		&store.Memory{ID: "mem_deploy1", Repo: repoID, Kind: store.MemoryFact, Topic: "deploys", Source: "session:ses_1",
			Content: "Deploys go through the deploy job."},
		&store.Memory{ID: "mem_deploy2", Repo: repoID, Kind: store.MemoryFact, Topic: "deploys", Source: "session:ses_2",
			Content: "The deploy job runs on main."},
		&store.Memory{ID: "mem_tests", Repo: repoID, Kind: store.MemoryFact, Topic: "testing", Content: "Run the tests with make test."},
		&store.Memory{ID: "mem_staging", Repo: repoID, Kind: store.MemoryFact, Topic: "staging", Content: "The staging server is staging-1."},
		&store.Memory{ID: "mem_ci", Repo: repoID, Kind: store.MemoryFact, Topic: "ci", Content: "CI runs on Forgejo Actions."},
		&store.Memory{ID: "mem_note", Repo: repoID, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team."})
	cited := h.teamFlag("flag_3", store.FlagAboutMemory, "mem_tests", now.Add(-time.Hour))           // F1
	dismissed := h.teamFlag("flag_2", store.FlagAboutRepository, "README.md", now.Add(-2*time.Hour)) // F2
	handed := h.teamFlag("flag_1", store.FlagAboutRepository, "AGENTS.md", now.Add(-3*time.Hour))    // F3
	require.Contains(t, h.searched("staging"), "mem_staging")

	c, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	p := h.curation(c.ID)
	require.Equal(t, store.CurationReady, p.Status, p.Note)
	require.Len(t, p.Operations, 7, p.Note)
	assert.True(t, h.memory("mem_ci").ReviewedAt.IsZero(), "a ready proposal marks nothing reviewed")

	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApplied, out.Status)
	assert.Equal(t, approver, out.DecidedBy)
	assert.False(t, out.ClosedAt.IsZero())
	assert.Equal(t, out, h.curation(c.ID), "what it returns is what is stored")
	for _, op := range out.Operations {
		assert.Equal(t, store.OpApplied, op.Decision, op.ID)
		assert.Empty(t, op.Note, op.ID)
	}

	written := func(id string, kind string) *store.Memory {
		t.Helper()
		op := operation(t, out, id)
		require.Len(t, op.New, 1, id)
		m := h.memory(op.New[0])
		assert.Equal(t, store.CuratorSource(c.ID), m.Source, id)
		assert.Equal(t, repoID, m.Repo, id)
		assert.Equal(t, kind, m.Kind, id)
		assert.Equal(t, op.Content, m.Content, id)
		assert.Equal(t, op.Topic, m.Topic, id)
		assert.False(t, m.ReviewedAt.IsZero(), "%s: what the curator wrote is reviewed", id)
		assert.False(t, m.Retired(), id)
		return m
	}
	retiredBy := func(id, by string) {
		t.Helper()
		m := h.memory(id)
		assert.True(t, m.Retired(), id)
		assert.Equal(t, by, m.SupersededBy, id)
	}

	merged := written("O1", store.MemoryProcedure)
	retiredBy("mem_deploy1", merged.ID)
	retiredBy("mem_deploy2", merged.ID)
	require.Len(t, merged.Origins, 2, "the merge keeps where what it replaced came from")
	assert.Equal(t, "session:ses_1", merged.Origins[0].Source)
	assert.Equal(t, "session:ses_2", merged.Origins[1].Source)
	rewritten := written("O2", store.MemoryFact)
	retiredBy("mem_tests", rewritten.ID)
	retiredBy("mem_staging", "")
	written("O4", store.MemoryFact)
	note := written("O5", store.MemorySource)
	assert.Equal(t, "linear", note.Server)
	retiredBy("mem_note", note.ID)
	notes, err := h.store.ListMemory(ctx, store.SourceNotes(repoID))
	require.NoError(t, err)
	assert.Equal(t, []string{note.ID}, memoryIDsOf(notes), "one live note on the server")
	assert.Empty(t, operation(t, out, "O3").New, "a retire writes nothing")

	for query, gone := range map[string][]string{
		"staging":     {"mem_staging"},
		"make test":   {"mem_tests"},
		"deploy job":  {"mem_deploy1", "mem_deploy2"},
		"tests with ": {"mem_tests"},
	} {
		found := h.searched(query)
		for _, id := range gone {
			assert.NotContains(t, found, id, "search no longer finds %s for %q", id, query)
		}
	}
	assert.Contains(t, h.searched("deploy job"), merged.ID)
	assert.False(t, h.memory("mem_ci").ReviewedAt.IsZero(), "the working set's live memories are reviewed")

	got := h.flag(cited.ID)
	assert.Equal(t, store.FlagUsed, got.Status, "a flag an applied operation cites is used")
	assert.Equal(t, c.ID, got.UsedBy)
	got = h.flag(handed.ID)
	assert.Equal(t, store.FlagUsed, got.Status, "a for_people item's flag is used")
	assert.Equal(t, c.ID, got.UsedBy)
	got = h.flag(dismissed.ID)
	assert.Equal(t, store.FlagDismissed, got.Status, "the dismiss operation's flag is dismissed, though it cites it")
	assert.Equal(t, approver, got.DismissedBy)
	assert.Equal(t, "The README covers it.", got.Reason)
	assert.Empty(t, got.UsedBy)

	entry, detail := h.auditDetail("knowledge.curate.approve")
	assert.Equal(t, approver, entry.Actor)
	assert.Equal(t, curateScope, entry.Target)
	assert.Len(t, detail["approved"], 7)
	assert.Empty(t, detail["declined"])
	assert.Empty(t, detail["edited"])
	assert.Equal(t, map[string]any{"id": "O6", "op": "dismiss"}, detail["approved"].([]any)[5])
	for _, text := range []string{"README covers", "AGENTS.md", "deploy job", "What the flag"} {
		assert.NotContains(t, string(entry.Detail), text, "IDs and names only")
	}
	entries, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "memory.curate"})
	require.NoError(t, err)
	require.Len(t, entries, 7, "one memory.curate per applied operation")
	byOp := map[string]map[string]any{}
	for _, e := range entries {
		var d map[string]any
		require.NoError(t, json.Unmarshal(e.Detail, &d))
		assert.Equal(t, c.ID, d["curation"])
		assert.Equal(t, approver, e.Actor)
		byOp[d["op"].(string)] = d
	}
	assert.Equal(t, []any{"mem_deploy1", "mem_deploy2"}, byOp["merge"]["ids"])
	assert.Equal(t, []any{merged.ID}, byOp["merge"]["new"])
	assert.Equal(t, []any{"mem_note"}, byOp["note"]["ids"], "a note names the note it replaced")
	assert.Equal(t, dismissed.ID, byOp["dismiss"]["flag"])

	for _, op := range []string{"merge", "rewrite", "retire", "add", "note", "dismiss", "for_people"} {
		assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_operations_total", map[string]string{"op": op, "decision": "applied"}), op)
	}
	assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_proposals_total", map[string]string{"outcome": store.CurationApplied}))
}

func memoryIDsOf(list []store.Memory) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.ID
	}
	return out
}

// Approving two operations of three applies those two; the third is
// declined, stays on the record, and nothing of it is written.
func TestPartialApproval(t *testing.T) {
	h, reg := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_x", Repo: repoID, Kind: store.MemoryFact, Content: "Releases are cut by hand."},
		&store.Memory{ID: "mem_y", Repo: repoID, Kind: store.MemoryFact, Content: "Hotfixes need a second reviewer."})
	c := h.readyCuration([]string{"mem_x", "mem_y"}, nil,
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Topic: "releases", Content: "Releases are cut on Tuesdays.",
			Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Topic: "hotfixes", Content: "Hotfixes go to the release branch.",
			Evidence: []string{"M2"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_x"}, Reason: "Releases are automated now.", Evidence: []string{"M1"}})

	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{Operations: []string{"O1", "O3"}})
	require.NoError(t, err)
	assert.Equal(t, store.CurationPartlyApplied, out.Status)
	assert.Equal(t, store.OpApplied, operation(t, out, "O1").Decision)
	assert.Len(t, operation(t, out, "O1").New, 1)
	declined := operation(t, out, "O2")
	assert.Equal(t, store.OpDeclined, declined.Decision, "declined operations stay on the record")
	assert.Empty(t, declined.New)
	assert.Empty(t, declined.Note, "nobody chose it: nothing changed under it")
	assert.Equal(t, "Hotfixes go to the release branch.", declined.Content)
	assert.Equal(t, store.OpApplied, operation(t, out, "O3").Decision)

	for _, m := range h.curated(c.ID) {
		assert.NotEqual(t, declined.Content, m.Content, "nothing of the declined operation is written")
	}
	assert.Len(t, h.curated(c.ID), 1)
	assert.True(t, h.memory("mem_x").Retired())
	assert.False(t, h.memory("mem_y").Retired())
	assert.False(t, h.memory("mem_y").ReviewedAt.IsZero())

	_, detail := h.auditDetail("knowledge.curate.approve")
	assert.Equal(t, []any{map[string]any{"id": "O2", "op": "add"}}, detail["declined"])
	assert.Len(t, detail["approved"], 2)
	assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_operations_total", map[string]string{"op": "add", "decision": "applied"}))
	assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_operations_total", map[string]string{"op": "add", "decision": "declined"}))
	assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_operations_total", map[string]string{"op": "retire", "decision": "applied"}))
	assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_proposals_total", map[string]string{"outcome": store.CurationPartlyApplied}))
}

// An approver's edit is what is written, and the operation records who
// changed it and what the curator wrote: its content in Original when the
// edit changed the content, its topic in OriginalTopic when it changed the
// topic. A field an edit leaves empty keeps the curator's. An edit that
// breaks the curator's own bound is refused, and nothing is applied.
func TestAnEditIsRecordedWithItsAuthor(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Topic: "testing", Content: "Run the tests with make test."},
		&store.Memory{ID: "mem_b", Repo: repoID, Kind: store.MemoryFact, Topic: "lint", Content: "Lint with make lint."})
	f := h.teamFlag("flag_1", store.FlagAboutRepository, "README.md", time.Now())
	c := h.readyCuration([]string{"mem_a"}, []string{f.ID},
		store.CurationOp{Op: store.OpRewrite, IDs: []string{"mem_a"}, Kind: store.MemoryFact, Topic: "testing",
			Content: "Run the tests with sh test.sh.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpForPeople, Flag: f.ID, Content: "Say where the changelog is.", Evidence: []string{"F1"}},
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Topic: "lint", Content: "Lint with make lint.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Topic: "release", Content: "Releases are tagged from main.",
			Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Topic: "changelog", Content: "The changelog is CHANGES.md.",
			Evidence: []string{"M1"}})

	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true, Edits: map[string]core.CurationEdit{
		"O1": {Content: "  Run the tests with sh test.sh -v.  ", Topic: " tests "},
		"O2": {Content: "Name the changelog in the README."},
		"O3": {Content: "Lint with make lint.", Topic: "lint"},
		"O4": {Topic: "releases"},
		"O5": {Content: "The changelog is docs/CHANGES.md.", Topic: "  "},
	}})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApplied, out.Status)
	o1 := operation(t, out, "O1")
	assert.Equal(t, approver, o1.EditedBy)
	assert.Equal(t, "Run the tests with sh test.sh.", o1.Original, "what the curator wrote")
	assert.Equal(t, "testing", o1.OriginalTopic)
	assert.Equal(t, "Run the tests with sh test.sh -v.", o1.Content)
	assert.Equal(t, "tests", o1.Topic)
	m := h.memory(o1.New[0])
	assert.Equal(t, "Run the tests with sh test.sh -v.", m.Content, "the edited text is what is stored")
	assert.Equal(t, "tests", m.Topic)
	o2 := operation(t, out, "O2")
	assert.Equal(t, approver, o2.EditedBy)
	assert.Equal(t, "Say where the changelog is.", o2.Original)
	assert.Empty(t, o2.OriginalTopic)
	assert.Equal(t, "Name the changelog in the README.", o2.Content)
	o3 := operation(t, out, "O3")
	assert.Empty(t, o3.EditedBy, "an edit that changes nothing is no edit")
	assert.Empty(t, o3.Original)
	assert.Empty(t, o3.OriginalTopic)
	o4 := operation(t, out, "O4")
	assert.Equal(t, approver, o4.EditedBy, "a topic alone is an edit")
	assert.Empty(t, o4.Original, "the content did not change")
	assert.Equal(t, "release", o4.OriginalTopic)
	assert.Equal(t, "Releases are tagged from main.", o4.Content, "an empty content keeps the curator's")
	m = h.memory(o4.New[0])
	assert.Equal(t, "Releases are tagged from main.", m.Content)
	assert.Equal(t, "releases", m.Topic)
	o5 := operation(t, out, "O5")
	assert.Equal(t, approver, o5.EditedBy)
	assert.Equal(t, "The changelog is CHANGES.md.", o5.Original)
	assert.Empty(t, o5.OriginalTopic, "the topic did not change")
	assert.Equal(t, "changelog", o5.Topic, "an empty topic keeps the curator's")
	assert.Equal(t, "changelog", h.memory(o5.New[0]).Topic)
	_, detail := h.auditDetail("knowledge.curate.approve")
	assert.Equal(t, []any{"O1", "O2", "O4", "O5"}, detail["edited"])

	// What an edit may not be.
	c2 := h.readyCuration([]string{"mem_b"}, nil,
		store.CurationOp{Op: store.OpRewrite, IDs: []string{"mem_b"}, Kind: store.MemoryFact, Topic: "lint",
			Content: "Lint with golangci-lint.", Evidence: []string{"M1"}})
	for _, tc := range []struct {
		name string
		edit core.CurationEdit
		want string
	}{
		{"over the bound", core.CurationEdit{Content: strings.Repeat("x", 2001), Topic: "lint"},
			"O1: its content is 2001 bytes, more than 2000"},
		{"a topic of two lines", core.CurationEdit{Content: "Lint with golangci-lint.", Topic: "two\nlines"},
			"O1: its topic is not one plain line"},
		{"a format character in the topic", core.CurationEdit{Topic: "lint\u200b"}, "O1: its topic is not one plain line"},
		{"nothing", core.CurationEdit{}, "the edit of O1 gives neither a content nor a topic"},
		{"white space only", core.CurationEdit{Content: "  ", Topic: "\t"}, "the edit of O1 gives neither a content nor a topic"},
	} {
		_, err = h.engine.ApproveCuration(ctx, c2.ID, approver, core.CurationSelection{All: true,
			Edits: map[string]core.CurationEdit{"O1": tc.edit}})
		require.ErrorIs(t, err, core.ErrRejected, tc.name)
		assert.Contains(t, err.Error(), tc.want, tc.name)
		h.unchanged(c2)
		assert.False(t, h.memory("mem_b").Retired(), tc.name)
	}

	// Exactly the bound.
	full := strings.Repeat("x", 2000)
	out, err = h.engine.ApproveCuration(ctx, c2.ID, approver, core.CurationSelection{All: true,
		Edits: map[string]core.CurationEdit{"O1": {Content: full}}})
	require.NoError(t, err, "2000 bytes is within the bound")
	assert.Equal(t, store.CurationApplied, out.Status)
	assert.Equal(t, full, h.memory(operation(t, out, "O1").New[0]).Content)
}

// An edit names an operation with text that is approved: anything else is
// refused, and the proposal stays ready with nothing applied.
func TestAnEditOfAnOperationWithoutText(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "The staging server is staging-1."})
	f := h.teamFlag("flag_1", store.FlagAboutRepository, "README.md", time.Now())
	ops := func() []store.CurationOp {
		return []store.CurationOp{
			{Op: store.OpRetire, IDs: []string{"mem_a"}, Reason: "Shut down.", Evidence: []string{"M1"}},
			{Op: store.OpDismiss, Flag: f.ID, Reason: "Covered.", Evidence: []string{"F1"}},
			{Op: store.OpAdd, Kind: store.MemoryFact, Content: "Staging is gone.", Evidence: []string{"M1"}},
			{Op: store.OpForPeople, Flag: f.ID, Content: "Say so in the README.", Evidence: []string{"F1"}},
			{Op: store.OpNote, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team.", Evidence: []string{"M1"}},
		}
	}
	for _, tc := range []struct {
		name string
		git  bool
		sel  core.CurationSelection
		want string
	}{
		{"a retire", false, core.CurationSelection{All: true, Edits: map[string]core.CurationEdit{"O1": {Content: "Kept."}}},
			"O1 is a retire, which has no text to edit"},
		{"a dismiss", false, core.CurationSelection{All: true, Edits: map[string]core.CurationEdit{"O2": {Content: "Kept."}}},
			"O2 is a dismiss, which has no text to edit"},
		{"an operation the proposal does not have", false,
			core.CurationSelection{All: true, Edits: map[string]core.CurationEdit{"O9": {Content: "Kept."}}}, "no operation O9"},
		{"an operation not chosen", false,
			core.CurationSelection{Operations: []string{"O1"}, Edits: map[string]core.CurationEdit{"O3": {Content: "Kept."}}},
			"O3 is not among the operations approved"},
		{"a topic on a for_people item", false,
			core.CurationSelection{All: true, Edits: map[string]core.CurationEdit{"O4": {Content: "Kept.", Topic: "readme"}}},
			"O4 is a for_people item, which has no topic"},
		{"a note in git mode", true, core.CurationSelection{All: true, Edits: map[string]core.CurationEdit{"O5": {Content: "Kept."}}},
			"O5 is a note, which a repository that keeps its knowledge in git edits in the pull request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := h.readyCuration([]string{"mem_a"}, []string{f.ID}, ops()...)
			if tc.git {
				c.Git = true
				require.NoError(t, h.store.PutCuration(ctx, c))
			}
			_, err := h.engine.ApproveCuration(ctx, c.ID, approver, tc.sel)
			require.ErrorIs(t, err, core.ErrRejected)
			assert.Contains(t, err.Error(), tc.want)
			h.unchanged(c)
			assert.False(t, h.memory("mem_a").Retired())
			assert.Equal(t, store.FlagOpen, h.flag(f.ID).Status)
			// Leave the scope without an open proposal for the next case.
			_, err = h.engine.RejectCuration(ctx, c.ID, approver, "Another case.")
			require.NoError(t, err)
		})
	}
}

// Review Focus 1: what a proposal names may have changed since it was
// written. An operation whose memory is gone, retired or no longer the
// scope's, whose server is no longer configured, or whose flag is decided
// already, is declined with a note that says so; the rest is applied. When
// nothing is left the approval is a conflict and changes nothing.
func TestApproveWhenAMemoryChangedSince(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.putLinear()
	h.remember(
		&store.Memory{ID: "mem_del", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."},
		&store.Memory{ID: "mem_ret", Repo: repoID, Kind: store.MemoryFact, Content: "The staging server is staging-1."},
		&store.Memory{ID: "mem_other", Repo: "forgejo/acme/other", Kind: store.MemoryFact, Content: "Another repository's."},
		&store.Memory{ID: "mem_live", Repo: repoID, Kind: store.MemoryFact, Content: "CI runs on Forgejo Actions."},
		&store.Memory{ID: "mem_m1", Repo: repoID, Kind: store.MemoryFact, Content: "Deploys go through the deploy job."},
		&store.Memory{ID: "mem_m2", Repo: repoID, Kind: store.MemoryFact, Content: "The deploy job runs on main."},
		&store.Memory{ID: "mem_pers", Repo: repoID, Kind: store.MemoryFact, Content: "Hotfixes need a second reviewer."})
	f := h.teamFlag("flag_1", store.FlagAboutRepository, "README.md", time.Now())
	c := h.readyCuration([]string{"mem_del", "mem_ret", "mem_live", "mem_m1", "mem_m2", "mem_pers"}, []string{f.ID},
		store.CurationOp{Op: store.OpRewrite, IDs: []string{"mem_del"}, Kind: store.MemoryFact, Content: "Run sh test.sh.",
			Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_ret"}, Reason: "Shut down.", Evidence: []string{"M2"}},
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Content: "Releases are tagged from main.", Evidence: []string{"M3"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_other"}, Reason: "Old.", Evidence: []string{"M3"}},
		store.CurationOp{Op: store.OpNote, Kind: store.MemorySource, Server: "notion", Content: "Notion: the handbook.",
			Evidence: []string{"M3"}},
		store.CurationOp{Op: store.OpDismiss, Flag: f.ID, Reason: "Covered.", Evidence: []string{"F1"}},
		store.CurationOp{Op: store.OpMerge, IDs: []string{"mem_m1", "mem_m2"}, Kind: store.MemoryProcedure,
			Content: "Deploy with the deploy job, which runs on main.", Evidence: []string{"M4"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_pers"}, Reason: "Not true any more.", Evidence: []string{"M6"}})
	require.NoError(t, h.store.DeleteMemory(ctx, "mem_del"))
	require.NoError(t, h.store.RetireMemory(ctx, "mem_ret", ""))
	// One row of the merge is gone; a memory became someone's own.
	require.NoError(t, h.store.DeleteMemory(ctx, "mem_m2"))
	require.NoError(t, h.store.DeleteMemory(ctx, "mem_pers"))
	h.remember(&store.Memory{ID: "mem_pers", Repo: repoID, Person: "email:" + approver, Content: "Hotfixes need a second reviewer."})
	_, err := h.store.DecideFlags(ctx, []string{f.ID}, store.FlagDismissed, "bo@acme.test", "", "Not a problem.")
	require.NoError(t, err)

	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	assert.Equal(t, store.CurationPartlyApplied, out.Status)
	for id, note := range map[string]string{
		"O1": "mem_del was deleted since the proposal was written",
		"O2": "mem_ret was retired since the proposal was written",
		"O4": "mem_other is not a team memory of " + curateScope,
		"O5": "the MCP server notion is no longer in settings/mcp",
		"O6": "flag_1 is dismissed since the proposal was written",
		"O7": "mem_m2 was deleted since the proposal was written",
		"O8": "mem_pers is not a team memory of " + curateScope,
	} {
		op := operation(t, out, id)
		assert.Equal(t, store.OpDeclined, op.Decision, id)
		assert.Equal(t, note, op.Note, id)
		assert.Empty(t, op.New, id)
	}
	assert.Equal(t, store.OpApplied, operation(t, out, "O3").Decision)
	assert.Len(t, h.curated(c.ID), 1)
	assert.False(t, h.memory("mem_other").Retired(), "another scope's memory is left alone")
	assert.False(t, h.memory("mem_m1").Retired(), "a merge with a row gone is declined whole")
	assert.False(t, h.memory("mem_pers").Retired(), "a personal memory is left alone")
	for _, m := range h.curated(c.ID) {
		assert.NotContains(t, m.Content, "deploy job", "nothing of the merge is written")
	}
	assert.Equal(t, "bo@acme.test", h.flag(f.ID).DismissedBy, "the flag keeps the decision made on it")

	// Every operation stale.
	h.remember(&store.Memory{ID: "mem_del2", Repo: repoID, Kind: store.MemoryFact, Content: "Lint with make lint."},
		&store.Memory{ID: "mem_ret2", Repo: repoID, Kind: store.MemoryFact, Content: "Deploy by hand."})
	c2 := h.readyCuration([]string{"mem_del2", "mem_ret2", "mem_live"}, nil,
		store.CurationOp{Op: store.OpRewrite, IDs: []string{"mem_del2"}, Kind: store.MemoryFact, Content: "Lint with golangci-lint.",
			Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_ret2"}, Reason: "Automated.", Evidence: []string{"M2"}})
	require.NoError(t, h.store.DeleteMemory(ctx, "mem_del2"))
	require.NoError(t, h.store.RetireMemory(ctx, "mem_ret2", ""))
	reviewedBefore := h.memory("mem_live").ReviewedAt
	_, err = h.engine.ApproveCuration(ctx, c2.ID, approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Contains(t, err.Error(), "nothing in the proposal can be applied any more")
	h.unchanged(c2)
	assert.Equal(t, reviewedBefore, h.memory("mem_live").ReviewedAt, "nothing is marked reviewed")
}

// Review Focus 2: two people approve one proposal at the same moment. One
// approval is applied, the other finds it decided, and each memory the
// proposal writes exists once.
func TestTwoApprovalsAtOnce(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."})
	c := h.readyCuration([]string{"mem_a"}, nil,
		store.CurationOp{Op: store.OpRewrite, IDs: []string{"mem_a"}, Kind: store.MemoryFact, Content: "Run the tests with sh test.sh.",
			Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Content: "The changelog is CHANGES.md.", Evidence: []string{"M1"}})

	var (
		wg   sync.WaitGroup
		gate = make(chan struct{})
		errs = make([]error, 2)
	)
	for i, who := range []string{approver, "bo@acme.test"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			_, errs[i] = h.engine.ApproveCuration(ctx, c.ID, who, core.CurationSelection{All: true})
		}()
	}
	close(gate)
	wg.Wait()

	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		assert.True(t, errors.Is(err, store.ErrConflict) || errors.Is(err, core.ErrRejected), err.Error())
	}
	assert.Equal(t, 1, won, "exactly one approval is applied: %v", errs)
	got := h.curation(c.ID)
	assert.Equal(t, store.CurationApplied, got.Status)
	contents := map[string]int{}
	for _, m := range h.curated(c.ID) {
		contents[m.Content]++
	}
	assert.Equal(t, map[string]int{"Run the tests with sh test.sh.": 1, "The changelog is CHANGES.md.": 1}, contents,
		"each new memory exists once")
	assert.Equal(t, operation(t, got, "O1").New[0], h.memory("mem_a").SupersededBy)
	entries, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "knowledge.curate.approve"})
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

const curateLessons = `
- purpose: curate
  turns:
    - tool_calls:
        - name: submit_curation
          input:
            summary: "Two lessons of fix-bug say one thing."
            operations:
              - { op: merge, ids: [mem_l1, mem_l2], kind: fact, topic: fix-bug, content: "Keep each fix small, and test it.", evidence: [M1] }
`

// A merge of two review lessons of one skill is a lesson of that skill:
// skills are still given it, and it carries both reviews.
func TestAMergeOfLessonsStaysALesson(t *testing.T) {
	h, _ := applyHarness(t, curateLessons)
	ctx := context.Background()
	h.remember(
		&store.Memory{ID: "mem_l1", Repo: repoID, Kind: store.MemoryLesson, Skill: "fix-bug", Source: store.ReviewSource(3, "ana"),
			URL: "https://forgejo.test/acme/adder/pulls/3#c1", Content: "Keep fixes small."},
		&store.Memory{ID: "mem_l2", Repo: repoID, Kind: store.MemoryLesson, Skill: "fix-bug", Source: store.ReviewSource(4, "bo"),
			URL: "https://forgejo.test/acme/adder/pulls/4#c2", Content: "Test every fix."})
	c, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	require.Equal(t, store.CurationReady, h.curation(c.ID).Status, h.curation(c.ID).Note)

	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApplied, out.Status)
	lessons, err := h.store.ListMemory(ctx, store.Lessons(repoID, "fix-bug"))
	require.NoError(t, err)
	require.Len(t, lessons, 1, "the two lessons became one")
	m := lessons[0]
	assert.Equal(t, operation(t, out, "O1").New, []string{m.ID})
	assert.Equal(t, store.MemoryLesson, m.Kind)
	assert.Equal(t, "fix-bug", m.Skill)
	assert.Equal(t, store.CuratorSource(c.ID), m.Source)
	require.Len(t, m.Origins, 2)
	assert.Equal(t, store.ReviewSource(3, "ana"), m.Origins[0].Source)
	assert.Equal(t, "https://forgejo.test/acme/adder/pulls/3#c1", m.Origins[0].URL)
	assert.Equal(t, store.ReviewSource(4, "bo"), m.Origins[1].Source)
	assert.Equal(t, "https://forgejo.test/acme/adder/pulls/4#c2", m.Origins[1].URL)
}

// A note replaces the scope's live note on its server, which is retired and
// points at it; a note on a server with none is added.
func TestANoteReplacesTheLiveOne(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.putLinear()
	h.remember(&store.Memory{ID: "mem_note", Repo: repoID, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team."},
		&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Issues are triaged on Mondays."})
	c := h.readyCuration([]string{"mem_a"}, nil,
		store.CurationOp{Op: store.OpNote, Kind: store.MemorySource, Server: "linear", Topic: "linear",
			Content: "Linear holds the API team's issues: search them by label.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpNote, Kind: store.MemorySource, Server: "docs", Topic: "docs",
			Content: "Docs holds the handbook: search by page title.", Evidence: []string{"M1"}})

	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApplied, out.Status)
	linear := operation(t, out, "O1").New
	require.Len(t, linear, 1)
	notes, err := h.store.ListMemory(ctx, store.MemoryFilter{Repo: repoID, Exact: true, Kind: store.MemorySource, Server: "linear"})
	require.NoError(t, err)
	assert.Equal(t, linear, memoryIDsOf(notes), "one live note on linear")
	assert.Equal(t, "Linear holds the API team's issues: search them by label.", notes[0].Content)
	assert.Equal(t, store.CuratorSource(c.ID), notes[0].Source)
	old := h.memory("mem_note")
	assert.True(t, old.Retired())
	assert.Equal(t, linear[0], old.SupersededBy)
	docs, err := h.store.ListMemory(ctx, store.MemoryFilter{Repo: repoID, Exact: true, Kind: store.MemorySource, Server: "docs"})
	require.NoError(t, err)
	assert.Equal(t, operation(t, out, "O2").New, memoryIDsOf(docs))
}

const curateRejected = `
- purpose: curate
  turns:
    - tool_calls:
        - name: submit_curation
          input:
            summary: "Three changes."
            operations:
              - { op: rewrite, id: mem_a, topic: testing, content: "Run the tests with sh test.sh.", evidence: [F1] }
              - { op: for_people, flag: F1, text: "Say in the README how to run the tests.", evidence: [F1] }
              - { op: dismiss, flag: F2, reason: "The README covers it.", evidence: [F2] }
`

// A rejected proposal changes nothing: its flags stay open and its working
// set is not marked reviewed. Its operations are a person's no: the next
// pass that hands them in again proposes nothing.
func TestRejectKeepsItsFlagsOpen(t *testing.T) {
	h, reg := applyHarness(t, curateRejected)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Topic: "testing", Content: "Run the tests with make test."})
	f1 := h.teamFlag("flag_2", store.FlagAboutMemory, "mem_a", time.Now().Add(-time.Hour))
	f2 := h.teamFlag("flag_1", store.FlagAboutRepository, "README.md", time.Now().Add(-2*time.Hour))
	c, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	require.Len(t, h.curation(c.ID).Operations, 3, h.curation(c.ID).Note)

	_, err = h.engine.RejectCuration(ctx, c.ID, approver, "   ")
	require.ErrorIs(t, err, core.ErrRejected, "a reason is required")
	_, err = h.engine.RejectCuration(ctx, c.ID, approver, strings.Repeat("é", 601))
	require.ErrorIs(t, err, core.ErrRejected, "at most 600 characters")
	h.unchanged(h.curation(c.ID))

	out, err := h.engine.RejectCuration(ctx, c.ID, approver, strings.Repeat("é", 599)+"  ")
	require.NoError(t, err)
	assert.Equal(t, store.CurationRejected, out.Status)
	assert.Equal(t, strings.Repeat("é", 599), out.Reason)
	assert.Equal(t, approver, out.DecidedBy)
	assert.False(t, out.ClosedAt.IsZero())
	for _, f := range []*store.Flag{f1, f2} {
		got := h.flag(f.ID)
		assert.Equal(t, store.FlagOpen, got.Status, "a rejection leaves the flags open")
		assert.Equal(t, c.ID, got.ReadBy)
	}
	assert.True(t, h.memory("mem_a").ReviewedAt.IsZero(), "the working set is not marked reviewed")
	assert.False(t, h.memory("mem_a").Retired())
	entry, detail := h.auditDetail("knowledge.curate.reject")
	assert.Equal(t, approver, entry.Actor)
	assert.Equal(t, curateScope, entry.Target)
	assert.Equal(t, c.ID, detail["curation"])
	assert.NotContains(t, string(entry.Detail), "éé", "the reason is on the proposal, not in the audit")
	assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_proposals_total", map[string]string{"outcome": store.CurationRejected}))
	for _, op := range []string{"rewrite", "for_people", "dismiss"} {
		assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_operations_total", map[string]string{"op": op, "decision": "declined"}), op)
	}

	_, err = h.engine.RejectCuration(ctx, c.ID, approver, "Again.")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the proposal is rejected")
	_, err = h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the proposal is rejected")

	// The next pass hands in the same three operations.
	next, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	p := h.curation(next.ID)
	assert.Equal(t, store.CurationNothing, p.Status, p.Note)
	assert.Equal(t, 3, strings.Count(p.Note, "a person turned the same operation down in proposal "+c.ID), p.Note)
	assert.Equal(t, store.FlagOpen, h.flag(f1.ID).Status)
}

const curateTwoRetires = `
- purpose: curate
  turns:
    - tool_calls:
        - name: submit_curation
          input:
            summary: "Two memories are out of date."
            operations:
              - { op: retire, id: mem_old1, reason: "The staging server was shut down.", evidence: [M1] }
              - { op: retire, id: mem_old2, reason: "Releases are automated.", evidence: [M1] }
`

// An operation the approver did not choose is not proposed again by the
// next pass.
func TestADeclinedOperationIsNotProposedAgain(t *testing.T) {
	h, _ := applyHarness(t, curateTwoRetires)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_old1", Repo: repoID, Kind: store.MemoryFact, Content: "The staging server is staging-1."},
		&store.Memory{ID: "mem_old2", Repo: repoID, Kind: store.MemoryFact, Content: "Releases are cut by hand."})
	c, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	require.Len(t, h.curation(c.ID).Operations, 2, h.curation(c.ID).Note)
	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{Operations: []string{"O1"}})
	require.NoError(t, err)
	require.Equal(t, store.CurationPartlyApplied, out.Status)

	next, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	p := h.curation(next.ID)
	assert.Equal(t, store.CurationNothing, p.Status, p.Note)
	assert.Contains(t, p.Note, "operation 1 (retire): mem_old1 is retired")
	assert.Contains(t, p.Note, "operation 2 (retire): a person turned the same operation down in proposal "+c.ID)
	assert.False(t, h.memory("mem_old2").Retired())
}

// embedWatch is an embedder that records, at each call, the texts it was
// asked for and what the store held for the proposal at that moment.
type embedWatch struct {
	models.Gateway
	h        *harness
	curation string
	fail     bool

	mu     sync.Mutex
	texts  [][]string
	status []string
	rows   []int
}

func (w *embedWatch) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, err := w.h.store.GetCuration(ctx, w.curation)
	if err != nil {
		return nil, err
	}
	w.texts = append(w.texts, texts)
	w.status = append(w.status, c.Status)
	w.rows = append(w.rows, len(w.h.curated(w.curation)))
	if w.fail {
		return nil, errors.New("the provider answered 503")
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1, float32(i), 0}
	}
	return out, nil
}

// The new memories are embedded once they are stored, in one call; an
// embedder that fails leaves them found by text, and the proposal applied.
func TestEmbeddingsComeAfter(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failing %v", fail), func(t *testing.T) {
			h, _ := applyHarness(t, curateNothing)
			ctx := context.Background()
			h.putLinear()
			h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."})
			c := h.readyCuration([]string{"mem_a"}, nil,
				store.CurationOp{Op: store.OpRewrite, IDs: []string{"mem_a"}, Kind: store.MemoryFact, Content: "Run the tests with sh test.sh.",
					Evidence: []string{"M1"}},
				store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Content: "The changelog is CHANGES.md.", Evidence: []string{"M1"}},
				store.CurationOp{Op: store.OpNote, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team.",
					Evidence: []string{"M1"}})
			w := &embedWatch{Gateway: h.engine.Models, h: h, curation: c.ID, fail: fail}
			h.engine.Models = w

			out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
			require.NoError(t, err)
			assert.Equal(t, store.CurationApplied, out.Status)
			if fail {
				require.Len(t, w.texts, 3, "one call, then each memory alone")
				assert.Equal(t, [][]string{{"Run the tests with sh test.sh."}, {"The changelog is CHANGES.md."}}, w.texts[1:])
			} else {
				require.Len(t, w.texts, 1, "one call")
			}
			assert.Equal(t, []string{"Run the tests with sh test.sh.", "The changelog is CHANGES.md."}, w.texts[0],
				"the new contents a search can find: a note is never a hit")
			assert.Equal(t, store.CurationApplied, w.status[0], "asked after the store was written")
			assert.Equal(t, 3, w.rows[0], "the rows were there when it was asked")
			for _, id := range []string{"O1", "O2"} {
				m := h.memory(operation(t, out, id).New[0])
				if fail {
					assert.Empty(t, m.Embedding, id)
				} else {
					assert.Equal(t, []float32{1, float32(id[1] - '1'), 0}, m.Embedding, id)
				}
			}
			assert.Contains(t, h.searched("changelog"), operation(t, out, "O2").New[0], "found by text without an embedding")
		})
	}
}

// Memories left without an embedding (the embedder failed when they were
// written) are embedded at the knowledge loop's next tick, in one call,
// whether or not a curator runs: those an approval wrote and any other.
// A note on a source is never searched and is not embedded.
func TestEmbeddingsAreCaughtUp(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.putLinear()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."},
		&store.Memory{ID: "mem_saved", Repo: repoID, Kind: store.MemoryFact, Content: "Saved when the embedder was down."})
	c := h.readyCuration([]string{"mem_a"}, nil,
		store.CurationOp{Op: store.OpRewrite, IDs: []string{"mem_a"}, Kind: store.MemoryFact, Content: "Run the tests with sh test.sh.",
			Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpNote, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team.",
			Evidence: []string{"M1"}})
	w := &embedWatch{Gateway: h.engine.Models, h: h, curation: c.ID, fail: true}
	h.engine.Models = w
	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	written := operation(t, out, "O1").New[0]
	note := operation(t, out, "O2").New[0]
	assert.Empty(t, h.memory(written).Embedding)

	// The curator is off: the loop's tick embeds them all the same.
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{}, "test", "")
	require.NoError(t, err)
	require.Empty(t, h.engine.Config.CurateScopes())
	w.fail = false
	h.tick(time.Now())
	require.Len(t, w.texts, 2, "the approval's call, then one call at the tick")
	assert.ElementsMatch(t, []string{"Run the tests with sh test.sh.", "Saved when the embedder was down."}, w.texts[1])
	for _, id := range []string{written, "mem_saved"} {
		assert.NotEmpty(t, h.memory(id).Embedding, id)
	}
	assert.Empty(t, h.memory(note).Embedding, "a note is not embedded")
	assert.Empty(t, h.memory("mem_a").Embedding, "a retired memory is not embedded")

	h.tick(time.Now())
	assert.Len(t, w.texts, 2, "nothing left to embed: no call")
}

// dimsEmbedder answers every text with a vector of dims dimensions and
// records the texts of each call. A call that holds the text refuse fails,
// and with down every call fails.
type dimsEmbedder struct {
	models.Gateway
	dims   int
	refuse string
	down   bool

	mu    sync.Mutex
	calls [][]string
}

func (d *dimsEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, slices.Clone(texts))
	if d.down {
		return nil, errors.New("the provider answered 503: try again later")
	}
	if d.refuse != "" && slices.Contains(texts, d.refuse) {
		return nil, errors.New("the provider answered 400: a text is not accepted")
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, d.dims)
		out[i][0] = 1
	}
	return out, nil
}

// embedding wraps h's gateway in an embedder of dims dimensions, with the
// curator off, so that only the knowledge loop's catch-up embeds.
func (h *harness) embedding(dims int) *dimsEmbedder {
	h.t.Helper()
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{}, "test", "")
	require.NoError(h.t, err)
	d := &dimsEmbedder{Gateway: h.engine.Models, dims: dims}
	h.engine.Models = d
	return d
}

// After the embedder changed, the memories the one before embedded (another
// number of dimensions, which a vector search does not compare) are
// embedded again by the knowledge loop's catch-up, once an answer of the
// embedder gave its number of dimensions; those of that number are left
// alone. The gateway cannot say the number before a call.
func TestEmbeddingsOfAnotherEmbedderAreRedone(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	d := h.embedding(3)
	h.remember(
		&store.Memory{ID: "mem_old", Repo: repoID, Kind: store.MemoryFact, Content: "Embedded by the embedder before.", Embedding: []float32{1, 0}},
		&store.Memory{ID: "mem_now", Repo: repoID, Kind: store.MemoryFact, Content: "Embedded by this one.", Embedding: []float32{0, 0, 1}})
	h.tick(time.Now())
	assert.Empty(t, d.calls, "no answer seen yet, and every memory has an embedding: no call")

	h.remember(&store.Memory{ID: "mem_new", Repo: repoID, Kind: store.MemoryFact, Content: "Saved when the embedder was down."})
	h.tick(time.Now())
	require.Len(t, d.calls, 1)
	assert.Equal(t, []string{"Saved when the embedder was down."}, d.calls[0])
	assert.Len(t, h.memory("mem_new").Embedding, 3)

	h.tick(time.Now())
	require.Len(t, d.calls, 2, "that answer had 3 dimensions: the memory of 2 is next")
	assert.Equal(t, []string{"Embedded by the embedder before."}, d.calls[1])
	assert.Len(t, h.memory("mem_old").Embedding, 3)
	assert.Equal(t, []float32{0, 0, 1}, h.memory("mem_now").Embedding, "one of the embedder's own dimension is not embedded again")

	h.tick(time.Now())
	assert.Len(t, d.calls, 2, "nothing left to embed: no call")
}

// A memory the embedder always refuses keeps no other from its embedding:
// when the catch-up's call fails, each memory is embedded alone within the
// same deadline, and the refused one is warned about by its ID, never by
// its text. At the next tick it is the only one left.
func TestARefusedMemoryLeavesTheOthersEmbedded(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	d := h.embedding(3)
	const refused = "A text the embedder refuses."
	d.refuse = refused
	logs := &syncBuffer{}
	h.engine.Log = slog.New(slog.NewTextHandler(logs, nil))
	at := time.Now().Add(-time.Hour)
	h.remember(
		&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test.", CreatedAt: at},
		&store.Memory{ID: "mem_refused", Repo: repoID, Kind: store.MemoryFact, Content: refused, CreatedAt: at.Add(time.Minute)},
		&store.Memory{ID: "mem_b", Repo: repoID, Kind: store.MemoryFact, Content: "The changelog is CHANGES.md.", CreatedAt: at.Add(2 * time.Minute)})

	h.tick(time.Now())
	require.Len(t, d.calls, 4, "the batch, then each memory alone")
	assert.Len(t, d.calls[0], 3)
	assert.Equal(t, [][]string{{"The changelog is CHANGES.md."}, {refused}, {"Run the tests with make test."}}, d.calls[1:])
	assert.Len(t, h.memory("mem_a").Embedding, 3)
	assert.Len(t, h.memory("mem_b").Embedding, 3)
	assert.Empty(t, h.memory("mem_refused").Embedding)
	left := leftLines(logs.String())
	require.Len(t, left, 1, "one line names what the pass left out")
	assert.Contains(t, left[0], "memories=1")
	assert.Contains(t, left[0], "ids=[mem_refused]")
	assert.NotContains(t, logs.String(), "embedder refuses", "a memory's text is never logged")

	h.tick(time.Now())
	require.Len(t, d.calls, 5, "the refused one alone: one call")
	assert.Equal(t, []string{refused}, d.calls[4])
	assert.Empty(t, h.memory("mem_refused").Embedding)
}

// leftLines are the log lines of the memories a pass left without an
// embedding.
func leftLines(logs string) []string {
	var out []string
	for line := range strings.Lines(logs) {
		if strings.Contains(line, "left without an embedding") {
			out = append(out, line)
		}
	}
	return out
}

// An embedder that is not answering (down, rate limited, a refused key)
// costs a tick its call of every memory and three single calls, not one
// call per memory: after three failures in a row the pass stops, and one
// Warn line names the memories it left, by their IDs, never their text.
func TestAnEmbedderThatDoesNotAnswerCostsThreeSingleCalls(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	d := h.embedding(3)
	d.down = true
	logs := &syncBuffer{}
	h.engine.Log = slog.New(slog.NewTextHandler(logs, nil))
	at := time.Now().Add(-time.Hour)
	var ids []string
	for i := range 6 {
		id := fmt.Sprintf("mem_%d", i)
		ids = append(ids, id)
		h.remember(&store.Memory{ID: id, Repo: repoID, Kind: store.MemoryFact,
			Content: fmt.Sprintf("Secret-free text number %d.", i), CreatedAt: at.Add(time.Duration(i) * time.Minute)})
	}

	h.tick(time.Now())
	require.Len(t, d.calls, 4, "the call of all six, then three alone")
	assert.Len(t, d.calls[0], 6)
	for _, c := range d.calls[1:] {
		assert.Len(t, c, 1)
	}
	for _, id := range ids {
		assert.Empty(t, h.memory(id).Embedding, id)
	}
	left := leftLines(logs.String())
	require.Len(t, left, 1, "one line, not one per memory")
	assert.Contains(t, left[0], "level=WARN")
	assert.Contains(t, left[0], "memories=6")
	for _, id := range ids {
		assert.Contains(t, left[0], id)
	}
	assert.Contains(t, left[0], "503")
	assert.NotContains(t, logs.String(), "Secret-free text", "a memory's text is never logged")
	warns := strings.Count(logs.String(), "level=WARN")
	assert.Equal(t, 2, warns, "the call of all of them, then the line of those left: %s", logs.String())
}

// A person dismisses an open flag, with their reason; a flag that is not
// open is refused.
func TestDismissFlag(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	f := h.teamFlag("flag_2", store.FlagAboutRepository, "README.md", time.Now())
	other := h.teamFlag("flag_1", store.FlagAboutRepository, "AGENTS.md", time.Now())
	// The curator's switch is the curator's: a person still decides flags.
	off := false
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: &off}},
		"test", "")
	require.NoError(t, err)

	for _, reason := range []string{"", "  ", strings.Repeat("x", 601)} {
		_, err = h.engine.DismissFlag(ctx, other.ID, approver, reason)
		require.ErrorIs(t, err, core.ErrRejected, "%q", reason)
	}
	_, err = h.engine.DismissFlag(ctx, other.ID, "", "Covered.")
	require.ErrorIs(t, err, core.ErrRejected, "someone dismisses it")
	assert.Equal(t, store.FlagOpen, h.flag(other.ID).Status)

	got, err := h.engine.DismissFlag(ctx, f.ID, approver, "  The README says it.  ")
	require.NoError(t, err)
	assert.Equal(t, store.FlagDismissed, got.Status)
	assert.Equal(t, approver, got.DismissedBy)
	assert.Equal(t, "The README says it.", got.Reason)
	assert.Equal(t, got, h.flag(f.ID))
	assert.False(t, got.DecidedAt.IsZero())

	entry, detail := h.auditDetail("knowledge.flag.dismiss")
	assert.Equal(t, approver, entry.Actor)
	assert.Equal(t, f.ID, entry.Target)
	assert.Equal(t, curateScope, detail["scope"])
	for _, text := range []string{"README", "What the flag"} {
		assert.NotContains(t, string(entry.Detail), text, "no text")
	}

	_, err = h.engine.DismissFlag(ctx, f.ID, approver, "Again.")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the flag is dismissed")
	_, err = h.engine.DismissFlag(ctx, "flag_missing", approver, "Covered.")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// A retired team memory can be restored; a personal one, a live one, and a
// note whose server has a live note cannot.
func TestRestoreMemory(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(
		&store.Memory{ID: "mem_old", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."},
		&store.Memory{ID: "mem_new", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with sh test.sh."},
		&store.Memory{ID: "mem_mine", Repo: repoID, Person: "email:" + approver, Content: "I like short answers."},
		&store.Memory{ID: "mem_note_old", Repo: repoID, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team."})
	require.NoError(t, h.store.RetireMemory(ctx, "mem_old", "mem_new"))
	require.NoError(t, h.store.RetireMemory(ctx, "mem_mine", ""))
	require.NoError(t, h.store.RetireMemory(ctx, "mem_note_old", "mem_note_new"))
	h.remember(&store.Memory{ID: "mem_note_new", Repo: repoID, Kind: store.MemorySource, Server: "linear", Content: "Linear: team API."})
	// The curator's switch is the curator's: a person still restores.
	off := false
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: &off}},
		"test", "")
	require.NoError(t, err)

	got, err := h.engine.RestoreMemory(ctx, "mem_old", approver)
	require.NoError(t, err)
	assert.False(t, got.Retired())
	assert.Empty(t, got.SupersededBy)
	assert.Contains(t, h.searched("make test"), "mem_old", "search finds it again")
	entry, detail := h.auditDetail("memory.restore")
	assert.Equal(t, approver, entry.Actor)
	assert.Equal(t, "mem_old", entry.Target)
	assert.Equal(t, "mem_new", detail["superseded_by"])
	assert.NotContains(t, string(entry.Detail), "make test", "no text")

	_, err = h.engine.RestoreMemory(ctx, "mem_old", approver)
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Contains(t, err.Error(), "mem_old is not retired")
	_, err = h.engine.RestoreMemory(ctx, "mem_mine", approver)
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "personal")
	assert.True(t, h.memory("mem_mine").Retired())
	_, err = h.engine.RestoreMemory(ctx, "mem_note_old", approver)
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Contains(t, err.Error(), "linear")
	assert.True(t, h.memory("mem_note_old").Retired())
	_, err = h.engine.RestoreMemory(ctx, "mem_missing", approver)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// restoreRacing runs before(call, id) ahead of each RestoreMemory it passes
// on.
type restoreRacing struct {
	store.Store
	before func(call int, id string)
	calls  int
}

func (s *restoreRacing) RestoreMemory(ctx context.Context, id string, retiredAt time.Time, supersededBy string) error {
	s.calls++
	s.before(s.calls, id)
	return s.Store.RestoreMemory(ctx, id, retiredAt, supersededBy)
}

// Two restores of one memory at once: the one that reaches the store second
// finds the memory live and is a conflict, changes nothing and audits
// nothing, so the restore is audited once. A note on a server that lost the
// same race says so, not that its server has another live note.
func TestARestoreThatLosesARaceIsAConflict(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_old", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."},
		&store.Memory{ID: "mem_note", Repo: repoID, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team."})
	require.NoError(t, h.store.RetireMemory(ctx, "mem_old", ""))
	require.NoError(t, h.store.RetireMemory(ctx, "mem_note", ""))
	racing := &restoreRacing{Store: h.engine.Store}
	racing.before = func(call int, id string) {
		if call%2 == 1 {
			// Another restore read the memory retired too, and reaches the
			// store first.
			_, err := h.engine.RestoreMemory(ctx, id, "someone-else@acme.test")
			require.NoError(t, err)
		}
	}
	h.engine.Store = racing

	for _, id := range []string{"mem_old", "mem_note"} {
		_, err := h.engine.RestoreMemory(ctx, id, approver)
		require.ErrorIs(t, err, store.ErrConflict, id)
		assert.Equal(t, "store: conflict: "+id+" is not retired: another restore made it live first", err.Error())
		assert.False(t, h.memory(id).Retired(), "the restore that won stands")
	}
	entries, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "memory.restore"})
	require.NoError(t, err)
	require.Len(t, entries, 2, "one entry per memory, the winner's")
	for _, entry := range entries {
		assert.Equal(t, "someone-else@acme.test", entry.Actor)
	}
}

// A restore that read one retirement, and reaches the store after another
// restore and a new retirement of that memory, is a conflict: it does not
// undo the retirement it never saw, and audits nothing.
func TestARestoreDoesNotUndoARetirementItDidNotRead(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_old", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."})
	require.NoError(t, h.store.RetireMemory(ctx, "mem_old", ""))
	racing := &restoreRacing{Store: h.engine.Store}
	racing.before = func(call int, id string) {
		if call == 1 {
			_, err := h.engine.RestoreMemory(ctx, id, "someone-else@acme.test")
			require.NoError(t, err)
			require.NoError(t, h.store.RetireMemory(ctx, id, "mem_newer"))
		}
	}
	h.engine.Store = racing

	_, err := h.engine.RestoreMemory(ctx, "mem_old", approver)
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Equal(t, "store: conflict: mem_old was restored and retired again since it was read: look at it again", err.Error())
	got := h.memory("mem_old")
	assert.True(t, got.Retired(), "the newer retirement stands")
	assert.Equal(t, "mem_newer", got.SupersededBy)
	entries, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "memory.restore"})
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the restore that changed the memory")
	assert.Equal(t, "someone-else@acme.test", entries[0].Actor)
}

// A proposal is approved only while the curator still runs for its scope:
// one written before the curator was turned off, or before its repository
// was disabled or removed, changes nothing (it expires in time). It can
// still be rejected.
func TestApprovalRefusedWhereTheCuratorNoLongerRuns(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope string
		stop  func(h *harness)
		want  string
	}{
		{"the curator turned off", curateScope, func(h *harness) {
			off := false
			_, err := h.cfg.Put(context.Background(), store.RepoScope(repoID), config.ObjKnowledge,
				config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: &off}}, "test", "")
			require.NoError(h.t, err)
		}, "the curator is turned off for " + curateScope},
		{"the organization's curator turned off", store.ScopeOrg, func(h *harness) {
			off := false
			_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjKnowledge,
				config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: &off}}, "test", "")
			require.NoError(h.t, err)
		}, "the curator is turned off for org"},
		{"the repository disabled", curateScope, func(h *harness) {
			_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjRepos,
				config.Repos{Repos: map[string]config.RepoEntry{repoID: {Enabled: false}}}, "test", "")
			require.NoError(h.t, err)
		}, "repository " + repoID + " is not enabled"},
		{"the repository removed", curateScope, func(h *harness) {
			_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjRepos, config.Repos{}, "test", "")
			require.NoError(h.t, err)
		}, "repository " + repoID + " is not enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := applyHarness(t, curateNothing)
			ctx := context.Background()
			repo := ""
			if tc.scope != store.ScopeOrg {
				repo = repoID
			}
			h.remember(&store.Memory{ID: "mem_a", Repo: repo, Kind: store.MemoryFact, Content: "Run the tests with make test."})
			c := &store.Curation{Scope: tc.scope, Status: store.CurationReady, Why: "manual", WorkingSet: []string{"mem_a"},
				Operations: []store.CurationOp{{ID: "O1", Op: store.OpRetire, IDs: []string{"mem_a"}, Reason: "Old.", Evidence: []string{"M1"}}}}
			require.NoError(t, h.store.PutCuration(ctx, c))
			tc.stop(h)

			_, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
			require.ErrorIs(t, err, core.ErrRejected)
			assert.Contains(t, err.Error(), tc.want)
			got := h.curation(c.ID)
			assert.Equal(t, store.CurationReady, got.Status)
			assert.False(t, h.memory("mem_a").Retired())

			out, err := h.engine.RejectCuration(ctx, c.ID, approver, "Not any more.")
			require.NoError(t, err, "a proposal can still be rejected")
			assert.Equal(t, store.CurationRejected, out.Status)
		})
	}
}

// What an approval must name, and the proposals it takes.
func TestApprovalRefusals(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."})
	retire := store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_a"}, Reason: "Old.", Evidence: []string{"M1"}}
	c := h.readyCuration([]string{"mem_a"}, nil, retire)
	for _, tc := range []struct {
		name string
		by   string
		sel  core.CurationSelection
		want string
	}{
		{"nothing chosen", approver, core.CurationSelection{}, "choose the operations to approve, or approve all"},
		{"an operation the proposal does not have", approver, core.CurationSelection{Operations: []string{"O1", "O7"}},
			"the proposal has no operation O7"},
		{"nobody", "", core.CurationSelection{All: true}, "an approval names the person who makes it"},
	} {
		_, err := h.engine.ApproveCuration(ctx, c.ID, tc.by, tc.sel)
		require.ErrorIs(t, err, core.ErrRejected, tc.name)
		assert.Contains(t, err.Error(), tc.want, tc.name)
		h.unchanged(c)
	}
	_, err := h.engine.ApproveCuration(ctx, "cur_missing", approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, store.ErrNotFound)

	// In git mode a choice without a file operation needs no pull request:
	// its retire applies now, superseded by the file it names, which must
	// be in the directory the approval leaves.
	c.Git, c.BaseFiles = true, map[string]string{"testing.md": "Run the tests with make test.\n"}
	c.Operations[0].Path = "gone.md"
	require.NoError(t, h.store.PutCuration(ctx, c))
	_, err = h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Contains(t, err.Error(), "O1: the file gone.md it was folded into is not written by the operations approved")
	h.unchanged(c)
	c.Operations[0].Path = "testing.md"
	require.NoError(t, h.store.PutCuration(ctx, c))
	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApplied, out.Status)
	assert.Nil(t, out.PullRequest)
	assert.Equal(t, store.SupersededGit+"testing.md", h.memory("mem_a").SupersededBy)
	_, err = h.engine.RejectCuration(ctx, c.ID, approver, "Not now.")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the proposal is applied, not ready")

	proposing := &store.Curation{Scope: curateScope, Status: store.CurationProposing, Why: "manual"}
	require.NoError(t, h.store.PutCuration(ctx, proposing))
	_, err = h.engine.ApproveCuration(ctx, proposing.ID, approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the proposal is proposing, not ready")
	_, err = h.engine.RejectCuration(ctx, proposing.ID, approver, "Not now.")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the proposal is proposing, not ready")
}

// racingStore runs before just before each ApplyCuration, with the number
// of the call: what someone else does between an approval's reading and its
// writing.
type racingStore struct {
	store.Store
	before func(call int)
	calls  int
}

func (s *racingStore) ApplyCuration(ctx context.Context, a store.CurationApply) (*store.Curation, error) {
	s.calls++
	s.before(s.calls)
	return s.Store.ApplyCuration(ctx, a)
}

// When the store refuses the write because something changed after the
// approval read it, the approval reads the proposal again and decides
// again on what is there: a memory retired in between is declined with its
// note; a proposal someone else decided in between is a conflict.
func TestAnApprovalDecidesAgainAfterAConflict(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_x", Repo: repoID, Kind: store.MemoryFact, Content: "Releases are cut by hand."},
		&store.Memory{ID: "mem_y", Repo: repoID, Kind: store.MemoryFact, Content: "Hotfixes need a second reviewer."})
	c := h.readyCuration([]string{"mem_x", "mem_y"}, nil,
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Content: "Releases are cut on Tuesdays.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_x"}, Reason: "Releases are automated now.", Evidence: []string{"M1"}})
	racing := &racingStore{Store: h.engine.Store, before: func(call int) {
		if call == 1 {
			require.NoError(t, h.store.RetireMemory(ctx, "mem_x", ""))
		}
	}}
	h.engine.Store = racing

	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	assert.Equal(t, 2, racing.calls, "written again after the conflict")
	assert.Equal(t, store.CurationPartlyApplied, out.Status)
	assert.Equal(t, store.OpApplied, operation(t, out, "O1").Decision)
	retire := operation(t, out, "O2")
	assert.Equal(t, store.OpDeclined, retire.Decision)
	assert.Equal(t, "mem_x was retired since the proposal was written", retire.Note)
	assert.Len(t, h.curated(c.ID), 1, "the add is written once")

	// Decided by someone else in between, on another server: on this one
	// the rejection would wait for the approval.
	c2 := h.readyCuration([]string{"mem_y"}, nil,
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_y"}, Reason: "Not true any more.", Evidence: []string{"M1"}})
	other := &core.Engine{Store: h.store, Config: h.cfg, Skills: h.engine.Skills, Forges: h.engine.Forges, Log: slog.New(slog.DiscardHandler)}
	racing = &racingStore{Store: h.store, before: func(call int) {
		if call == 1 {
			_, err := other.RejectCuration(ctx, c2.ID, "bo@acme.test", "Hotfixes still need one.")
			require.NoError(t, err)
		}
	}}
	h.engine.Store = racing
	_, err = h.engine.ApproveCuration(ctx, c2.ID, approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Contains(t, err.Error(), "the proposal was decided in the meantime: it is rejected")
	assert.Equal(t, 1, racing.calls)
	got := h.curation(c2.ID)
	assert.Equal(t, store.CurationRejected, got.Status)
	assert.Equal(t, "bo@acme.test", got.DecidedBy)
	assert.False(t, h.memory("mem_y").Retired())

	// Changed again before the second write: the person is told to approve
	// again, and nothing is applied.
	h.remember(&store.Memory{ID: "mem_p", Repo: repoID, Kind: store.MemoryFact, Content: "Deploys are on Fridays."},
		&store.Memory{ID: "mem_q", Repo: repoID, Kind: store.MemoryFact, Content: "Deploys need a ticket."},
		&store.Memory{ID: "mem_r", Repo: repoID, Kind: store.MemoryFact, Content: "Deploys are announced in #ops."})
	c3 := h.readyCuration([]string{"mem_p", "mem_q", "mem_r"}, nil,
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_p"}, Reason: "Any day now.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_q"}, Reason: "No tickets now.", Evidence: []string{"M2"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_r"}, Reason: "No announcements now.", Evidence: []string{"M3"}})
	racing = &racingStore{Store: h.store, before: func(call int) {
		require.NoError(t, h.store.RetireMemory(ctx, []string{"", "mem_p", "mem_q"}[call], ""))
	}}
	h.engine.Store = racing
	_, err = h.engine.ApproveCuration(ctx, c3.ID, approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Equal(t, "store: conflict: the proposal or its memories changed again while it was being approved: approve it again", err.Error())
	assert.Equal(t, 2, racing.calls)
	h.unchanged(c3)
	assert.False(t, h.memory("mem_r").Retired())

	// The proposal itself written again before the second write, its
	// memories as they were: the same words hold, and nothing is applied.
	// The scope has one open proposal at a time: c3 goes first.
	_, err = other.RejectCuration(ctx, c3.ID, "bo@acme.test", "Not now.")
	require.NoError(t, err)
	h.remember(&store.Memory{ID: "mem_s", Repo: repoID, Kind: store.MemoryFact, Content: "Builds run on Jenkins."},
		&store.Memory{ID: "mem_t", Repo: repoID, Kind: store.MemoryFact, Content: "Builds take an hour."})
	c4 := h.readyCuration([]string{"mem_s", "mem_t"}, nil,
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_s"}, Reason: "Builds moved.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_t"}, Reason: "Builds are fast now.", Evidence: []string{"M2"}})
	racing = &racingStore{Store: h.store, before: func(call int) {
		switch call {
		case 1:
			require.NoError(t, h.store.RetireMemory(ctx, "mem_s", ""))
		case 2:
			stored := h.curation(c4.ID)
			stored.Note = "Written again by another server."
			require.NoError(t, h.store.PutCuration(ctx, stored))
		}
	}}
	h.engine.Store = racing
	_, err = h.engine.ApproveCuration(ctx, c4.ID, approver, core.CurationSelection{All: true})
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Equal(t, "store: conflict: the proposal or its memories changed again while it was being approved: approve it again", err.Error())
	assert.Equal(t, 2, racing.calls)
	assert.Equal(t, store.CurationReady, h.curation(c4.ID).Status)
	assert.False(t, h.memory("mem_t").Retired())
}

const curateNoteAndAdd = `
- purpose: curate
  turns:
    - tool_calls:
        - name: submit_curation
          input:
            summary: "A note on Linear, and where the changelog is."
            operations:
              - { op: note, server: linear, topic: linear, content: "Linear holds the API team's issues: search them by label.", evidence: [M1] }
              - { op: add, topic: changelog, content: "The changelog is CHANGES.md.", evidence: [M1] }
`

// An operation declined because what it named changed (here a server that
// left settings/mcp) is not a person's no: once the server is back, the
// next pass that hands in the same note keeps it. An operation the person
// did not choose stays turned down (TestADeclinedOperationIsNotProposedAgain).
func TestAStaleDeclineIsNotAPersonsNo(t *testing.T) {
	h, _ := applyHarness(t, curateNoteAndAdd)
	ctx := context.Background()
	h.putLinear()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Issues are triaged on Mondays."})
	c, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	require.Len(t, h.curation(c.ID).Operations, 2, h.curation(c.ID).Note)

	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"docs": {URL: "https://mcp.docs.test/mcp", Tools: []string{"search"}},
	}}, "test", "")
	require.NoError(t, err)
	out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
	require.NoError(t, err)
	note := operation(t, out, "O1")
	require.Equal(t, store.OpDeclined, note.Decision)
	require.Equal(t, "the MCP server linear is no longer in settings/mcp", note.Note)

	h.putLinear()
	next, _, err := h.engine.StartCuration(ctx, curateScope, "dashboard", store.Actor{ID: approver, Trusted: true})
	require.NoError(t, err)
	h.drain()
	p := h.curation(next.ID)
	require.Equal(t, store.CurationReady, p.Status, p.Note)
	assert.NotContains(t, p.Note, "turned the same operation down")
	assert.True(t, slices.ContainsFunc(p.Operations, func(op store.CurationOp) bool {
		return op.Op == store.OpNote && op.Server == "linear"
	}), "the note is proposed again")
}

// hangingEmbedder answers no embedding until its context ends.
type hangingEmbedder struct {
	models.Gateway
	deadline time.Duration
}

func (g *hangingEmbedder) Embed(ctx context.Context, _ []string) ([][]float32, error) {
	if d, ok := ctx.Deadline(); ok {
		g.deadline = time.Until(d)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// The embedding after an approval has a deadline: an embedder that never
// answers does not hold the approval, which is applied, its memories found
// by their words.
func TestAnEmbedderThatHangsDoesNotHoldTheApproval(t *testing.T) {
	h, _ := applyHarness(t, curateNothing)
	ctx := context.Background()
	h.remember(&store.Memory{ID: "mem_a", Repo: repoID, Kind: store.MemoryFact, Content: "Run the tests with make test."})
	c := h.readyCuration([]string{"mem_a"}, nil,
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Content: "The changelog is CHANGES.md.", Evidence: []string{"M1"}})
	assert.Equal(t, 30*time.Second, h.engine.CurateEmbedTimeout(), "the deadline a server runs with")
	h.engine.SetCurateEmbedTimeout(50 * time.Millisecond)
	g := &hangingEmbedder{Gateway: h.engine.Models}
	h.engine.Models = g

	type result struct {
		c   *store.Curation
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := h.engine.ApproveCuration(ctx, c.ID, approver, core.CurationSelection{All: true})
		done <- result{out, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the approval waited for an embedder that never answers")
	}
	require.NoError(t, r.err)
	assert.Equal(t, store.CurationApplied, r.c.Status)
	assert.Positive(t, g.deadline)
	assert.LessOrEqual(t, g.deadline, 50*time.Millisecond)
	m := h.memory(operation(t, r.c, "O1").New[0])
	assert.Empty(t, m.Embedding)
	h.engine.Models = g.Gateway
	assert.Contains(t, h.searched("changelog"), m.ID)
}
