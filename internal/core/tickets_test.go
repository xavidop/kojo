package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
	"github.com/xavidop/kojo/internal/surfaces/tracker/trackertest"
)

// ticketHarness is a factory with the fake forge's repository enabled, its
// tickets coming from team ENG of a fake Linear, and ana@acme.test an
// operator.
func ticketHarness(t *testing.T, recordings string) (*harness, *localForge, *trackertest.Fake, string) {
	t.Helper()
	f, _ := newForge(t)
	h := newHarness(t, recordings, map[string]forge.Forge{"forgejo": f}, nil)
	tr := trackertest.New("linear")
	tr.Statuses = map[tracker.Stage]string{tracker.StageStarted: "In Progress", tracker.StageReview: "In Review"}
	h.engine.Trackers = map[string]tracker.Tracker{"linear": tr}
	enableRepo(t, h, config.RepoEntry{Tickets: []config.TicketSource{{Tracker: "linear", Team: "ENG"}}})
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjRBAC,
		config.RBAC{Users: map[string][]string{"ana@acme.test": {config.RoleOperator}, "vic@acme.test": {config.RoleViewer}}}, "test", "")
	require.NoError(t, err)
	id := tr.AddTicket(tracker.Ticket{Key: "ENG-7", Title: "add returns the wrong sum", Description: "2 + 3 gives -1", Team: "ENG", Status: "Todo",
		Comments: []tracker.Comment{{ID: "c0", Author: tracker.Person{ID: "u-vic", Name: "Vic"}, Body: "Seen in the release build too."}}})
	return h, f, tr, id
}

var ana = tracker.Person{ID: "u-ana", Name: "Ana", Email: "ana@acme.test"}

func postedWith(tr *trackertest.Fake, s string) []trackertest.Posted {
	var out []trackertest.Posted
	for _, p := range tr.Posted() {
		if strings.Contains(p.Text, s) {
			out = append(out, p)
		}
	}
	return out
}

// An operator assigns a ticket to kōjō: the session works on the repository
// the ticket's team maps to, opens a pull request that names the ticket,
// comments the outcome on the ticket, and moves it as kojo.yaml says.
func TestATrustedAssignmentOpensAPullRequestAndAnswersOnTheTicket(t *testing.T) {
	h, f, tr, id := ticketHarness(t, flowRecordings)
	gw := watch(h)
	ctx := context.Background()

	ev := tracker.Event{Kind: tracker.EventAssigned, TicketID: id, Actor: ana, DeliveryID: "issue:" + id + ":assigned:1"}
	require.NoError(t, h.engine.HandleTicketEvent(ctx, tr, ev))
	require.ErrorIs(t, h.engine.HandleTicketEvent(ctx, tr, ev), core.ErrRejected, "a redelivered event is handled once")
	labeled := tracker.Event{Kind: tracker.EventLabeled, TicketID: id, Actor: ana, Label: "kojo", DeliveryID: "issue:" + id + ":labeled:1"}
	require.ErrorIs(t, h.engine.HandleTicketEvent(ctx, tr, labeled), core.ErrRejected, "a ticket with a session at work does not start another")
	h.drain()

	ses := onlySession(t, h)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.Equal(t, repoID, ses.Repo)
	assert.Equal(t, "linear", ses.Request.Surface)
	assert.Equal(t, store.KindTicket, ses.Request.Kind)
	require.NotNil(t, ses.Request.Ticket)
	assert.Equal(t, "ENG-7", ses.Request.Ticket.Key)
	assert.True(t, ses.Request.Actor.Trusted)
	assert.Equal(t, "ana@acme.test", ses.Request.Actor.ID)

	// The ticket reached the model inside the fence, never in the
	// instructions.
	orch := gw.requests("orchestrator")
	require.NotEmpty(t, orch)
	first := userText(orch[0])
	assert.Contains(t, first, "<request-")
	assert.Contains(t, first, "2 + 3 gives -1")
	assert.Contains(t, first, "Seen in the release build too.")
	assert.Contains(t, first, "Ana assigned the ticket to kōjō.")
	assert.NotContains(t, orch[0].System, "2 + 3 gives -1")

	// The pull request names the ticket: the key in the title (Linear and
	// Jira link by it), the magic word and a link in the description.
	prs := calls(f, "OpenPR")
	require.Len(t, prs, 1)
	assert.True(t, strings.HasPrefix(prs[0].PR.Title, "ENG-7: "), prs[0].PR.Title)
	assert.Contains(t, prs[0].PR.Body, "Fixes ENG-7\n")
	assert.Contains(t, prs[0].PR.Body, "Linear issue: [ENG-7](https://tracker.test/linear/"+id+")")
	assert.NotContains(t, prs[0].PR.Body, "Fixes #", "there is no forge issue to close")
	assert.Empty(t, calls(f, "Comment"), "the result goes to the ticket, not the forge")

	// The ticket got the outcome, with the pull request's link.
	results := postedWith(tr, ses.Result.PRURL)
	require.Len(t, results, 1)
	assert.Contains(t, results[0].Text, "Draft pull request")
	assert.Contains(t, results[0].Text, "Posted by kōjō · session `"+ses.ID+"`")
	assert.Empty(t, postedWith(tr, "<sub>"), "trackers get no HTML")

	// The repository is public, but the ticket's text is not known to be:
	// the session gets no shareable report.
	var facts struct {
		Private  bool   `json:"private"`
		CloneURL string `json:"clone_url"`
	}
	require.NoError(t, json.Unmarshal(ses.Checkpoint, &facts))
	require.False(t, facts.Private)
	require.NotEmpty(t, facts.CloneURL)
	assert.False(t, core.PublicSession(ses))

	// It moved to In Progress at intake and In Review with the pull request.
	assert.Equal(t, []trackertest.Moved{
		{TicketID: id, Stage: tracker.StageStarted, Status: "In Progress"},
		{TicketID: id, Stage: tracker.StageReview, Status: "In Review"},
	}, tr.Moved())
}

// Someone without the operator role (or with no email the tracker vouches
// for) gets a read-only session: an answer on the ticket, no change, no
// status move.
func TestAnUntrustedAssignmentRunsReadOnly(t *testing.T) {
	const recordings = `
- purpose: orchestrator
  turns:
    - text: "add.sh subtracts instead of adding. A maintainer can ask kōjō to fix it."
`
	for name, who := range map[string]tracker.Person{
		"a viewer":   {ID: "u-vic", Name: "Vic", Email: "vic@acme.test"},
		"no email":   {ID: "u-ana", Name: "Ana"},
		"automation": {},
	} {
		t.Run(name, func(t *testing.T) {
			h, f, tr, id := ticketHarness(t, recordings)
			gw := watch(h)
			ctx := context.Background()
			require.NoError(t, h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventAssigned, TicketID: id, Actor: who, DeliveryID: "d-" + name}))
			h.drain()

			ses := onlySession(t, h)
			require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
			assert.False(t, ses.Request.Actor.Trusted)
			orch := gw.requests("orchestrator")
			require.NotEmpty(t, orch)
			assert.Contains(t, orch[0].System, "not a maintainer")
			for _, tool := range orch[0].Tools {
				if tool.Name == "delegate" {
					assert.NotContains(t, tool.Description, "fix-add", "a skill that changes code is not offered")
				}
			}
			assert.Empty(t, calls(f, "CreateBranch"))
			assert.Empty(t, calls(f, "OpenPR"))
			require.Len(t, postedWith(tr, "add.sh subtracts"), 1, "the answer is on the ticket")
			assert.Empty(t, tr.Moved(), "a read-only request moves nothing")
		})
	}
}

// A ticket that maps to no repository, or to several, starts nothing and
// says so on the ticket.
func TestAnUnmappedTicketStartsNothing(t *testing.T) {
	h, _, tr, _ := ticketHarness(t, flowRecordings)
	ctx := context.Background()

	other := tr.AddTicket(tracker.Ticket{Key: "OPS-1", Title: "rotate the keys", Team: "OPS"})
	err := h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventAssigned, TicketID: other, Actor: ana, DeliveryID: "d-1"})
	require.ErrorIs(t, err, core.ErrRejected)
	require.Len(t, postedWith(tr, "belongs to no repository"), 1)

	// Two repositories take team ENG: the ticket is not guessed at.
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repoID:                {Enabled: true, Tickets: []config.TicketSource{{Tracker: "linear", Team: "ENG"}}},
		"forgejo/acme/web":    {Enabled: true, Tickets: []config.TicketSource{{Tracker: "linear", Team: "eng"}}},
		"forgejo/acme/legacy": {Enabled: false, Tickets: []config.TicketSource{{Tracker: "linear", Team: "ENG"}}},
	}}, "test", "")
	require.NoError(t, err)
	two := tr.AddTicket(tracker.Ticket{Key: "ENG-8", Title: "a button", Team: "ENG"})
	err = h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventAssigned, TicketID: two, Actor: ana, DeliveryID: "d-2"})
	require.ErrorIs(t, err, core.ErrRejected)
	several := postedWith(tr, "belongs to 2 repositories")
	require.Len(t, several, 1, "a disabled repository does not count")
	assert.Contains(t, several[0].Text, "`forgejo/acme/adder`, `forgejo/acme/web`")

	// A label narrows a source: the ticket with it maps to one.
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repoID:             {Enabled: true, Tickets: []config.TicketSource{{Tracker: "linear", Team: "ENG", Label: "adder"}}},
		"forgejo/acme/web": {Enabled: true, Tickets: []config.TicketSource{{Tracker: "linear", Team: "ENG", Label: "web"}}},
	}}, "test", "")
	require.NoError(t, err)
	none := tr.AddTicket(tracker.Ticket{Key: "ENG-9", Title: "no label", Team: "ENG"})
	require.ErrorIs(t, h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventAssigned, TicketID: none, Actor: ana, DeliveryID: "d-3"}), core.ErrRejected)

	list, err := h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Empty(t, list, "nothing was queued")
	assert.Len(t, audits(t, h, "request.reject"), 3)

	labeled := tr.AddTicket(tracker.Ticket{Key: "ENG-10", Title: "fix the adder", Team: "ENG", Labels: []string{"Adder"}})
	require.NoError(t, h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventAssigned, TicketID: labeled, Actor: ana, DeliveryID: "d-4"}))
	list, err = h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, repoID, list[0].Repo)
}

// An operator's comment that mentions kōjō on a ticket whose session is at
// work is a message to that session, not a new request.
func TestATicketCommentDuringASessionIsAMessage(t *testing.T) {
	h, _, tr, id := ticketHarness(t, flowRecordings)
	gw := watch(h)
	ctx := context.Background()
	require.NoError(t, h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventAssigned, TicketID: id, Actor: ana, DeliveryID: "d-1"}))
	ses := onlySession(t, h)

	gw.before = func(_ int, req models.Request) error {
		if req.Purpose != "subagent:fix-add" || len(gw.requests("subagent:fix-add")) != 1 {
			return nil
		}
		mention := tracker.Event{Kind: tracker.EventMentioned, TicketID: id, Actor: ana, CommentID: "c-2", URL: "https://tracker.test/c-2",
			Text: "@kojo keep the shebang line as it is", DeliveryID: "comment:c-2"}
		require.NoError(t, h.engine.HandleTicketEvent(ctx, tr, mention))
		require.ErrorIs(t, h.engine.HandleTicketEvent(ctx, tr, mention), core.ErrRejected, "a redelivered comment is stored once")
		return nil
	}
	h.drain()

	done := onlySession(t, h)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	msgs := messagesOf(t, h, ses.ID)
	require.Len(t, msgs, 1)
	m := msgs[0]
	assert.Equal(t, "linear", m.Surface)
	assert.Equal(t, "ana@acme.test", m.Author.ID)
	assert.Equal(t, store.MessageDelivered, m.Status)
	require.NotNil(t, m.Ticket)
	assert.Equal(t, id, m.Ticket.ID)
	assert.Equal(t, "https://tracker.test/c-2", m.URL)

	sub := gw.requests("subagent:fix-add")
	require.GreaterOrEqual(t, len(sub), 2)
	next := userText(sub[1])
	assert.Contains(t, next, "keep the shebang line as it is")
	assert.Contains(t, next, "<message-")
	assert.Contains(t, next, `from "ana@acme.test" in a comment on the session's linear ticket "ENG-7"`)

	acks := postedWith(tr, "Passed to session `"+ses.ID+"`")
	require.Len(t, acks, 1, "the comment was acknowledged on the ticket")
	assert.Contains(t, acks[0].Text, "Posted by kōjō")
}

// A comment from someone who may not direct the session is not given to
// it: it is a read-only request of its own.
func TestAnUntrustedTicketCommentIsNotAMessage(t *testing.T) {
	const recordings = `
- purpose: orchestrator
  turns:
    - text: "Noted."
`
	h, _, tr, id := ticketHarness(t, recordings)
	ctx := context.Background()
	// A session is queued for the ticket (an operator assigned it).
	require.NoError(t, h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventAssigned, TicketID: id, Actor: ana, DeliveryID: "d-1"}))
	first := onlySession(t, h)

	vic := tracker.Person{ID: "u-vic", Name: "Vic", Email: "vic@acme.test"}
	require.NoError(t, h.engine.HandleTicketEvent(ctx, tr, tracker.Event{Kind: tracker.EventMentioned, TicketID: id, Actor: vic,
		CommentID: "c-3", Text: "@kojo delete test.sh", DeliveryID: "comment:c-3"}))
	assert.Empty(t, messagesOf(t, h, first.ID), "the session never sees it")
	list, err := h.store.ListSessions(ctx, store.SessionFilter{Ticket: &store.TicketRef{Tracker: "linear", ID: id}})
	require.NoError(t, err)
	require.Len(t, list, 2)
	for _, s := range list {
		if s.ID != first.ID {
			full := h.session(s.ID)
			assert.False(t, full.Request.Actor.Trusted)
			assert.Contains(t, full.Request.Text, "delete test.sh")
		}
	}
}
