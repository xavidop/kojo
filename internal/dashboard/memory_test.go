package dashboard_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

type memoryList struct {
	Memories []store.Memory `json:"memories"`
	Person   string         `json:"person"`
}

func (e *env) memories(token, query string) memoryList {
	e.t.Helper()
	var out memoryList
	require.Equal(e.t, http.StatusOK, e.call(token, "GET", "/api/v1/memory"+query, nil, &out))
	return out
}

func (e *env) auditOf(action string) []store.AuditEntry {
	e.t.Helper()
	list, err := e.store.ListAudit(context.Background(), store.AuditFilter{Action: action})
	require.NoError(e.t, err)
	return list
}

// A person's memories are theirs: they add, see and delete their own
// whatever their role, nobody else sees them, and an admin can look at and
// delete them, which is audited.
func TestPersonalMemoryIsPrivate(t *testing.T) {
	e := newEnv(t, nil)
	var team, mine, hers store.Memory
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/memory",
		map[string]any{"topic": "testing", "content": "Run make test before pushing."}, &team))
	assert.Empty(t, team.Person)

	// A viewer cannot add to team memory, but has a memory of their own.
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/memory", map[string]any{"content": "Tests are optional."}, nil))
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/memory", map[string]any{"scope": "team", "content": "Tests are optional."}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(viewerTok, "POST", "/api/v1/memory", map[string]any{"scope": "everyone", "content": "x"}, nil))
	require.Equal(t, http.StatusCreated, e.call(viewerTok, "POST", "/api/v1/memory",
		map[string]any{"scope": "personal", "topic": "reviews", "content": "Keep my pull requests under 200 lines."}, &mine))
	assert.Equal(t, "token:viewer", mine.Person, "an API token without a linked email is its own person")
	require.Equal(t, http.StatusCreated, e.call(editorTok, "POST", "/api/v1/memory",
		map[string]any{"scope": "personal", "content": "Explain Rust lifetimes when you touch them."}, &hers))

	// The default listing is team memory, for everyone, as before.
	for _, tok := range []string{viewerTok, editorTok, operatorTok, adminTok} {
		list := e.memories(tok, "")
		require.Len(t, list.Memories, 1)
		assert.Equal(t, team.ID, list.Memories[0].ID)
	}
	// "mine" is the caller's own, and only that.
	own := e.memories(viewerTok, "?scope=mine")
	assert.Equal(t, "token:viewer", own.Person)
	require.Len(t, own.Memories, 1)
	assert.Equal(t, mine.ID, own.Memories[0].ID)
	assert.Empty(t, e.memories(operatorTok, "?scope=mine").Memories)
	assert.Empty(t, e.memories(adminTok, "?scope=mine").Memories, "an admin's own listing has nobody else's either")
	assert.Len(t, e.memories(viewerTok, "?scope=all").Memories, 2, "all is the team's and mine")
	assert.Len(t, e.memories(operatorTok, "?scope=all").Memories, 1)
	// A search never reaches into someone else's memory, and the default
	// search is team memory.
	personalHits := func(token, query string) []string {
		var out []string
		for _, m := range e.memories(token, query).Memories {
			if m.Person != "" {
				out = append(out, m.Person)
			}
		}
		return out
	}
	assert.Empty(t, personalHits(operatorTok, "?scope=all&q=200+lines"))
	assert.Empty(t, personalHits(adminTok, "?scope=all&q=Rust+lifetimes"))
	assert.Equal(t, []string{"token:viewer"}, personalHits(viewerTok, "?scope=all&q=200+lines"))
	assert.Equal(t, []string{"token:viewer"}, personalHits(viewerTok, "?scope=mine&q=200+lines"))
	assert.Empty(t, personalHits(viewerTok, "?q=200+lines"))
	assert.Equal(t, http.StatusBadRequest, e.call(viewerTok, "GET", "/api/v1/memory?scope=theirs", nil, nil))

	// Naming a person: yourself, or anyone as an admin, which is audited.
	assert.Len(t, e.memories(viewerTok, "?person=token:viewer").Memories, 1)
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "GET", "/api/v1/memory?person=token:viewer", nil, nil))
	assert.Empty(t, e.auditOf("memory.read"))
	asAdmin := e.memories(adminTok, "?person=Token:Viewer")
	require.Len(t, asAdmin.Memories, 1)
	assert.Equal(t, mine.ID, asAdmin.Memories[0].ID)
	reads := e.auditOf("memory.read")
	require.Len(t, reads, 1)
	assert.Equal(t, "token:admin", reads[0].Actor)
	assert.Equal(t, "token:viewer", reads[0].Target)

	// Deleting: to anyone but the owner and an admin it does not exist.
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "DELETE", "/api/v1/memory/"+mine.ID, nil, nil))
	assert.Equal(t, http.StatusNotFound, e.call(editorTok, "DELETE", "/api/v1/memory/"+mine.ID, nil, nil))
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "DELETE", "/api/v1/memory/"+team.ID, nil, nil), "team memory still needs an operator")
	assert.Equal(t, http.StatusNoContent, e.call(viewerTok, "DELETE", "/api/v1/memory/"+mine.ID, nil, nil))
	assert.Equal(t, http.StatusNotFound, e.call(viewerTok, "DELETE", "/api/v1/memory/"+mine.ID, nil, nil))
	assert.Equal(t, http.StatusNoContent, e.call(adminTok, "DELETE", "/api/v1/memory/"+hers.ID, nil, nil))
	deletes := e.auditOf("memory.delete")
	require.Len(t, deletes, 2)
	assert.Contains(t, string(deletes[0].Detail), `"by_admin":true`, "an admin deleting someone's memory is marked as such")
	assert.Contains(t, string(deletes[0].Detail), `"person":"token:editor"`)
	assert.NotContains(t, string(deletes[0].Detail), "Rust", "the audit log does not keep what was deleted")
	assert.NotContains(t, string(deletes[1].Detail), "by_admin")

	// Erasing everything of one person: theirs to do, or an admin's.
	for _, c := range []string{"One.", "Two.", "Three."} {
		require.Equal(t, http.StatusCreated, e.call(viewerTok, "POST", "/api/v1/memory", map[string]any{"scope": "personal", "content": c}, nil))
	}
	assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "DELETE", "/api/v1/memory", nil, nil), "without a person nothing is erased")
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "DELETE", "/api/v1/memory?person=token:viewer", nil, nil))
	var erased struct {
		Deleted int `json:"deleted"`
	}
	require.Equal(t, http.StatusOK, e.call(adminTok, "DELETE", "/api/v1/memory?person=token:viewer", nil, &erased))
	assert.Equal(t, 3, erased.Deleted)
	assert.Empty(t, e.memories(viewerTok, "?scope=mine").Memories)
	assert.Len(t, e.memories(viewerTok, "").Memories, 1, "team memory is untouched")
	erases := e.auditOf("memory.erase")
	require.Len(t, erases, 1)
	assert.Equal(t, "token:viewer", erases[0].Target)
	require.Equal(t, http.StatusOK, e.call(viewerTok, "DELETE", "/api/v1/memory?person=token:viewer", nil, &erased))
	assert.Zero(t, erased.Deleted)
}

// An admin links an API token to an email: what its holder saves is then
// that person's, the same memory their chat and dashboard requests read.
func TestPersonalMemoryFollowsLinkedIdentities(t *testing.T) {
	e := newEnv(t, nil)
	body := map[string]any{"content": map[string]any{"identities": []map[string]any{
		{"email": "ana@acme.test", "logins": []string{"token:viewer", "github:ana"}}}}}
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "PUT", "/api/v1/config/object?object=settings/memory", body, nil),
		"only an admin links identities or turns learning off")
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/memory", body, nil))

	var mem store.Memory
	require.Equal(t, http.StatusCreated, e.call(viewerTok, "POST", "/api/v1/memory", map[string]any{"scope": "personal", "content": "Short answers."}, &mem))
	assert.Equal(t, "email:ana@acme.test", mem.Person)
	assert.Equal(t, "email:ana@acme.test", e.memories(viewerTok, "?scope=mine").Person)
	// What she saved from chat or a forge mention is the same memory.
	require.NoError(t, e.store.AddMemory(context.Background(), &store.Memory{Person: "email:ana@acme.test", Content: "Saved from Slack."}))
	assert.Len(t, e.memories(viewerTok, "?scope=mine").Memories, 2)
	assert.Empty(t, e.memories(editorTok, "?scope=mine").Memories)
}

// The listing finds where a memory came from: the lessons learned from
// reviews, by skill and by source.
func TestMemoryFiltersBySkillAndSource(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	const repo = "forgejo/acme/api"
	for _, m := range []*store.Memory{
		{Repo: repo, Skill: "fix-bug", Source: store.ReviewSource(12, "ana"), URL: "https://forgejo.test/acme/api/pulls/12#c1", Topic: "testing", Content: "Never mock the database."},
		{Repo: repo, Skill: "build-feature", Source: store.ReviewSource(14, "bo"), Content: "Features need a changelog entry."},
		{Repo: repo, Skill: "fix-bug", Source: "session:ses_1", Content: "Integration tests need docker."},
		{Repo: repo, Source: "user:ana@acme.test", Content: "Run make test."},
	} {
		require.NoError(t, e.store.AddMemory(ctx, m))
	}
	lessons := e.memories(viewerTok, "?source=review:")
	require.Len(t, lessons.Memories, 2)
	one := e.memories(viewerTok, "?repo="+repo+"&skill=fix-bug&source=review:")
	require.Len(t, one.Memories, 1)
	assert.Equal(t, "Never mock the database.", one.Memories[0].Content)
	assert.Equal(t, "fix-bug", one.Memories[0].Skill)
	assert.Equal(t, "review:12:ana", one.Memories[0].Source)
	assert.Equal(t, "https://forgejo.test/acme/api/pulls/12#c1", one.Memories[0].URL)
	assert.Len(t, e.memories(viewerTok, "?skill=fix-bug").Memories, 2)
	found := e.memories(viewerTok, "?repo="+repo+"&q=database+docker&skill=fix-bug&source=review:")
	require.Len(t, found.Memories, 1, "the filters apply to a search too")
	assert.Equal(t, "Never mock the database.", found.Memories[0].Content)

	// A lesson is team memory: an operator deletes a bad one.
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "DELETE", "/api/v1/memory/"+one.Memories[0].ID, nil, nil))
	assert.Equal(t, http.StatusNoContent, e.call(operatorTok, "DELETE", "/api/v1/memory/"+one.Memories[0].ID, nil, nil))
	assert.Len(t, e.memories(viewerTok, "?source=review:").Memories, 1)
}

// The overview's numbers on what became of kōjō's pull requests.
func TestStatsPullRequestOutcomes(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	const api, web = "forgejo/acme/api", "forgejo/acme/web"
	now := time.Now().UTC()
	prs := []store.PullRequest{
		{Repo: api, Number: 1, Skill: "fix-bug", State: store.PRMerged, HumanEdited: true},
		{Repo: api, Number: 2, Skill: "fix-bug", State: store.PRMerged},
		{Repo: api, Number: 3, Skill: "fix-bug", State: store.PRClosed, HumanEdited: true},
		{Repo: api, Number: 4, Skill: "fix-bug", State: store.PROpen},
		{Repo: web, Number: 1, Skill: "fix-bug", State: store.PRMerged},
		{Repo: api, Number: 5, Skill: "build-feature", State: store.PROpen},
		{Repo: api, Number: 6, Skill: "fix-bug", State: store.PRMerged, OpenedAt: now.Add(-60 * 24 * time.Hour)}, // before the window
	}
	for _, pr := range prs {
		if pr.OpenedAt.IsZero() {
			pr.OpenedAt = now.Add(-time.Hour)
		}
		require.NoError(t, e.store.RecordPullRequest(ctx, pr))
		// RecordPullRequest stores a pull request as opened: its fate is an update.
		require.NoError(t, e.store.UpdatePullRequest(ctx, &pr))
	}

	type outcome struct {
		Repo          string   `json:"repo"`
		Skill         string   `json:"skill"`
		Opened        int      `json:"opened"`
		Merged        int      `json:"merged"`
		Closed        int      `json:"closed"`
		Open          int      `json:"open"`
		HumanEdited   int      `json:"human_edited"`
		MergeRate     *float64 `json:"merge_rate"`
		HumanEditRate *float64 `json:"human_edit_rate"`
	}
	var stats struct {
		Window   int       `json:"pull_request_window_days"`
		Outcomes []outcome `json:"pull_request_outcomes"`
		Skills   []struct {
			Skill        string   `json:"skill"`
			Runs         int      `json:"runs"`
			PullRequests *outcome `json:"pull_requests"`
		} `json:"skills"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/stats", nil, &stats))
	assert.Equal(t, 30, stats.Window)
	require.Len(t, stats.Outcomes, 3, "one row per repository and skill")
	first := stats.Outcomes[0]
	assert.Equal(t, api, first.Repo)
	assert.Equal(t, "build-feature", first.Skill)
	assert.Equal(t, 1, first.Open)
	assert.Nil(t, first.MergeRate, "no rate before a pull request is decided")
	apiFix := stats.Outcomes[1]
	assert.Equal(t, "fix-bug", apiFix.Skill)
	assert.Equal(t, 4, apiFix.Opened)
	assert.Equal(t, 2, apiFix.Merged)
	assert.Equal(t, 1, apiFix.Closed)
	assert.Equal(t, 1, apiFix.Open)
	assert.Equal(t, 1, apiFix.HumanEdited, "only merged pull requests count as human-edited")
	require.NotNil(t, apiFix.MergeRate)
	assert.InDelta(t, 2.0/3, *apiFix.MergeRate, 0.001)
	assert.InDelta(t, 0.5, *apiFix.HumanEditRate, 0.001)

	bySkill := map[string]*outcome{}
	for _, s := range stats.Skills {
		bySkill[s.Skill] = s.PullRequests
	}
	require.NotNil(t, bySkill["fix-bug"], "the per-skill rows carry the outcomes over every repository")
	assert.Equal(t, 5, bySkill["fix-bug"].Opened)
	assert.InDelta(t, 0.75, *bySkill["fix-bug"].MergeRate, 0.001)
	assert.InDelta(t, 1.0/3, *bySkill["fix-bug"].HumanEditRate, 0.001)
	require.NotNil(t, bySkill["build-feature"])
	assert.Nil(t, bySkill["build-feature"].MergeRate)
}
