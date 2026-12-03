package jira_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/jira"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

const (
	email  = "kojo@acme.test"
	token  = "jira-api-token"
	secret = "It's a Secret to Everybody"
	kojoID = "5b10a2844c20165700ede21g"
	bryan  = "99:27935d01-92a7-4687-8272-a9b8d3b2ae2e"
)

// fakeJira is a Jira Cloud site's REST API v3, answering with the shapes of
// Atlassian's OpenAPI description.
type fakeJira struct {
	t      *testing.T
	mu     sync.Mutex
	posts  map[string][]json.RawMessage
	status string
}

func (f *fakeJira) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u, p, ok := r.BasicAuth(); !ok || u != email || p != token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.posts[r.URL.Path] = append(f.posts[r.URL.Path], body)
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/transitions") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"10010","self":"https://acme.atlassian.net/rest/api/3/issue/10002/comment/10010"}`))
		return
	}
	switch r.URL.Path {
	case "/rest/api/3/myself":
		_, _ = w.Write([]byte(`{"accountId":"` + kojoID + `","accountType":"atlassian","active":true,"displayName":"kōjō"}`))
	case "/rest/api/3/issue/PAY-7", "/rest/api/3/issue/10002":
		if r.URL.Query().Get("fields") == "status" {
			_, _ = w.Write([]byte(`{"id":"10002","key":"PAY-7","fields":{"status":{"name":"` + f.status + `"}}}`))
			return
		}
		assert.Equal(f.t, "summary,description,labels,project,status", r.URL.Query().Get("fields"))
		_, _ = w.Write([]byte(`{"id":"10002","key":"PAY-7","fields":{
			"summary":"Refunds fail for EUR",
			"description":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Main order flow broken"}]},
				{"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"EUR only"}]}]}]}]},
			"labels":["payments","kojo"],"project":{"key":"PAY"},"status":{"name":"To Do"}}}`))
	case "/rest/api/3/issue/10002/comment":
		assert.Equal(f.t, "-created", r.URL.Query().Get("orderBy"), "the newest comments")
		_, _ = w.Write([]byte(`{"comments":[
			{"id":"10001","author":{"accountId":"` + kojoID + `","displayName":"kōjō"},
				"body":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Looking into it"}]}]},
				"created":"2021-01-17T13:00:00.000+0000"},
			{"id":"10000","author":{"accountId":"` + bryan + `","displayName":"Bryan"},
				"body":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Seen since "},{"type":"text","text":"v2","marks":[{"type":"code"}]}]}]},
				"created":"2021-01-17T12:34:00.000+0000"}],"maxResults":50,"total":2,"startAt":0}`))
	case "/rest/api/3/issue/10002/transitions":
		_, _ = w.Write([]byte(`{"transitions":[{"id":"11","name":"Start work","to":{"name":"In Progress"}},{"id":"21","name":"Send to review","to":{"name":"In Review"}}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errorMessages":["Issue does not exist or you do not have permission to see it."],"errors":{}}`))
	}
}

func newTracker(t *testing.T, cfg config.Jira) (*jira.Tracker, *fakeJira) {
	t.Helper()
	api := &fakeJira{t: t, posts: map[string][]json.RawMessage{}, status: "To Do"}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	cfg.BaseURL, cfg.Email, cfg.APIToken, cfg.WebhookSecret = srv.URL, email, token, secret
	tr, err := jira.New(cfg)
	require.NoError(t, err)
	return tr, api
}

// documented is Atlassian's jira:issue_updated example (the webhooks page),
// with its trailing commas removed, which make it invalid JSON. Its user
// has "accoundId", a typo of the example: a real delivery's user has
// accountId, added here.
func documented(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("testdata/issue_updated.json")
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	m["user"].(map[string]any)["accountId"] = bryan
	return m
}

func deliver(t *testing.T, tr *jira.Tracker, v any) (*tracker.Delivery, error) {
	t.Helper()
	body, err := json.Marshal(v)
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
	r.Header.Set("X-Hub-Signature", "sha256="+tracker.SignHMAC(secret, body))
	r.Header.Set("X-Atlassian-Webhook-Identifier", "4d4c1a6d-1b7a")
	return tr.ParseWebhook(r, body)
}

func TestSignature(t *testing.T) {
	tr, _ := newTracker(t, config.Jira{})
	body, err := os.ReadFile("testdata/issue_updated.json")
	require.NoError(t, err)
	for name, header := range map[string]string{
		"unsigned":       "",
		"another secret": "sha256=" + tracker.SignHMAC("another", body),
		"another method": "sha1=" + tracker.SignHMAC(secret, body),
		"no method":      tracker.SignHMAC(secret, body),
	} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
		r.Header.Set("X-Hub-Signature", header)
		_, err := tr.ParseWebhook(r, body)
		assert.ErrorIs(t, err, tracker.ErrBadSignature, name)
	}
	// Signed correctly: the documented change (summary, issue type) has
	// nothing for kōjō.
	r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
	r.Header.Set("X-Hub-Signature", "sha256="+tracker.SignHMAC(secret, body))
	_, err = tr.ParseWebhook(r, body)
	assert.ErrorIs(t, err, tracker.ErrIgnored)
}

func TestAnIssueAssignedOrLabelled(t *testing.T) {
	tr, _ := newTracker(t, config.Jira{Labels: []string{"kojo"}, Users: map[string]string{bryan: "Bryan@Acme.test"}})
	p := documented(t)
	items := p["changelog"].(map[string]any)["items"].([]any)
	p["changelog"].(map[string]any)["items"] = append(items, map[string]any{
		"field": "assignee", "fieldtype": "jira", "fieldId": "assignee", "from": nil, "fromString": nil, "to": kojoID, "toString": "kōjō"})
	d, err := deliver(t, tr, p)
	require.NoError(t, err)
	require.Len(t, d.Events, 1)
	ev := d.Events[0]
	assert.Equal(t, tracker.EventAssigned, ev.Kind)
	assert.Equal(t, "99291", ev.TicketID)
	assert.Equal(t, tracker.Person{ID: bryan, Name: "Bryan Rollins [Atlassian]", Email: "bryan@acme.test"}, ev.Actor,
		"the email is the one kojo.yaml maps the account to")
	assert.Equal(t, "delivery:4d4c1a6d-1b7a", ev.DeliveryID, "the identifier is the same across retries")

	// Labels: a space-separated list before and after.
	p["changelog"].(map[string]any)["items"] = []any{map[string]any{
		"field": "labels", "fieldtype": "jira", "from": nil, "fromString": "UI dialogue", "to": nil, "toString": "UI dialogue kojo"}}
	d, err = deliver(t, tr, p)
	require.NoError(t, err)
	assert.Equal(t, tracker.EventLabeled, d.Events[0].Kind)
	assert.Equal(t, "kojo", d.Events[0].Label)

	p["changelog"].(map[string]any)["items"] = []any{map[string]any{
		"field": "labels", "fieldtype": "jira", "fromString": "kojo", "toString": "kojo UI"}}
	_, err = deliver(t, tr, p)
	assert.ErrorIs(t, err, tracker.ErrIgnored, "the label was there before")

	// Assigned to someone else, or by kōjō itself.
	p["changelog"].(map[string]any)["items"] = []any{map[string]any{"field": "assignee", "fieldId": "assignee", "to": "someone"}}
	_, err = deliver(t, tr, p)
	assert.ErrorIs(t, err, tracker.ErrIgnored)

	// An unmapped account has no email, so no role.
	p["changelog"].(map[string]any)["items"] = []any{map[string]any{"field": "assignee", "fieldId": "assignee", "to": kojoID}}
	p["user"].(map[string]any)["accountId"] = "557058:other"
	d, err = deliver(t, tr, p)
	require.NoError(t, err)
	assert.Empty(t, d.Events[0].Actor.Email)

	// Created with kōjō as the assignee.
	created := map[string]any{"webhookEvent": "jira:issue_created", "timestamp": 1606480436302, "user": map[string]any{"accountId": bryan, "displayName": "Bryan"},
		"issue": map[string]any{"id": "10002", "key": "PAY-7", "fields": map[string]any{"summary": "x", "labels": []string{}, "assignee": map[string]any{"accountId": kojoID}}}}
	d, err = deliver(t, tr, created)
	require.NoError(t, err)
	assert.Equal(t, tracker.EventAssigned, d.Events[0].Kind)
}

func TestACommentThatMentionsKojo(t *testing.T) {
	tr, _ := newTracker(t, config.Jira{})
	comment := func(body any, author string) map[string]any {
		return map[string]any{"webhookEvent": "comment_created", "timestamp": 1606480436302,
			"issue":   map[string]any{"id": "10002", "key": "PAY-7", "fields": map[string]any{"summary": "Refunds fail"}},
			"comment": map[string]any{"id": "10010", "author": map[string]any{"accountId": author, "displayName": "Bryan"}, "body": body}}
	}
	// In ADF, a mention is a node with the account ID.
	adf := map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{"type": "paragraph", "content": []any{
		map[string]any{"type": "mention", "attrs": map[string]any{"id": kojoID, "text": "@kōjō"}},
		map[string]any{"type": "text", "text": " please fix this"}}}}}
	d, err := deliver(t, tr, comment(adf, bryan))
	require.NoError(t, err)
	ev := d.Events[0]
	assert.Equal(t, tracker.EventMentioned, ev.Kind)
	assert.Equal(t, "10010", ev.CommentID)
	assert.Equal(t, "@kōjō please fix this", ev.Text)
	assert.True(t, strings.HasSuffix(ev.URL, "/browse/PAY-7?focusedCommentId=10010"), ev.URL)

	// In wiki markup, [~accountid:...].
	d, err = deliver(t, tr, comment("[~accountid:"+kojoID+"] please fix this", bryan))
	require.NoError(t, err)
	assert.Equal(t, tracker.EventMentioned, d.Events[0].Kind)

	_, err = deliver(t, tr, comment("no mention here, only kōjō's name", bryan))
	assert.ErrorIs(t, err, tracker.ErrIgnored)
	_, err = deliver(t, tr, comment(adf, kojoID))
	assert.ErrorIs(t, err, tracker.ErrIgnored, "kōjō's own comment")
}

func TestReadCommentAndMove(t *testing.T) {
	ctx := context.Background()
	tr, api := newTracker(t, config.Jira{Status: config.TrackerStatus{Started: "In Progress", Review: "in review"}})
	require.NoError(t, tr.Check(ctx))

	tk, err := tr.GetTicket(ctx, "PAY-7")
	require.NoError(t, err)
	assert.Equal(t, "10002", tk.ID)
	assert.Equal(t, "PAY-7", tk.Key)
	assert.True(t, strings.HasSuffix(tk.URL, "/browse/PAY-7"), tk.URL)
	assert.Equal(t, "Refunds fail for EUR", tk.Title)
	assert.Equal(t, "Main order flow broken\n\n- EUR only", tk.Description, "ADF is read as text")
	assert.Equal(t, []string{"PAY"}, tk.Projects)
	assert.Equal(t, []string{"payments", "kojo"}, tk.Labels)
	require.Len(t, tk.Comments, 2)
	assert.Equal(t, "Seen since v2", tk.Comments[0].Body, "comments are oldest first")
	assert.Equal(t, bryan, tk.Comments[0].Author.ID)
	assert.Empty(t, tk.Comments[0].Author.Email, "Jira's own address is never used")

	_, err = tr.GetTicket(ctx, "NOPE-1")
	require.ErrorIs(t, err, tracker.ErrNotFound)

	_, err = tr.Comment(ctx, tk.ID, "Done: [pull request](https://forge.test/pr/1)\n\n- one\n- two\n\n```\ncode\n```")
	require.NoError(t, err)
	posts := api.posts["/rest/api/3/issue/10002/comment"]
	require.Len(t, posts, 1)
	assert.JSONEq(t, `{"body":{"type":"doc","version":1,"content":[
		{"type":"paragraph","content":[{"type":"text","text":"Done: "},{"type":"text","text":"pull request","marks":[{"type":"link","attrs":{"href":"https://forge.test/pr/1"}}]}]},
		{"type":"bulletList","content":[
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"one"}]}]},
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"two"}]}]}]},
		{"type":"codeBlock","content":[{"type":"text","text":"code"}]}]}}`, string(posts[0]), "comments are ADF")

	require.NoError(t, tr.Move(ctx, tk.ID, tracker.StageStarted))
	moves := api.posts["/rest/api/3/issue/10002/transitions"]
	require.Len(t, moves, 1)
	assert.JSONEq(t, `{"transition":{"id":"11"}}`, string(moves[0]))

	api.status = "In Review"
	require.NoError(t, tr.Move(ctx, tk.ID, tracker.StageReview))
	assert.Len(t, api.posts["/rest/api/3/issue/10002/transitions"], 1, "an issue already in the status is left alone")

	stuck, _ := newTracker(t, config.Jira{Status: config.TrackerStatus{Started: "Doing"}})
	require.ErrorContains(t, stuck.Move(ctx, tk.ID, tracker.StageStarted), `no transition of issue 10002 leads to the status "Doing"`)

	wrong, err := jira.New(config.Jira{BaseURL: "http://127.0.0.1:1", Email: email, APIToken: token, WebhookSecret: secret})
	require.NoError(t, err)
	require.Error(t, wrong.Check(ctx))
}
