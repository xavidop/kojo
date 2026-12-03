package linear_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/linear"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

const (
	apiKey = "lin_api_test"
	secret = "lin_wh_test"
	// kojoID is kōjō's Linear user in the fake workspace; orgID is the
	// workspace of the documented payloads.
	kojoID = "4bd5a2b1-5d7a-4c38-8a5e-0b0a4f4f2a10"
	orgID  = "dc844923-f9a4-40a3-825c-dea7747e57d6"
)

// sent is webhookTimestamp of the payloads in testdata.
var sent = time.UnixMilli(1676056940508)

// fakeAPI is Linear's GraphQL endpoint, answering the queries the adapter
// makes with the shapes of Linear's schema.
type fakeAPI struct {
	t        *testing.T
	mu       sync.Mutex
	queries  []string
	vars     []map[string]any
	state    string
	statesOf map[string]string // state name -> id
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A personal API key is sent as it is, without "Bearer".
	if r.Header.Get("Authorization") != apiKey {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errors":[{"message":"Authentication required, not authenticated","extensions":{"code":"AUTHENTICATION_ERROR"}}]}`))
		return
	}
	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	require.NoError(f.t, json.NewDecoder(r.Body).Decode(&in))
	f.mu.Lock()
	f.queries = append(f.queries, in.Query)
	f.vars = append(f.vars, in.Variables)
	f.mu.Unlock()
	answer := func(data string) { _, _ = w.Write([]byte(`{"data":` + data + `}`)) }
	switch {
	case strings.Contains(in.Query, "viewer"):
		answer(`{"viewer":{"id":"` + kojoID + `","name":"kōjō","displayName":"kojo","url":"https://linear.app/company/profiles/kojo","organization":{"id":"` + orgID + `"}}}`)
	case strings.Contains(in.Query, "commentCreate"):
		answer(`{"commentCreate":{"success":true,"comment":{"id":"c9","url":"https://linear.app/company/issue/LIN-1778/foo-bar#comment-c9"}}}`)
	case strings.Contains(in.Query, "issueUpdate"):
		answer(`{"issueUpdate":{"success":true}}`)
	case strings.Contains(in.Query, "workflowStates"):
		id := f.statesOf[strings.ToLower(in.Variables["name"].(string))]
		if id == "" {
			answer(`{"workflowStates":{"nodes":[]}}`)
			return
		}
		answer(`{"workflowStates":{"nodes":[{"id":"` + id + `"}]}}`)
	case strings.Contains(in.Query, "query State"):
		answer(`{"issue":{"id":"539068e2-ae88-4d09-bd75-22eb4a59612f","state":{"name":"` + f.state + `"},"team":{"id":"72b2a2dc"}}}`)
	case strings.Contains(in.Query, "issue(id"):
		if in.Variables["id"] == "missing" {
			_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"Entity not found: Issue","extensions":{"code":"INPUT_ERROR"}}]}`))
			return
		}
		answer(`{"issue":{"id":"539068e2-ae88-4d09-bd75-22eb4a59612f","identifier":"LIN-1778","title":"Foo bar",
			"description":"The foo does not bar.","url":"https://linear.app/company/issue/LIN-1778/foo-bar",
			"team":{"id":"72b2a2dc","key":"LIN"},"project":{"id":"p1","name":"Payments API"},
			"labels":{"nodes":[{"name":"bug"},{"name":"kojo"}]},"state":{"name":"Todo"},
			"comments":{"nodes":[
				{"id":"c2","body":"Second","createdAt":"2020-01-23T12:55:00.000Z","user":{"id":"u2","name":"Bo","email":"bo@company.test"}},
				{"id":"c1","body":"First","createdAt":"2020-01-23T12:54:00.000Z","user":{"id":"u1","name":"Al","email":"al@company.test"}}]}}}`)
	default:
		f.t.Errorf("unexpected query %s", in.Query)
	}
}

func (f *fakeAPI) calls(substr string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for i, q := range f.queries {
		if strings.Contains(q, substr) {
			out = append(out, f.vars[i])
		}
	}
	return out
}

func newTracker(t *testing.T, cfg config.Linear) (*linear.Tracker, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{t: t, state: "Todo", statesOf: map[string]string{"in progress": "s-started", "in review": "s-review"}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	cfg.APIKey, cfg.WebhookSecret, cfg.APIURL = apiKey, secret, srv.URL
	tr, err := linear.New(cfg, linear.WithClock(func() time.Time { return sent.Add(2 * time.Second) }))
	require.NoError(t, err)
	return tr, api
}

func fixture(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

// deliver signs body as Linear does and parses it.
func deliver(t *testing.T, tr *linear.Tracker, body []byte) (*tracker.Delivery, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
	r.Header.Set("Linear-Delivery", "234d1a4e-b617-4388-90fe-adc3633d6b72")
	r.Header.Set("Linear-Event", "Comment")
	r.Header.Set("Linear-Signature", tracker.SignHMAC(secret, body))
	return tr.ParseWebhook(r, body)
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestSignatureAndFreshness(t *testing.T) {
	tr, _ := newTracker(t, config.Linear{})
	body, err := os.ReadFile("testdata/comment_create.json")
	require.NoError(t, err)

	// The documented comment does not mention kōjō: a valid delivery with
	// nothing to do.
	_, err = deliver(t, tr, body)
	require.ErrorIs(t, err, tracker.ErrIgnored)

	r := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
	r.Header.Set("Linear-Signature", tracker.SignHMAC("another secret", body))
	_, err = tr.ParseWebhook(r, body)
	require.ErrorIs(t, err, tracker.ErrBadSignature)

	r.Header.Set("Linear-Signature", "")
	_, err = tr.ParseWebhook(r, body)
	require.ErrorIs(t, err, tracker.ErrBadSignature, "an unsigned delivery is refused")

	tampered := bytes.Replace(body, []byte("improvement"), []byte("regression!"), 1)
	r.Header.Set("Linear-Signature", tracker.SignHMAC(secret, body))
	_, err = tr.ParseWebhook(r, tampered)
	require.ErrorIs(t, err, tracker.ErrBadSignature, "the signature covers the raw body")

	// A delivery signed correctly but sent more than a minute ago is a
	// replay.
	late, err := linear.New(config.Linear{APIKey: apiKey, WebhookSecret: secret},
		linear.WithClock(func() time.Time { return sent.Add(61 * time.Second) }))
	require.NoError(t, err)
	_, err = deliver(t, late, body)
	require.ErrorIs(t, err, tracker.ErrBadSignature)
}

func TestACommentThatMentionsKojo(t *testing.T) {
	tr, _ := newTracker(t, config.Linear{Users: map[string]string{"u-mapped": "dee@company.test"}})
	p := fixture(t, "comment_create.json")
	data := p["data"].(map[string]any)

	// Linear writes a mention in Markdown as the profile's URL.
	data["body"] = "https://linear.app/company/profiles/kojo can you fix this?"
	data["user"] = map[string]any{"id": "aacdca22-6266-4c0a-ab3c-8fa70a26765c", "name": "Orbit", "email": "Orbit@Linear.app"}
	d, err := deliver(t, tr, marshal(t, p))
	require.NoError(t, err)
	require.Len(t, d.Events, 1)
	ev := d.Events[0]
	assert.Equal(t, tracker.EventMentioned, ev.Kind)
	assert.Equal(t, "539068e2-ae88-4d09-bd75-22eb4a59612f", ev.TicketID)
	assert.Equal(t, "2174add1-f7c8-44e3-bbf3-2d60b5ea8bc9", ev.CommentID)
	assert.Equal(t, "comment:2174add1-f7c8-44e3-bbf3-2d60b5ea8bc9", ev.DeliveryID)
	assert.Equal(t, "https://linear.app/issue/LIN-1778/foo-bar#comment-77217de3-fb52-4dad-bb9a-b356beb93de8", ev.URL)
	assert.Equal(t, tracker.Person{ID: "aacdca22-6266-4c0a-ab3c-8fa70a26765c", Name: "Orbit", Email: "orbit@linear.app"}, ev.Actor,
		"Linear's address is the person's")

	// @name is a mention too; a mapped user is known by the mapped email.
	data["body"] = "@kojo please look"
	data["user"] = map[string]any{"id": "u-mapped", "name": "Dee", "email": "dee.personal@example.org"}
	d, err = deliver(t, tr, marshal(t, p))
	require.NoError(t, err)
	assert.Equal(t, "dee@company.test", d.Events[0].Actor.Email)

	for name, change := range map[string]func(p, data map[string]any){
		"no mention":        func(_, d map[string]any) { d["body"] = "kojo is a word, not a mention; neither is me@kojo" },
		"kōjō's own":        func(_, d map[string]any) { d["userId"] = kojoID },
		"not on an issue":   func(_, d map[string]any) { d["issueId"] = nil },
		"another workspace": func(p, _ map[string]any) { p["organizationId"] = "other-org" },
		"an edit":           func(p, _ map[string]any) { p["action"] = "update" },
	} {
		p := fixture(t, "comment_create.json")
		data := p["data"].(map[string]any)
		data["body"] = "@kojo please look"
		_, err := deliver(t, tr, marshal(t, p))
		require.NoError(t, err, "the case's starting point is a mention")
		change(p, data)
		_, err = deliver(t, tr, marshal(t, p))
		assert.ErrorIs(t, err, tracker.ErrIgnored, name)
	}
}

func TestAnIssueAssignedOrLabelled(t *testing.T) {
	tr, _ := newTracker(t, config.Linear{Labels: []string{"kojo"}})
	p := fixture(t, "issue_update_assignee.json")
	d, err := deliver(t, tr, marshal(t, p))
	require.NoError(t, err)
	require.Len(t, d.Events, 1)
	ev := d.Events[0]
	assert.Equal(t, tracker.EventAssigned, ev.Kind)
	assert.Equal(t, "539068e2-ae88-4d09-bd75-22eb4a59612f", ev.TicketID)
	assert.Equal(t, "orbit@linear.app", ev.Actor.Email)
	assert.Equal(t, "issue:539068e2-ae88-4d09-bd75-22eb4a59612f:assigned:2020-01-23T12:53:18.084Z", ev.DeliveryID)

	// An update that did not change the assignee is not an assignment,
	// even when kōjō is the assignee.
	p["updatedFrom"] = map[string]any{"title": "Foo"}
	_, err = deliver(t, tr, marshal(t, p))
	require.ErrorIs(t, err, tracker.ErrIgnored)

	// Assigned to someone else.
	p["updatedFrom"] = map[string]any{"assigneeId": kojoID}
	p["data"].(map[string]any)["assigneeId"] = "someone-else"
	_, err = deliver(t, tr, marshal(t, p))
	require.ErrorIs(t, err, tracker.ErrIgnored)

	// A configured label added: it was not among the previous labelIds.
	data := p["data"].(map[string]any)
	data["labelIds"] = []string{"l-bug", "l-kojo"}
	data["labels"] = []map[string]any{{"id": "l-bug", "name": "bug", "color": "#f00"}, {"id": "l-kojo", "name": "Kojo", "color": "#0f0"}}
	p["updatedFrom"] = map[string]any{"labelIds": []string{"l-bug"}}
	d, err = deliver(t, tr, marshal(t, p))
	require.NoError(t, err)
	assert.Equal(t, tracker.EventLabeled, d.Events[0].Kind)
	assert.Equal(t, "Kojo", d.Events[0].Label)

	// The label was there already.
	p["updatedFrom"] = map[string]any{"labelIds": []string{"l-bug", "l-kojo"}, "title": "x"}
	_, err = deliver(t, tr, marshal(t, p))
	require.ErrorIs(t, err, tracker.ErrIgnored)

	// An issue created with kōjō as its assignee.
	p["action"], p["updatedFrom"] = "create", nil
	data["assigneeId"] = kojoID
	d, err = deliver(t, tr, marshal(t, p))
	require.NoError(t, err)
	assert.Equal(t, tracker.EventAssigned, d.Events[0].Kind)

	// An OAuth application's change carries no email, so no role.
	p["actor"] = map[string]any{"id": "app-1", "name": "Zapier", "type": "OauthClient"}
	d, err = deliver(t, tr, marshal(t, p))
	require.NoError(t, err)
	assert.Equal(t, tracker.Person{ID: "app-1", Name: "Zapier"}, d.Events[0].Actor)
}

func TestReadCommentAndMove(t *testing.T) {
	ctx := context.Background()
	tr, api := newTracker(t, config.Linear{Status: config.TrackerStatus{Started: "In Progress", Review: "In Review"}})
	require.NoError(t, tr.Check(ctx))

	tk, err := tr.GetTicket(ctx, "LIN-1778")
	require.NoError(t, err)
	assert.Equal(t, "linear", tk.Tracker)
	assert.Equal(t, "539068e2-ae88-4d09-bd75-22eb4a59612f", tk.ID)
	assert.Equal(t, "LIN-1778", tk.Key)
	assert.Equal(t, "LIN", tk.Team)
	assert.Equal(t, []string{"Payments API", "p1"}, tk.Projects)
	assert.Equal(t, []string{"bug", "kojo"}, tk.Labels)
	assert.Equal(t, "Todo", tk.Status)
	require.Len(t, tk.Comments, 2)
	assert.Equal(t, "First", tk.Comments[0].Body, "comments are oldest first")
	assert.Equal(t, "al@company.test", tk.Comments[0].Author.Email)

	_, err = tr.GetTicket(ctx, "missing")
	require.ErrorIs(t, err, tracker.ErrNotFound)

	u, err := tr.Comment(ctx, tk.ID, "**Done.** [PR](https://forge.test/pr/1)")
	require.NoError(t, err)
	assert.Equal(t, "https://linear.app/company/issue/LIN-1778/foo-bar#comment-c9", u)
	posted := api.calls("commentCreate")
	require.Len(t, posted, 1)
	assert.Equal(t, "**Done.** [PR](https://forge.test/pr/1)", posted[0]["body"], "Linear comments are Markdown")

	require.NoError(t, tr.Move(ctx, tk.ID, tracker.StageStarted))
	moves := api.calls("issueUpdate")
	require.Len(t, moves, 1)
	assert.Equal(t, "s-started", moves[0]["stateId"])

	api.state = "in review"
	require.NoError(t, tr.Move(ctx, tk.ID, tracker.StageReview))
	assert.Len(t, api.calls("issueUpdate"), 1, "an issue already in the status is left alone")

	off, offAPI := newTracker(t, config.Linear{})
	require.NoError(t, off.Move(ctx, tk.ID, tracker.StageStarted))
	assert.Empty(t, offAPI.calls("issue"), "without a configured status nothing is read or moved")

	bad, _ := newTracker(t, config.Linear{Status: config.TrackerStatus{Started: "Doing"}})
	require.ErrorContains(t, bad.Move(ctx, tk.ID, tracker.StageStarted), `no workflow state named "Doing"`)
}

func TestARefusedKey(t *testing.T) {
	tr, _ := newTracker(t, config.Linear{})
	srv := httptest.NewServer(&fakeAPI{t: t})
	t.Cleanup(srv.Close)
	wrong, err := linear.New(config.Linear{APIKey: "lin_api_wrong", WebhookSecret: secret, APIURL: srv.URL})
	require.NoError(t, err)
	require.ErrorContains(t, wrong.Check(context.Background()), "the API key was refused")
	require.NoError(t, tr.Check(context.Background()))
}
