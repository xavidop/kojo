package core_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestPersonKey(t *testing.T) {
	ms := config.MemorySettings{Identities: []config.Identity{
		{Email: "Ana@Acme.test", Logins: []string{"github:Ana", "slack:U02ANA", "token:ana-laptop"}},
	}}
	for _, tt := range []struct {
		name    string
		surface string
		actor   store.Actor
		want    string
	}{
		{"an email is the person", "slack", store.Actor{ID: "ana@acme.test", Email: "Ana@Acme.test"}, "email:ana@acme.test"},
		{"the dashboard has the email too", "dashboard", store.Actor{ID: "ana@acme.test", Email: "ana@acme.test"}, "email:ana@acme.test"},
		{"a linked forge login is that person", "github", store.Actor{ID: "ana"}, "email:ana@acme.test"},
		{"whatever its case", "github", store.Actor{ID: "ANA"}, "email:ana@acme.test"},
		{"a linked chat user", "slack", store.Actor{ID: "U02ANA"}, "email:ana@acme.test"},
		{"a linked API token", "cli", store.Actor{ID: "token:ana-laptop"}, "email:ana@acme.test"},
		{"the same login on another forge is someone else", "gitlab", store.Actor{ID: "ana"}, "gitlab:ana"},
		{"an unlinked login is a person of its own", "github", store.Actor{ID: "bo"}, "github:bo"},
		{"an unlinked token", "mcp", store.Actor{ID: "token:ci"}, "token:ci"},
		{"nobody", "github", store.Actor{}, ""},
	} {
		assert.Equal(t, tt.want, core.PersonKey(ms, tt.surface, tt.actor), tt.name)
	}
	// A login never becomes another person's email by being written like one.
	assert.Equal(t, "github:ana@acme.test", core.PersonKey(config.MemorySettings{}, "github", store.Actor{ID: "ana@acme.test"}))
}

// The orchestrator answers by what is in its prompt: the first recording is
// only chosen when Ana's saved preference is there.
const personalRecordings = `
- purpose: orchestrator
  match: "keep pull requests under 200 lines"
  turns:
    - text: "I will keep it under 200 lines, as you prefer."
- purpose: orchestrator
  match: "remember that"
  turns:
    - tool_calls:
        - { name: memory_save, input: { topic: reviews, content: "Reviews in the morning: keep pull requests under 200 lines." } }
    - text: "Noted."
- purpose: orchestrator
  turns:
    - text: "I can triage issues and fix bugs."
`

func personal(t *testing.T, h *harness, person string) []store.Memory {
	t.Helper()
	list, err := h.store.ListMemory(context.Background(), store.MemoryFilter{Person: person, PersonOnly: true})
	require.NoError(t, err)
	return list
}

// A person tells kōjō something about themselves in chat. It is saved as
// theirs, their next requests get it on every surface kōjō knows them on,
// and nobody else's request does.
func TestPersonalMemoryFollowsThePersonAndNobodyElse(t *testing.T) {
	f, repo := newForge(t)
	issue := f.AddIssue(repo, forge.Issue{Title: "what can you do", Body: "?", Author: "ana"})
	slack := &fakeChat{}
	h := newHarness(t, personalRecordings, map[string]forge.Forge{"forgejo": f}, map[string]chat.Adapter{"slack": slack})
	enableRepo(t, h, config.RepoEntry{})
	ctx := context.Background()
	// Ana is only a viewer: her requests are answered read-only, and she may
	// still keep a memory of her own.
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{
		"ana@acme.test": {config.RoleViewer}, "root@acme.test": {config.RoleAdmin}}}, "test", "")
	require.NoError(t, err)
	const ana = "email:ana@acme.test"

	say := func(id, user, email, text string) *store.Session {
		t.Helper()
		before, err := h.store.ListSessions(ctx, store.SessionFilter{})
		require.NoError(t, err)
		require.NoError(t, h.engine.OnMessage(ctx, chat.Incoming{Thread: chat.Thread{Surface: "slack", Channel: "D" + user}, MessageID: id,
			UserID: user, UserEmail: email, Text: text, Direct: true}))
		h.drain()
		after, err := h.store.ListSessions(ctx, store.SessionFilter{})
		require.NoError(t, err)
		require.Len(t, after, len(before)+1)
		ses := h.session(after[0].ID)
		require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
		return ses
	}

	first := say("1.1", "U02ANA", "ana@acme.test", "remember that I review in the morning and like small pull requests")
	assert.False(t, first.Request.Actor.Trusted)
	assert.Equal(t, "Noted.", first.Result.Summary)
	mine := personal(t, h, ana)
	require.Len(t, mine, 1, "the orchestrator saved it for the person who asked")
	assert.Equal(t, ana, mine[0].Person)
	assert.Empty(t, mine[0].Repo, "a personal memory follows the person, not the repository")
	assert.Equal(t, "session:"+first.ID, mine[0].Source)
	team, err := h.store.ListMemory(ctx, store.MemoryFilter{})
	require.NoError(t, err)
	assert.Empty(t, team, "nothing went to team memory")
	saves, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "memory.save", SessionID: first.ID})
	require.NoError(t, err)
	require.Len(t, saves, 1)
	assert.Contains(t, string(saves[0].Detail), `"scope":"personal"`)

	// Her next request starts with it.
	second := say("1.2", "U02ANA", "ana@acme.test", "what can you do")
	assert.Equal(t, "I will keep it under 200 lines, as you prefer.", second.Result.Summary)
	// Someone else's does not, with or without an email.
	assert.Equal(t, "I can triage issues and fix bugs.", say("2.1", "U03BO", "bo@acme.test", "what can you do").Result.Summary)
	assert.Equal(t, "I can triage issues and fix bugs.", say("3.1", "U04CY", "", "what can you do").Result.Summary)

	// On the forge she is "ana": a login kōjō cannot tie to her email, so a
	// mention from it does not get her memory...
	mention := func(delivery string) *store.Session {
		t.Helper()
		require.NoError(t, h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventMention, Repo: repo, Actor: "ana", Number: issue,
			Title: "what can you do", Text: "@kojo-bot what can you do", DeliveryID: delivery}))
		h.drain()
		list, err := h.store.ListSessions(ctx, store.SessionFilter{})
		require.NoError(t, err)
		ses := h.session(list[0].ID)
		require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
		return ses
	}
	assert.Equal(t, "I can triage issues and fix bugs.", mention("m-1").Result.Summary)
	// ...until an admin links the login to her email.
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjMemory, config.MemorySettings{
		Identities: []config.Identity{{Email: "ana@acme.test", Logins: []string{"forgejo:ana"}}}}, "root@acme.test", "")
	require.NoError(t, err)
	assert.Equal(t, "I will keep it under 200 lines, as you prefer.", mention("m-2").Result.Summary)

	// With per-person memory turned off nobody's is read or written.
	off := false
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjMemory, config.MemorySettings{Personal: &off}, "root@acme.test", "")
	require.NoError(t, err)
	assert.Equal(t, "I can triage issues and fix bugs.", say("1.3", "U02ANA", "ana@acme.test", "what can you do").Result.Summary)
	say("1.4", "U02ANA", "ana@acme.test", "remember that I also like tabs")
	assert.Len(t, personal(t, h, ana), 1, "the save was refused; what was stored stays")
}

// A lesson the curator merged from review lessons has the curator as its
// source and the reviews in its origins. It is still a lesson of its skill:
// the skill's next run is given it inside the lessons fence, and the lesson
// it replaced is given to nobody.
func TestACuratedLessonStillOpensItsSkillsRuns(t *testing.T) {
	f, repo := newForge(t)
	issue := f.AddIssue(repo, forge.Issue{Title: "add returns the wrong sum", Body: "2 + 3 gives -1", Author: "ana"})
	h := newHarness(t, flowRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	ctx := context.Background()
	at := time.Now().UTC().Add(-72 * time.Hour)
	replaced := &store.Memory{Repo: repoID, Kind: store.MemoryLesson, Skill: "fix-add", Topic: "testing", Source: store.ReviewSource(3, "ana"),
		URL: "https://forge.test/acme/adder/pulls/3#c1", Content: "Look at what test.sh exits with, not at what it prints.", CreatedAt: at}
	require.NoError(t, h.store.AddMemory(ctx, replaced))
	curated := &store.Memory{Repo: repoID, Kind: store.MemoryLesson, Skill: "fix-add", Topic: "testing", Source: store.CuratorSource("cur_1"),
		Content: "Run sh test.sh and judge the change by its exit status before finishing.",
		Origins: []store.MemoryOrigin{{Source: replaced.Source, URL: replaced.URL, At: at}}}
	require.NoError(t, h.store.AddMemory(ctx, curated))
	require.NoError(t, h.store.RetireMemory(ctx, replaced.ID, curated.ID))
	w := watch(h)

	require.NoError(t, h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventMention, Repo: repo, Actor: "ana", Number: issue,
		Title: "add returns the wrong sum", Text: "@kojo-bot fix this", DeliveryID: "d-1"}))
	h.drain()

	reqs := w.requests("subagent:fix-add")
	require.NotEmpty(t, reqs)
	inside, outside := splitFence(t, reqs[0].System, "lessons")
	assert.Contains(t, inside, curated.Content, "the curated lesson is one of the skill's lessons")
	assert.NotContains(t, outside, curated.Content, "and nowhere else in the prompt")
	assert.NotContains(t, reqs[0].System, replaced.Content, "the lesson it replaced is retired")
}

// Each memory_search hit carries the memory's ID, so a flag can name it, and
// its kind when it has one. A personal memory's hit carries its ID too.
func TestMemorySearchHitsCarryIDs(t *testing.T) {
	f, repo := newForge(t)
	issue := f.AddIssue(repo, forge.Issue{Title: "what do we know", Body: "?", Author: "ana"})
	h := newHarness(t, `
- purpose: orchestrator
  turns:
    - tool_calls:
        - { name: memory_search, input: { query: "release" } }
    - text: "Searched."
`, map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	ctx := context.Background()
	fact := &store.Memory{Repo: repoID, Kind: store.MemoryFact, Topic: "release", Content: "The release branch is main."}
	old := &store.Memory{Repo: repoID, Topic: "release", Content: "A release is tagged by hand."}
	mine := &store.Memory{Person: "forgejo:ana", Topic: "release", Content: "Ana reads release notes on Mondays."}
	for _, m := range []*store.Memory{fact, old, mine} {
		require.NoError(t, h.store.AddMemory(ctx, m))
	}
	w := watch(h)

	require.NoError(t, h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventMention, Repo: repo, Actor: "ana", Number: issue,
		Title: "what do we know", Text: "@kojo-bot what do we know about releases", DeliveryID: "d-1"}))
	h.drain()
	list, err := h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	ses := h.session(list[0].ID)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)

	// The tool's answer is what the orchestrator's next turn is given.
	var out []byte
	for _, req := range w.requests("orchestrator") {
		for _, m := range req.Messages {
			for _, r := range m.ToolResults {
				if r.Name == "memory_search" {
					out = r.Output
				}
			}
		}
	}
	require.NotEmpty(t, out, "the orchestrator searched memory")
	var answer struct {
		Memories []map[string]any `json:"memories"`
	}
	require.NoError(t, json.Unmarshal(out, &answer))
	byContent := map[string]map[string]any{}
	for _, m := range answer.Memories {
		byContent[m["content"].(string)] = m
	}
	require.Len(t, byContent, 3, "the team's two and Ana's own")
	for _, m := range []*store.Memory{fact, old, mine} {
		hit := byContent[m.Content]
		require.NotNil(t, hit, m.Content)
		assert.Equal(t, m.ID, hit["id"], "the hit names the memory %q", m.Content)
	}
	assert.Equal(t, store.MemoryFact, byContent[fact.Content]["kind"])
	assert.NotContains(t, byContent[old.Content], "kind", "a memory from before kinds has none")
	assert.Equal(t, "personal", byContent[mine.Content]["scope"])
}
