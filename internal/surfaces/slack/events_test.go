package slack

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/test/slackmock"
)

// The worked example of Slack's "Verifying requests from Slack" guide.
const (
	docSecret    = "8f742231b10e8888abcd99yyyzzz85a5"
	docTimestamp = "1531420618"
	docBody      = "token=xyzz0WbapA4vBCDEFasx0q6G&team_id=T1DC2JH3J&team_domain=testteamnow&channel_id=G8PSS9T3V&channel_name=foobar&user_id=U2CERLKJA&user_name=roadrunner&command=%2Fwebhook-collect&text=&response_url=https%3A%2F%2Fhooks.slack.com%2Fcommands%2FT1DC2JH3J%2F397700885554%2F96rGlfmibIGlgcZRskXaIFfN&trigger_id=398738663015.47445629121.803a0bc887a14d10d2c447fce8b6703c"
	docSignature = "v0=a2114d57b48eac39b9ad189dd8316235a7b4a8d21a10bd27519666489c69b503"
)

func TestVerifySignature(t *testing.T) {
	t.Parallel()
	sentAt := time.Unix(1531420618, 0)
	header := func(signature, timestamp string) http.Header {
		h := http.Header{}
		if signature != "" {
			h.Set(headerSignature, signature)
		}
		if timestamp != "" {
			h.Set(headerTimestamp, timestamp)
		}
		return h
	}

	tests := []struct {
		name   string
		secret string
		header http.Header
		body   string
		now    time.Time
		want   error
	}{
		{name: "the example of Slack's documentation", secret: docSecret, header: header(docSignature, docTimestamp), body: docBody, now: sentAt},
		{name: "four minutes later", secret: docSecret, header: header(docSignature, docTimestamp), body: docBody, now: sentAt.Add(4 * time.Minute)},
		{name: "clock four minutes behind", secret: docSecret, header: header(docSignature, docTimestamp), body: docBody, now: sentAt.Add(-4 * time.Minute)},
		{name: "six minutes later", secret: docSecret, header: header(docSignature, docTimestamp), body: docBody, now: sentAt.Add(6 * time.Minute), want: errStaleTimestamp},
		{name: "timestamp from the future", secret: docSecret, header: header(docSignature, docTimestamp), body: docBody, now: sentAt.Add(-6 * time.Minute), want: errStaleTimestamp},
		{name: "body changed", secret: docSecret, header: header(docSignature, docTimestamp), body: docBody + "&x=1", now: sentAt, want: errBadSignature},
		{name: "another secret", secret: "not-the-secret", header: header(docSignature, docTimestamp), body: docBody, now: sentAt, want: errBadSignature},
		{name: "timestamp changed", secret: docSecret, header: header(docSignature, "1531420619"), body: docBody, now: sentAt, want: errBadSignature},
		{name: "no signature", secret: docSecret, header: header("", docTimestamp), body: docBody, now: sentAt, want: errNoSignature},
		{name: "no timestamp", secret: docSecret, header: header(docSignature, ""), body: docBody, now: sentAt, want: errNoSignature},
		{name: "no secret", secret: "", header: header(docSignature, docTimestamp), body: docBody, now: sentAt, want: errNoSignature},
		{name: "timestamp not a number", secret: docSecret, header: header(docSignature, "yesterday"), body: docBody, now: sentAt, want: errBadTimestamp},
		{name: "wrong version", secret: docSecret, header: header(strings.Replace(docSignature, "v0=", "v1=", 1), docTimestamp), body: docBody, now: sentAt, want: errBadSignature},
		{name: "not hex", secret: docSecret, header: header("v0=zz", docTimestamp), body: docBody, now: sentAt, want: errBadSignature},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := verifySignature(tt.secret, tt.header, []byte(tt.body), tt.now)
			if tt.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.want)
		})
	}
}

func TestRoutesRejectUnsignedRequests(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	body := eventBody(t, "Ev1", map[string]any{
		"type": "app_mention", "user": ana.ID, "text": "<@" + slackmock.BotUserID + "> hi", "ts": "1.1", "channel": "C1",
	})

	for _, path := range []string{EventsPath, InteractivePath} {
		// No signature at all.
		rec := httptest.NewRecorder()
		s.routes[path].ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)

		// Signed with another secret.
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		req.Header.Set(headerTimestamp, timestamp)
		req.Header.Set(headerSignature, slackmock.Sign("another-secret", timestamp, []byte(body)))
		rec = httptest.NewRecorder()
		s.routes[path].ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)

		// Signed correctly, six minutes ago.
		req = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		timestamp = strconv.FormatInt(time.Now().Add(-6*time.Minute).Unix(), 10)
		req.Header.Set(headerTimestamp, timestamp)
		req.Header.Set(headerSignature, slackmock.Sign(testSecret, timestamp, []byte(body)))
		rec = httptest.NewRecorder()
		s.routes[path].ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)

		rec = httptest.NewRecorder()
		s.routes[path].ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, path)
	}
	assert.Empty(t, s.handler.Messages())
	assert.Empty(t, s.handler.Actions())
}

func TestURLVerification(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	rec := s.postEvent(t, `{"token":"x","challenge":"3eZbrw1aBm2rZgRNFdxV2595E9CY3gmdALWMmHkvFXO7tYXAYM8P","type":"url_verification"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var answer struct {
		Challenge string `json:"challenge"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
	assert.Equal(t, "3eZbrw1aBm2rZgRNFdxV2595E9CY3gmdALWMmHkvFXO7tYXAYM8P", answer.Challenge)

	// The mock checks the same exchange the way Slack does.
	require.NoError(t, s.mock.VerifyURL())
	assert.Empty(t, s.handler.Messages())
}

func TestMentionBecomesIncoming(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	sent, err := s.mock.SendMention("C0BUILD", ana.ID, "fix the &lt;build&gt; on <https://ci.example.com/42|run 42>")
	require.NoError(t, err)

	got := s.handler.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, chat.Incoming{
		// A top-level mention starts a thread under itself.
		Thread:    chat.Thread{Surface: "slack", Channel: "C0BUILD", ThreadID: sent.TS},
		MessageID: sent.TS,
		UserID:    ana.ID,
		UserName:  "Ana Ruiz",
		UserEmail: "ana@example.com",
		Text:      "fix the <build> on [run 42](https://ci.example.com/42)",
	}, got[0])

	// A mention inside a thread stays in that thread.
	reply, err := s.mock.SendReply("C0BUILD", sent.TS, ana.ID, "and the lint job")
	require.NoError(t, err)
	got = s.handler.Messages()
	require.Len(t, got, 2)
	assert.Equal(t, sent.TS, got[1].Thread.ThreadID)
	assert.Equal(t, reply.TS, got[1].MessageID)
	assert.Equal(t, "and the lint job", got[1].Text)
	assert.False(t, got[1].Direct)

	assert.Equal(t, 1, s.mock.APICalls("users.info"), "the sender is looked up once and cached")
}

func TestDirectMessageBecomesIncoming(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	sent, err := s.mock.SendDM(ana.ID, "what is running?")
	require.NoError(t, err)

	got := s.handler.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, chat.Incoming{
		Thread:    chat.Thread{Surface: "slack", Channel: slackmock.DMChannel(ana.ID), ThreadID: sent.TS},
		MessageID: sent.TS,
		UserID:    ana.ID,
		UserName:  "Ana Ruiz",
		UserEmail: "ana@example.com",
		Text:      "what is running?",
		Direct:    true,
	}, got[0])
}

func TestUnknownSenderIsDeliveredWithoutName(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	// The mock has no user U404: users.info answers user_not_found.
	rec := s.postEvent(t, eventBody(t, "EvGhost", map[string]any{
		"type": "message", "channel_type": "im", "user": "U404", "text": "hello", "ts": "10.1", "channel": "D404",
	}))
	require.Equal(t, http.StatusOK, rec.Code)

	got := s.handler.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, "U404", got[0].UserID)
	assert.Empty(t, got[0].UserName)
	assert.Empty(t, got[0].UserEmail)
}

func TestIgnoredEvents(t *testing.T) {
	t.Parallel()
	bot := "<@" + slackmock.BotUserID + "> "

	tests := []struct {
		name  string
		inner map[string]any
	}{
		{name: "the bot's own message in a DM", inner: map[string]any{
			"type": "message", "channel_type": "im", "user": slackmock.BotUserID, "bot_id": slackmock.BotID, "text": "on it", "ts": "2.1", "channel": "D1",
		}},
		{name: "the bot's own message by bot ID", inner: map[string]any{
			"type": "app_mention", "user": "U0OTHER", "bot_id": slackmock.BotID, "text": bot + "loop", "ts": "2.2", "channel": "C1",
		}},
		{name: "an edit", inner: map[string]any{
			"type": "message", "subtype": "message_changed", "channel_type": "im", "channel": "D1", "ts": "2.3",
			"message": map[string]any{"type": "message", "user": ana.ID, "text": "edited", "ts": "2.0"},
		}},
		{name: "a deletion", inner: map[string]any{
			"type": "message", "subtype": "message_deleted", "channel_type": "im", "channel": "D1", "ts": "2.4", "deleted_ts": "2.0",
		}},
		{name: "a join", inner: map[string]any{
			"type": "message", "subtype": "channel_join", "channel_type": "im", "user": ana.ID, "text": "joined", "ts": "2.5", "channel": "D1",
		}},
		{name: "a channel message without a mention", inner: map[string]any{
			"type": "message", "channel_type": "channel", "user": ana.ID, "text": "morning", "ts": "2.6", "channel": "C1",
		}},
		{name: "a message without a sender", inner: map[string]any{
			"type": "message", "channel_type": "im", "text": "?", "ts": "2.7", "channel": "D1",
		}},
		{name: "an event the app is not subscribed to", inner: map[string]any{
			"type": "reaction_added", "user": ana.ID, "reaction": "eyes", "item": map[string]any{"type": "message", "channel": "C1", "ts": "2.0"},
		}},
		{name: "an event type slack-go does not know", inner: map[string]any{"type": "something_new", "user": ana.ID}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newHTTPStack(t)
			rec := s.postEvent(t, eventBody(t, "EvIgnored"+strconv.Itoa(i), tt.inner))
			assert.Equal(t, http.StatusOK, rec.Code, "Slack must not retry an ignored event")
			assert.Empty(t, s.handler.Messages())
		})
	}
}

func TestOtherBotsAreHeard(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	s.mock.AddUser(slackmock.User{ID: "U0ALERTS", Name: "alerts", RealName: "Alerts"})

	rec := s.postEvent(t, eventBody(t, "EvBot", map[string]any{
		"type": "app_mention", "user": "U0ALERTS", "bot_id": "B0ALERTS",
		"text": "<@" + slackmock.BotUserID + "> the nightly build failed", "ts": "3.1", "channel": "C1",
	}))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, s.handler.Messages(), 1)
	assert.Equal(t, "the nightly build failed", s.handler.Messages()[0].Text)
}

func TestEventsWhileTheBotDoesNotKnowItself(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	// The mock refuses this token: auth.test and users.info both fail.
	adapter, err := New(config.Slack{
		Mode: ModeHTTP, BotToken: "xoxb-refused", SigningSecret: testSecret, APIURL: mock.APIURL(),
	}, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	handler := &recorder{}
	s := &stack{mock: mock, adapter: adapter, handler: handler, routes: adapter.Routes(handler)}

	// Any bot message could be the bot's own: ignored.
	rec := s.postEvent(t, eventBody(t, "EvA", map[string]any{
		"type": "app_mention", "user": "U0ALERTS", "bot_id": "B0ALERTS", "text": "<@U0WHO> build failed", "ts": "7.1", "channel": "C1",
	}))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, handler.Messages())

	// A person's mention is delivered, without the mention it starts with
	// and without a name.
	rec = s.postEvent(t, eventBody(t, "EvB", map[string]any{
		"type": "app_mention", "user": ana.ID, "text": "<@U0WHO> ask <@U2BOB> to review", "ts": "7.2", "channel": "C1",
	}))
	require.Equal(t, http.StatusOK, rec.Code)
	// A DM is delivered as written.
	rec = s.postEvent(t, eventBody(t, "EvC", map[string]any{
		"type": "message", "channel_type": "im", "user": ana.ID, "text": "<@U2BOB> is out today", "ts": "7.3", "channel": "D1",
	}))
	require.Equal(t, http.StatusOK, rec.Code)

	got := handler.Messages()
	require.Len(t, got, 2)
	assert.Equal(t, "ask <@U2BOB> to review", got[0].Text)
	assert.Empty(t, got[0].UserEmail)
	assert.Equal(t, "<@U2BOB> is out today", got[1].Text)
	assert.Equal(t, 1, mock.APICalls("auth.test"), "a failed auth.test is not repeated for every event")
}

func TestDuplicateEventsAreDropped(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	sent, err := s.mock.SendMention("C1", ana.ID, "deploy")
	require.NoError(t, err)
	require.Len(t, s.handler.Messages(), 1)

	// Slack retries with the same event ID and X-Slack-Retry-Num.
	require.NoError(t, s.mock.Redeliver(sent.EventID))
	require.NoError(t, s.mock.Redeliver(sent.EventID))
	assert.Len(t, s.handler.Messages(), 1)

	// The same message under another event ID is a duplicate too.
	rec := s.postEvent(t, eventBody(t, "EvOther", map[string]any{
		"type": "app_mention", "user": ana.ID, "text": "<@" + slackmock.BotUserID + "> deploy", "ts": sent.TS, "channel": "C1",
	}))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, s.handler.Messages(), 1)

	// Another message is not.
	_, err = s.mock.SendMention("C1", ana.ID, "deploy again")
	require.NoError(t, err)
	assert.Len(t, s.handler.Messages(), 2)
}

func TestRefusedEventIsRetried(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	// The handler cannot enqueue: Slack gets a 500 and will retry.
	s.handler.fail(errors.New("queue is down"))
	body := eventBody(t, "EvRetry", map[string]any{
		"type": "app_mention", "user": ana.ID, "text": "<@" + slackmock.BotUserID + "> ship it", "ts": "4.1", "channel": "C1",
	})
	rec := s.postEvent(t, body)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "queue is down", "the handler's error stays in the log")

	// The retry is not mistaken for a duplicate.
	s.handler.fail(nil)
	rec = s.postEvent(t, body, headerRetryNum, "1", headerRetryReason, "http_error")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, s.handler.Messages(), 1)
	assert.Equal(t, "ship it", s.handler.Messages()[0].Text)

	// A second retry of the now accepted event is.
	rec = s.postEvent(t, body, headerRetryNum, "2", headerRetryReason, "http_error")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, s.handler.Messages(), 1)
}

func TestSlowHandlerIsAcknowledgedInTime(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	s.adapter.ackBudget = 20 * time.Millisecond

	release := make(chan struct{})
	done := make(chan chat.Incoming, 1)
	slow := handlerFunc(func(m chat.Incoming) error {
		<-release
		done <- m
		return nil
	})
	routes := s.adapter.Routes(slow)

	rec := httptest.NewRecorder()
	routes[EventsPath].ServeHTTP(rec, signedRequest(EventsPath, "application/json", eventBody(t, "EvSlow", map[string]any{
		"type": "app_mention", "user": ana.ID, "text": "<@" + slackmock.BotUserID + "> think hard", "ts": "5.1", "channel": "C1",
	})))
	require.Equal(t, http.StatusOK, rec.Code, "the request is acknowledged while the handler still runs")

	// The work goes on after the acknowledgement.
	close(release)
	select {
	case m := <-done:
		assert.Equal(t, "think hard", m.Text)
	case <-time.After(5 * time.Second):
		t.Fatal("the handler never finished")
	}
}

func TestHandlerPanicIsAnError(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	routes := s.adapter.Routes(handlerFunc(func(chat.Incoming) error { panic("boom") }))

	rec := httptest.NewRecorder()
	routes[EventsPath].ServeHTTP(rec, signedRequest(EventsPath, "application/json", eventBody(t, "EvPanic", map[string]any{
		"type": "app_mention", "user": ana.ID, "text": "<@" + slackmock.BotUserID + "> hi", "ts": "6.1", "channel": "C1",
	})))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestBlockActionsBecomeAction(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	// The payload Slack documents for a button click, trimmed to what matters.
	payload := `{
		"type": "block_actions",
		"user": {"id": "` + ana.ID + `", "username": "ana", "name": "ana", "team_id": "T1"},
		"api_app_id": "A1",
		"token": "x",
		"container": {"type": "message", "message_ts": "1700000000.000200", "channel_id": "C0BUILD", "is_ephemeral": false, "thread_ts": "1700000000.000100"},
		"trigger_id": "12321423423.333649436676.d8c1bb837935619ccad0f624c448ffb3",
		"team": {"id": "T1", "domain": "example"},
		"channel": {"id": "C0BUILD", "name": "build"},
		"message": {"type": "message", "user": "` + slackmock.BotUserID + `", "bot_id": "` + slackmock.BotID + `", "ts": "1700000000.000200", "thread_ts": "1700000000.000100", "text": "Open PR?"},
		"response_url": "https://hooks.slack.com/actions/T1/1/x",
		"actions": [{
			"action_id": "kojo:option:approve",
			"block_id": "kojo:approval:01JAPPROVAL",
			"text": {"type": "plain_text", "text": "Approve", "emoji": true},
			"value": "approve",
			"style": "primary",
			"type": "button",
			"action_ts": "1700000001.000000"
		}]
	}`
	rec := s.postInteraction(t, payload)
	require.Equal(t, http.StatusOK, rec.Code)

	got := s.handler.Actions()
	require.Len(t, got, 1)
	assert.Equal(t, chat.Action{
		ApprovalID: "01JAPPROVAL",
		Value:      "approve",
		UserID:     ana.ID,
		UserName:   "Ana Ruiz",
		UserEmail:  "ana@example.com",
		Message: chat.MessageRef{
			Thread:    chat.Thread{Surface: "slack", Channel: "C0BUILD", ThreadID: "1700000000.000100"},
			MessageID: "1700000000.000200",
		},
	}, got[0])

	// The same click delivered twice counts once.
	rec = s.postInteraction(t, payload)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, s.handler.Actions(), 1)
}

func TestForeignInteractionsAreIgnored(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	tests := map[string]string{
		"a button of another app's block": `{"type":"block_actions","user":{"id":"U1"},"trigger_id":"t1",
			"container":{"type":"message","message_ts":"1.2","channel_id":"C1"},
			"actions":[{"action_id":"other","block_id":"other-block","value":"x","type":"button"}]}`,
		"a view submission": `{"type":"view_submission","user":{"id":"U1"},"trigger_id":"t2","view":{"id":"V1"}}`,
	}
	for name, payload := range tests {
		rec := s.postInteraction(t, payload)
		assert.Equal(t, http.StatusOK, rec.Code, name)
	}
	assert.Empty(t, s.handler.Actions())

	rec := s.post(t, InteractivePath, "application/x-www-form-urlencoded", "payload=not-json")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = s.post(t, InteractivePath, "application/x-www-form-urlencoded", "nothing=here")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestRefusedClickIsAnError(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	s.handler.fail(errors.New("queue is down"))

	rec := s.postInteraction(t, `{"type":"block_actions","user":{"id":"`+ana.ID+`"},"trigger_id":"t9",
		"container":{"type":"message","message_ts":"1.2","channel_id":"C1"},
		"actions":[{"action_id":"kojo:option:deny","block_id":"kojo:approval:A1","value":"deny","type":"button"}]}`)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestEventsEdgeCases(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)

	rec := s.postEvent(t, `not json`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = s.postEvent(t, `{"type":"app_rate_limited","team_id":"T1","minute_rate_limited":1518467820,"api_app_id":"A1"}`)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = s.postEvent(t, strings.Repeat("x", maxBody+1))
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.Empty(t, s.handler.Messages())
}

// handlerFunc is a chat.Handler made of a message callback.
type handlerFunc func(chat.Incoming) error

func (f handlerFunc) OnMessage(_ context.Context, m chat.Incoming) error { return f(m) }
func (f handlerFunc) OnAction(context.Context, chat.Action) error        { return nil }
