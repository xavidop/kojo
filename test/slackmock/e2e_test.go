package slackmock_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/slack"
	"github.com/xavidop/kojo/test/slackmock"
)

const (
	secret   = "e2e-signing-secret"
	botToken = "xoxb-e2e"
)

// factory stands in for the kōjō core. Like the core, its handler methods
// only enqueue; a worker does the talking.
type factory struct {
	adapter chat.Adapter
	queue   chan any

	mu       sync.Mutex
	messages []chat.Incoming
	actions  []chat.Action
	approval map[string]chat.Approval // by approval ID
	errs     []error
}

func (f *factory) OnMessage(_ context.Context, m chat.Incoming) error {
	f.mu.Lock()
	f.messages = append(f.messages, m)
	f.mu.Unlock()
	f.queue <- m
	return nil
}

func (f *factory) OnAction(_ context.Context, a chat.Action) error {
	f.mu.Lock()
	f.actions = append(f.actions, a)
	f.mu.Unlock()
	f.queue <- a
	return nil
}

// work plays a session: acknowledge the request in its thread, report, ask
// before opening the PR, and act on the answer.
func (f *factory) work(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case item := <-f.queue:
			switch v := item.(type) {
			case chat.Incoming:
				f.note(f.session(ctx, v))
			case chat.Action:
				f.note(f.decide(ctx, v))
			}
		}
	}
}

func (f *factory) session(ctx context.Context, m chat.Incoming) error {
	ref, err := f.adapter.Post(ctx, m.Thread, chat.Outgoing{Text: "On it, " + m.UserName + "…"})
	if err != nil {
		return err
	}
	if err := f.adapter.Update(ctx, ref, chat.Outgoing{Text: "**Fixed** `TestQueue` in [internal/queue](https://forge.example.com/acme/api)"}); err != nil {
		return err
	}
	approval := chat.Approval{ID: "session-" + m.MessageID, Title: "Open PR?", Text: "1 file changed, tests pass."}
	f.mu.Lock()
	f.approval[approval.ID] = approval
	f.mu.Unlock()
	_, err = f.adapter.AskApproval(ctx, m.Thread, approval)
	return err
}

func (f *factory) decide(ctx context.Context, a chat.Action) error {
	f.mu.Lock()
	approval := f.approval[a.ApprovalID]
	f.mu.Unlock()
	outcome := "Denied by @" + a.UserName
	reply := "Nothing was opened."
	if a.Value == "approve" {
		outcome = "Approved by @" + a.UserName
		reply = "Draft PR opened: https://forge.example.com/acme/api/pulls/7"
	}
	if err := f.adapter.ResolveApproval(ctx, a.Message, approval, outcome); err != nil {
		return err
	}
	_, err := f.adapter.Post(ctx, a.Message.Thread, chat.Outgoing{Text: reply})
	return err
}

func (f *factory) note(err error) {
	if err != nil {
		f.mu.Lock()
		f.errs = append(f.errs, err)
		f.mu.Unlock()
	}
}

func (f *factory) snapshot() (messages []chat.Incoming, actions []chat.Action, errs []error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]chat.Incoming(nil), f.messages...), append([]chat.Action(nil), f.actions...), append([]error(nil), f.errs...)
}

// TestEndToEnd runs the flow of the design's end-to-end layer, "Slack
// mention → threaded reply → approval button", with the adapter in http
// mode, its API URL pointed at the mock, and the mock driven through its
// control API the way a script or a browser test drives it.
func TestEndToEnd(t *testing.T) {
	t.Parallel()

	mock := slackmock.New(slackmock.Options{
		SigningSecret: secret,
		BotToken:      botToken,
		Users:         []slackmock.User{{ID: "U1ANA", Name: "ana", RealName: "Ana Ruiz", Email: "ana@example.com"}},
	})
	mockURL := mock.Start()
	t.Cleanup(mock.Close)

	adapter, err := slack.New(config.Slack{
		Mode:          slack.ModeHTTP,
		BotToken:      botToken,
		SigningSecret: secret,
		APIURL:        mock.APIURL(),
	}, slack.WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	require.NoError(t, adapter.Check(context.Background()))

	core := &factory{adapter: adapter, queue: make(chan any, 16), approval: map[string]chat.Approval{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go core.work(ctx)

	// kōjō's public server, with the adapter's routes mounted.
	mux := http.NewServeMux()
	for path, h := range adapter.Routes(core) {
		mux.Handle(path, h)
	}
	kojo := httptest.NewServer(mux)
	t.Cleanup(kojo.Close)
	mock.SetKojoURL(kojo.URL)

	// Slack checks the request URL when it is saved.
	control(t, mockURL, "POST", "/mock/verify", nil, nil)

	// Ana mentions the bot in a channel.
	var mention slackmock.Sent
	control(t, mockURL, "POST", "/mock/mention", map[string]string{
		"channel": "C0API", "user": "U1ANA", "text": "TestQueue is flaky, can you fix it?",
	}, &mention)
	require.NotEmpty(t, mention.TS)

	// The factory answers in the thread of the mention and asks to open a PR.
	thread := eventually(t, mockURL, mention.TS, func(msgs []slackmock.Message) bool {
		return len(msgs) == 2 && msgs[0].Updates == 1 && len(msgs[1].Buttons) == 2
	})
	assert.Equal(t, "*Fixed* `TestQueue` in <https://forge.example.com/acme/api|internal/queue>", thread[0].Text)
	assert.Equal(t, mention.TS, thread[0].ThreadTS)
	assert.Equal(t, "Open PR?\n1 file changed, tests pass.", thread[1].BlockText)
	assert.Equal(t, "Approve", thread[1].Buttons[0].Label)
	assert.Equal(t, "Deny", thread[1].Buttons[1].Label)

	messages, _, _ := core.snapshot()
	require.Len(t, messages, 1)
	assert.Equal(t, "TestQueue is flaky, can you fix it?", messages[0].Text)
	assert.Equal(t, "ana@example.com", messages[0].UserEmail)

	// Slack retries the event: nothing happens twice.
	control(t, mockURL, "POST", "/mock/redeliver", map[string]string{"event_id": mention.EventID}, nil)

	// Ana approves.
	control(t, mockURL, "POST", "/mock/click", map[string]string{
		"channel": thread[1].Channel, "ts": thread[1].TS, "value": "approve", "user": "U1ANA",
	}, nil)

	thread = eventually(t, mockURL, mention.TS, func(msgs []slackmock.Message) bool {
		return len(msgs) == 3 && len(msgs[1].Buttons) == 0
	})
	assert.Equal(t, "Open PR?\n1 file changed, tests pass.\nApproved by @Ana Ruiz", thread[1].BlockText)
	assert.Equal(t, "Draft PR opened: https://forge.example.com/acme/api/pulls/7", thread[2].Text)
	assert.Equal(t, mention.TS, thread[2].ThreadTS)

	messages, actions, errs := core.snapshot()
	assert.Empty(t, errs)
	assert.Len(t, messages, 1, "the redelivered event was dropped")
	require.Len(t, actions, 1)
	assert.Equal(t, "session-"+mention.TS, actions[0].ApprovalID)
	assert.Equal(t, "approve", actions[0].Value)
	assert.Equal(t, "ana@example.com", actions[0].UserEmail)

	// The buttons are gone: a second click has nothing to hit.
	status := control(t, mockURL, "POST", "/mock/click", map[string]string{
		"channel": thread[1].Channel, "ts": thread[1].TS, "value": "approve", "user": "U1ANA",
	}, nil, http.StatusNotFound)
	assert.Equal(t, http.StatusNotFound, status)

	// A DM starts its own thread.
	var dm slackmock.Sent
	control(t, mockURL, "POST", "/mock/dm", map[string]string{"user": "U1ANA", "text": "same for TestCache"}, &dm)
	assert.Equal(t, slackmock.DMChannel("U1ANA"), dm.Channel)
	eventually(t, mockURL, dm.TS, func(msgs []slackmock.Message) bool { return len(msgs) == 2 })
	messages, _, errs = core.snapshot()
	assert.Empty(t, errs)
	require.Len(t, messages, 2)
	assert.True(t, messages[1].Direct)
}

// control calls the mock's control API and decodes the answer into out. It
// fails the test unless the status is the wanted one (200 by default).
func control(t *testing.T, base, method, path string, in, out any, want ...int) int {
	t.Helper()
	var body bytes.Buffer
	if in != nil {
		require.NoError(t, json.NewEncoder(&body).Encode(in))
	}
	req, err := http.NewRequestWithContext(context.Background(), method, base+path, &body)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	wantStatus := http.StatusOK
	if len(want) > 0 {
		wantStatus = want[0]
	}
	var raw json.RawMessage
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&raw))
	require.Equal(t, wantStatus, resp.StatusCode, "%s %s: %s", method, path, strings.TrimSpace(string(raw)))
	if out != nil {
		require.NoError(t, json.Unmarshal(raw, out))
	}
	return resp.StatusCode
}

// eventually polls GET /mock/messages for a thread until ok accepts it.
func eventually(t *testing.T, base, threadTS string, ok func([]slackmock.Message) bool) []slackmock.Message {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		// A fresh value each time: decoding into the previous answer would
		// keep the fields the new one omits.
		var got struct {
			Messages []slackmock.Message `json:"messages"`
		}
		control(t, base, "GET", "/mock/messages?thread_ts="+threadTS, nil, &got)
		if ok(got.Messages) {
			return got.Messages
		}
		if time.Now().After(deadline) {
			t.Fatalf("the thread never got there: %+v", got.Messages)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
