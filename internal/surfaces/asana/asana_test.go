package asana_test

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
	"github.com/xavidop/kojo/internal/surfaces/asana"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

const (
	token  = "asana-pat"
	kojoID = "1100000000000001"
	greg   = "12345"
	// handshakeSecret is the secret of the documented handshake.
	handshakeSecret = "b537207f20cbfa02357cf448134da559e8bd39d61597dcd5631b8012eae53e81"
)

// fakeAsana is Asana's REST API, answering in its {"data": ...} envelope
// with the shapes of Asana's OpenAPI description.
type fakeAsana struct {
	t       *testing.T
	mu      sync.Mutex
	posts   map[string][]string
	section string
	// target receives the handshake when a webhook is created.
	handshake func(target string) (string, error)
}

func (f *fakeAsana) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+token {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errors":[{"message":"Not Authorized"}]}`))
		return
	}
	data := func(v string) { _, _ = w.Write([]byte(`{"data":` + v + `}`)) }
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.posts[r.URL.Path] = append(f.posts[r.URL.Path], string(body))
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/webhooks":
			// The handshake happens while the creation is open.
			var in struct {
				Data struct {
					Target string `json:"target"`
				} `json:"data"`
			}
			require.NoError(f.t, json.Unmarshal(body, &in))
			echoed, err := f.handshake(in.Data.Target)
			if err != nil || echoed != handshakeSecret {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errors":[{"message":"The remote server did not respond with the handshake secret."}]}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data":{"gid":"9900","resource_type":"webhook","active":true},"X-Hook-Secret":"` + handshakeSecret + `"}`))
		case strings.HasSuffix(r.URL.Path, "/stories"):
			w.WriteHeader(http.StatusCreated)
			data(`{"gid":"5001","resource_type":"story","resource_subtype":"comment_added"}`)
		default:
			data(`{}`)
		}
		return
	}
	switch r.URL.Path {
	case "/users/me":
		data(`{"gid":"` + kojoID + `","resource_type":"user","name":"kōjō"}`)
	case "/stories/7001":
		data(`{"gid":"7001","resource_type":"story","resource_subtype":"comment_added","text":"@kōjō can you fix this?",
			"html_text":"<body><a href=\"https://app.asana.com/0/` + kojoID + `/list\" data-asana-accessible=\"true\" data-asana-dynamic=\"true\" data-asana-type=\"user\" data-asana-gid=\"` + kojoID + `\">@kōjō</a> can you fix this?</body>",
			"created_by":{"gid":"` + greg + `","resource_type":"user","name":"Greg Sanchez"},"target":{"gid":"12345","resource_type":"task"}}`)
	case "/stories/7002":
		data(`{"gid":"7002","resource_type":"story","resource_subtype":"comment_added","text":"@Tim look",
			"html_text":"<body><a href=\"https://app.asana.com/0/4168466/list\" data-asana-accessible=\"true\" data-asana-dynamic=\"true\" data-asana-type=\"user\" data-asana-gid=\"4168112\">@Tim Bizzaro</a> look</body>",
			"created_by":{"gid":"` + greg + `","name":"Greg Sanchez"},"target":{"gid":"12345","resource_type":"task"}}`)
	case "/tasks/12345":
		data(`{"gid":"12345","name":"Bug Task","notes":"The checkout button does nothing.","permalink_url":"https://app.asana.com/0/1209/12345",
			"projects":[{"gid":"1209"}],"tags":[{"gid":"t1","name":"bug"}],
			"memberships":[{"project":{"gid":"1209"},"section":{"gid":"s1","name":"` + f.section + `"}}]}`)
	case "/tasks/12345/stories":
		assert.Equal(f.t, "comment_added", r.URL.Query().Get("resource_subtype"))
		assert.Equal(f.t, "false", r.URL.Query().Get("sort_ascending"), "the newest comments")
		data(`[{"gid":"7001","resource_type":"story","created_at":"2012-02-22T02:06:58.147Z","created_by":{"gid":"` + greg + `","name":"Greg Sanchez"},"resource_subtype":"comment_added","text":"Seen on mobile"}]`)
	case "/projects/1209/sections":
		data(`[{"gid":"s1","name":"Backlog"},{"gid":"s2","name":"Doing"},{"gid":"s3","name":"Review"}]`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[{"message":"Not Found"}]}`))
	}
}

func newTracker(t *testing.T, cfg config.Asana) (*asana.Tracker, *fakeAsana, *httptest.Server) {
	t.Helper()
	api := &fakeAsana{t: t, posts: map[string][]string{}, section: "Backlog"}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	cfg.Token, cfg.APIURL = token, srv.URL
	tr, err := asana.New(cfg)
	require.NoError(t, err)
	return tr, api, srv
}

func deliver(t *testing.T, tr *asana.Tracker, secret string, body []byte) (*tracker.Delivery, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/webhooks/asana", bytes.NewReader(body))
	r.Header.Set(asana.HookSignatureHeader, tracker.SignHMAC(secret, body))
	return tr.ParseWebhook(r, body)
}

// documented is the event of Asana's events reference, as a delivery.
func documented(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("testdata/events.json")
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func TestHandshakeAndSignature(t *testing.T) {
	tr, _, _ := newTracker(t, config.Asana{WebhookSecrets: []string{"first", "second"}})

	// The handshake is answered with the secret it carries, and has no
	// events.
	r := httptest.NewRequest(http.MethodPost, "/webhooks/asana", nil)
	r.Header.Set(asana.HookSecretHeader, handshakeSecret)
	d, err := tr.ParseWebhook(r, nil)
	require.NoError(t, err)
	assert.Empty(t, d.Events)
	assert.Equal(t, handshakeSecret, d.Reply.Get(asana.HookSecretHeader))

	body, err := json.Marshal(documented(t))
	require.NoError(t, err)
	_, err = deliver(t, tr, "third", body)
	require.ErrorIs(t, err, tracker.ErrBadSignature)
	r = httptest.NewRequest(http.MethodPost, "/webhooks/asana", bytes.NewReader(body))
	_, err = tr.ParseWebhook(r, body)
	require.ErrorIs(t, err, tracker.ErrBadSignature, "an unsigned delivery is refused")

	// Either webhook's secret verifies; the documented event (Greg assigned
	// the task to himself) has nothing for kōjō.
	_, err = deliver(t, tr, "second", body)
	require.ErrorIs(t, err, tracker.ErrIgnored)

	// A heartbeat has no events.
	_, err = deliver(t, tr, "first", []byte(`{"events":[]}`))
	require.ErrorIs(t, err, tracker.ErrIgnored)

	none, _, _ := newTracker(t, config.Asana{})
	_, err = deliver(t, none, "", body)
	require.ErrorIs(t, err, tracker.ErrBadSignature, "without a configured secret every delivery is refused")
}

func TestATaskAssignedToKojo(t *testing.T) {
	tr, _, _ := newTracker(t, config.Asana{WebhookSecrets: []string{"s"}, Users: map[string]string{greg: "greg@acme.test"}})
	p := documented(t)
	p["events"].([]any)[0].(map[string]any)["change"].(map[string]any)["new_value"] = map[string]any{"gid": kojoID, "resource_type": "user"}
	body, err := json.Marshal(p)
	require.NoError(t, err)
	d, err := deliver(t, tr, "s", body)
	require.NoError(t, err)
	require.Len(t, d.Events, 1)
	ev := d.Events[0]
	assert.Equal(t, tracker.EventAssigned, ev.Kind)
	assert.Equal(t, "12345", ev.TicketID)
	assert.Equal(t, tracker.Person{ID: greg, Name: "Greg Sanchez", Email: "greg@acme.test"}, ev.Actor)
	assert.Equal(t, "task:12345:assigned:2012-02-22T02:06:58.147Z", ev.DeliveryID)

	// kōjō assigning itself is its own change.
	p["events"].([]any)[0].(map[string]any)["user"] = map[string]any{"gid": kojoID, "resource_type": "user"}
	body, err = json.Marshal(p)
	require.NoError(t, err)
	_, err = deliver(t, tr, "s", body)
	require.ErrorIs(t, err, tracker.ErrIgnored)
}

func TestACommentThatMentionsKojo(t *testing.T) {
	tr, _, _ := newTracker(t, config.Asana{WebhookSecrets: []string{"s"}})
	story := func(gid string) []byte {
		b, err := json.Marshal(map[string]any{"events": []any{map[string]any{
			"user":     map[string]any{"gid": greg, "resource_type": "user"},
			"resource": map[string]any{"gid": gid, "resource_type": "story", "resource_subtype": "comment_added"},
			"action":   "added", "created_at": "2012-02-22T02:06:58.147Z",
			"parent": map[string]any{"gid": "12345", "resource_type": "task"}}}})
		require.NoError(t, err)
		return b
	}
	// The event names the story; its text is read from the API.
	d, err := deliver(t, tr, "s", story("7001"))
	require.NoError(t, err)
	ev := d.Events[0]
	assert.Equal(t, tracker.EventMentioned, ev.Kind)
	assert.Equal(t, "12345", ev.TicketID)
	assert.Equal(t, "7001", ev.CommentID)
	assert.Equal(t, "@kōjō can you fix this?", ev.Text)
	assert.Equal(t, greg, ev.Actor.ID)
	assert.Empty(t, ev.Actor.Email, "an unmapped user has no email")

	_, err = deliver(t, tr, "s", story("7002"))
	require.ErrorIs(t, err, tracker.ErrIgnored, "a mention of someone else")
	_, err = deliver(t, tr, "s", story("7003"))
	require.ErrorIs(t, err, tracker.ErrIgnored, "a story that is gone (Asana consolidates them)")
}

func TestReadCommentAndMove(t *testing.T) {
	ctx := context.Background()
	tr, api, _ := newTracker(t, config.Asana{WebhookSecrets: []string{"s"}, Status: config.TrackerStatus{Started: "Doing", Review: "review"}})
	require.NoError(t, tr.Check(ctx))

	tk, err := tr.GetTicket(ctx, "12345")
	require.NoError(t, err)
	assert.Equal(t, "asana", tk.Tracker)
	assert.Empty(t, tk.Key, "Asana tasks have no key")
	assert.Equal(t, "https://app.asana.com/0/1209/12345", tk.URL)
	assert.Equal(t, "The checkout button does nothing.", tk.Description)
	assert.Equal(t, []string{"1209"}, tk.Projects)
	assert.Equal(t, []string{"bug"}, tk.Labels)
	assert.Equal(t, "Backlog", tk.Status)
	require.Len(t, tk.Comments, 1)
	assert.Equal(t, "Seen on mobile", tk.Comments[0].Body)

	_, err = tr.GetTicket(ctx, "999")
	require.ErrorIs(t, err, tracker.ErrNotFound)

	_, err = tr.Comment(ctx, "12345", "Done: https://forge.test/pr/1")
	require.NoError(t, err)
	assert.JSONEq(t, `{"data":{"text":"Done: https://forge.test/pr/1"}}`, api.posts["/tasks/12345/stories"][0])

	require.NoError(t, tr.Move(ctx, "12345", tracker.StageStarted))
	assert.JSONEq(t, `{"data":{"task":"12345"}}`, api.posts["/sections/s2/addTask"][0])
	api.section = "Review"
	require.NoError(t, tr.Move(ctx, "12345", tracker.StageReview))
	assert.Empty(t, api.posts["/sections/s3/addTask"], "a task already in the section is left alone")

	nowhere, _, _ := newTracker(t, config.Asana{Status: config.TrackerStatus{Started: "Shipping"}})
	require.ErrorContains(t, nowhere.Move(ctx, "12345", tracker.StageStarted), `has a section named "Shipping"`)
	require.ErrorContains(t, nowhere.Check(ctx), "no webhook secret is configured")
}

// kojo setup asana creates a webhook: Asana sends the handshake to kōjō
// while the creation is open, kōjō echoes it, and the secret comes back in
// the creation's answer.
func TestCreateWebhookWithTheHandshake(t *testing.T) {
	tr, api, srv := newTracker(t, config.Asana{})
	kojo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d, err := tr.ParseWebhook(r, body)
		if !assert.NoError(t, err) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		for k, v := range d.Reply {
			w.Header()[k] = v
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(kojo.Close)
	api.handshake = func(target string) (string, error) {
		req, err := http.NewRequest(http.MethodPost, target, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set(asana.HookSecretHeader, handshakeSecret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.Header.Get(asana.HookSecretHeader), nil
	}

	wh, err := asana.CreateWebhook(context.Background(), srv.URL, token, "1209", kojo.URL+"/webhooks/asana")
	require.NoError(t, err)
	assert.Equal(t, &asana.Webhook{GID: "9900", Project: "1209", Secret: handshakeSecret}, wh)
	var sent struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(api.posts["/webhooks"][0]), &sent))
	assert.Equal(t, "1209", sent.Data["resource"])
	assert.Equal(t, kojo.URL+"/webhooks/asana", sent.Data["target"])
	assert.Len(t, sent.Data["filters"], 2)

	// A target that does not answer the handshake: no webhook.
	api.handshake = func(string) (string, error) { return "", nil }
	_, err = asana.CreateWebhook(context.Background(), srv.URL, token, "1209", "https://elsewhere.test/hook")
	require.ErrorContains(t, err, "did not respond with the handshake secret")
}
