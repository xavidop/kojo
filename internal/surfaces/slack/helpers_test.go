package slack

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/test/slackmock"
)

const (
	testSecret   = "test-signing-secret"
	testBotToken = "xoxb-test"
	testAppToken = "xapp-1-test"
)

var ana = slackmock.User{ID: "U1ANA", Name: "ana", RealName: "Ana Ruiz", Email: "ana@example.com"}

// recorder is a chat.Handler that keeps what it receives.
type recorder struct {
	mu       sync.Mutex
	messages []chat.Incoming
	actions  []chat.Action
	err      error // returned by both methods when set
}

func (r *recorder) OnMessage(_ context.Context, m chat.Incoming) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.messages = append(r.messages, m)
	return nil
}

func (r *recorder) OnAction(_ context.Context, a chat.Action) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.actions = append(r.actions, a)
	return nil
}

func (r *recorder) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *recorder) Messages() []chat.Incoming {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chat.Incoming(nil), r.messages...)
}

func (r *recorder) Actions() []chat.Action {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chat.Action(nil), r.actions...)
}

// stack is an http-mode adapter wired to a Slack mock in both directions.
type stack struct {
	mock    *slackmock.Mock
	adapter *Adapter
	handler *recorder
	routes  map[string]http.Handler
	kojo    *httptest.Server
}

func newMock(t *testing.T) *slackmock.Mock {
	t.Helper()
	mock := slackmock.New(slackmock.Options{
		SigningSecret: testSecret,
		BotToken:      testBotToken,
		AppToken:      testAppToken,
		Users:         []slackmock.User{ana},
		PingInterval:  50 * time.Millisecond,
		AckTimeout:    time.Second,
	})
	mock.Start()
	t.Cleanup(mock.Close)
	return mock
}

func newHTTPStack(t *testing.T) *stack {
	t.Helper()
	mock := newMock(t)
	adapter, err := New(config.Slack{
		Mode:          ModeHTTP,
		BotToken:      testBotToken,
		SigningSecret: testSecret,
		APIURL:        mock.APIURL(),
	}, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)

	handler := &recorder{}
	routes := adapter.Routes(handler)
	mux := http.NewServeMux()
	for path, h := range routes {
		mux.Handle(path, h)
	}
	kojo := httptest.NewServer(mux)
	t.Cleanup(kojo.Close)
	mock.SetKojoURL(kojo.URL)

	return &stack{mock: mock, adapter: adapter, handler: handler, routes: routes, kojo: kojo}
}

// postEvent delivers a hand-written Events API body, signed, straight to the
// events handler.
func (s *stack) postEvent(t *testing.T, body string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	return s.post(t, EventsPath, "application/json", body, header...)
}

// postInteraction delivers an interaction payload, form-encoded and signed.
func (s *stack) postInteraction(t *testing.T, payload string) *httptest.ResponseRecorder {
	t.Helper()
	return s.post(t, InteractivePath, "application/x-www-form-urlencoded", url.Values{"payload": {payload}}.Encode())
}

func (s *stack) post(t *testing.T, path, contentType, body string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := signedRequest(path, contentType, body)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	s.routes[path].ServeHTTP(rec, req)
	return rec
}

// signedRequest builds a POST the way Slack signs it.
func signedRequest(path, contentType, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(headerTimestamp, timestamp)
	req.Header.Set(headerSignature, slackmock.Sign(testSecret, timestamp, []byte(body)))
	return req
}

// eventBody builds an event_callback body around an inner event.
func eventBody(t *testing.T, eventID string, inner map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"token":      "x",
		"team_id":    slackmock.TeamID,
		"api_app_id": slackmock.AppID,
		"type":       "event_callback",
		"event_id":   eventID,
		"event_time": time.Now().Unix(),
		"event":      inner,
	})
	require.NoError(t, err)
	return string(body)
}
