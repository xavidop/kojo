package teams

import (
	"context"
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
)

func TestPostRepliesInTheThread(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	require.Equal(t, http.StatusOK, b.deliver(channelMessage("1700000000002", "1700000000001", "<at>kojo</at> fix the build", botMention())).Code)
	messages, _ := b.rec.got()
	require.Len(t, messages, 1)
	thread := messages[0].Thread

	ref, err := b.Post(t.Context(), thread, chat.Outgoing{Text: "## Done\nThe build is **green**.\nSee [the run](https://ci.example.com/1)."})

	require.NoError(t, err)
	posts := w.sentCalls(http.MethodPost)
	require.Len(t, posts, 1)
	assert.Equal(t, channelID+";messageid=1700000000001", posts[0].Conversation, "the reply goes to the conversation the mention came from, which is the thread")
	assert.Equal(t, map[string]any{
		"type":       "message",
		"textFormat": "extendedmarkdown",
		"text":       "## Done\n\nThe build is **green**.  \nSee [the run](https://ci.example.com/1).",
	}, posts[0].Activity)
	assert.Equal(t, chat.MessageRef{Thread: thread, MessageID: "1800000000001"}, ref)

	// Update replaces that message where it is.
	require.NoError(t, b.Update(t.Context(), ref, chat.Outgoing{Text: "The build is green again."}))
	puts := w.sentCalls(http.MethodPut)
	require.Len(t, puts, 1)
	assert.Equal(t, channelID+";messageid=1700000000001", puts[0].Conversation)
	assert.Equal(t, ref.MessageID, puts[0].ActivityID)
	assert.Equal(t, "The build is green again.", puts[0].Activity["text"])
	assert.Equal(t, ref.MessageID, puts[0].Activity["id"])
}

func TestPostInAPersonalChat(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)

	// The engine fills ThreadID with the message a request came in, which
	// means nothing in a chat without threads.
	thread := b.thread(personal)
	thread.ThreadID = "1700000000009"
	_, err := b.Post(t.Context(), thread, chat.Outgoing{Text: "hello"})

	require.NoError(t, err)
	posts := w.sentCalls(http.MethodPost)
	require.Len(t, posts, 1)
	assert.Equal(t, personal, posts[0].Conversation)
}

func TestPostToAChannelByItsID(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)

	// What a schedule's notify gives: teams:<conversation ID>, no service
	// URL. The configured one is used.
	ref, err := b.Post(t.Context(), chat.Thread{Surface: "teams", Channel: channelID}, chat.Outgoing{Text: "The nightly audit found nothing."})
	require.NoError(t, err)

	posts := w.sentCalls(http.MethodPost)
	require.Len(t, posts, 1)
	assert.Equal(t, channelID, posts[0].Conversation, "a message to the channel itself starts a new post")
	assert.Equal(t, chat.MessageRef{Thread: chat.Thread{Surface: "teams", Channel: channelID}, MessageID: "1800000000001"}, ref)

	// A caller that names the post as the thread replies under it.
	_, err = b.Post(t.Context(), chat.Thread{Surface: "teams", Channel: channelID, ThreadID: ref.MessageID}, chat.Outgoing{Text: "Details follow."})
	require.NoError(t, err)
	posts = w.sentCalls(http.MethodPost)
	require.Len(t, posts, 2)
	assert.Equal(t, channelID+";messageid=1800000000001", posts[1].Conversation)

	require.NoError(t, b.Update(t.Context(), ref, chat.Outgoing{Text: "The nightly audit found one thing."}))
	puts := w.sentCalls(http.MethodPut)
	require.Len(t, puts, 1)
	assert.Equal(t, channelID, puts[0].Conversation)
}

func TestLongMessagesContinue(t *testing.T) {
	t.Parallel()
	long := strings.TrimSpace(strings.Repeat(strings.Repeat("word ", 400)+"\n\n", 15)) // about 30,000 characters

	t.Run("in the same thread", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)
		thread := b.thread(channelID + ";messageid=1700000000001")

		ref, err := b.Post(t.Context(), thread, chat.Outgoing{Text: long})

		require.NoError(t, err)
		posts := w.sentCalls(http.MethodPost)
		require.Len(t, posts, 3)
		var words int
		for _, p := range posts {
			assert.Equal(t, channelID+";messageid=1700000000001", p.Conversation)
			text := p.Activity["text"].(string)
			assert.LessOrEqual(t, units(text), maxMessageText)
			words += len(strings.Fields(text))
		}
		assert.Equal(t, 6000, words, "nothing is lost")
		assert.Equal(t, "1800000000001", ref.MessageID, "the reference is the first message")
	})

	t.Run("under a new post in a channel", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)

		_, err := b.Post(t.Context(), chat.Thread{Surface: "teams", Channel: channelID}, chat.Outgoing{Text: long})

		require.NoError(t, err)
		posts := w.sentCalls(http.MethodPost)
		require.Len(t, posts, 3)
		assert.Equal(t, channelID, posts[0].Conversation)
		assert.Equal(t, channelID+";messageid=1800000000001", posts[1].Conversation, "the rest goes under the first message")
		assert.Equal(t, channelID+";messageid=1800000000001", posts[2].Conversation)
	})

	t.Run("after each other in a personal chat", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)

		_, err := b.Post(t.Context(), b.thread(personal), chat.Outgoing{Text: long})

		require.NoError(t, err)
		for _, p := range w.sentCalls(http.MethodPost) {
			assert.Equal(t, personal, p.Conversation)
		}
	})

	t.Run("an update keeps the first part in the message", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)
		ref := chat.MessageRef{Thread: chat.Thread{Surface: "teams", Channel: channelID}, MessageID: "1700000000042"}

		require.NoError(t, b.Update(t.Context(), ref, chat.Outgoing{Text: long}))

		require.Len(t, w.sentCalls(http.MethodPut), 1)
		posts := w.sentCalls(http.MethodPost)
		require.Len(t, posts, 2)
		assert.Equal(t, channelID+";messageid=1700000000042", posts[0].Conversation)
	})
}

func TestClassicMarkdown(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w, func(c *config.Teams) { c.TextFormat = "markdown" })

	_, err := b.Post(t.Context(), b.thread(personal), chat.Outgoing{Text: "| a | b |\n|---|---|\n| 1 | 2 |"})

	require.NoError(t, err)
	posts := w.sentCalls(http.MethodPost)
	require.Len(t, posts, 1)
	assert.Equal(t, "markdown", posts[0].Activity["textFormat"])
	assert.Equal(t, "```\n| a | b |\n|---|---|\n| 1 | 2 |\n```", posts[0].Activity["text"])
}

func TestWhatCannotBeSent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	ctx := t.Context()

	_, err := b.Post(ctx, b.thread(personal), chat.Outgoing{Text: " \n"})
	assert.ErrorContains(t, err, "empty")
	_, err = b.Post(ctx, chat.Thread{Surface: "teams"}, chat.Outgoing{Text: "hello"})
	assert.ErrorContains(t, err, "no conversation")
	assert.ErrorContains(t, b.Update(ctx, chat.MessageRef{Thread: b.thread(personal)}, chat.Outgoing{Text: "x"}), "incomplete")
	assert.ErrorContains(t, b.Update(ctx, chat.MessageRef{Thread: b.thread(personal), MessageID: "1"}, chat.Outgoing{}), "empty")
	assert.ErrorContains(t, b.ResolveApproval(ctx, chat.MessageRef{Thread: b.thread(personal)}, chat.Approval{ID: "ap_1"}, "Approved"), "incomplete")
	_, err = b.AskApproval(ctx, b.thread(personal), chat.Approval{Title: "no ID"})
	assert.ErrorContains(t, err, "no ID")

	tokens, _ := w.counts()
	assert.Zero(t, tokens, "nothing was sent, so no token was needed")
	assert.Empty(t, w.sentCalls())
}

// TestTokenStaysAmongTrustedHosts covers the reason the service URL is
// checked: a thread reference is data that passes through the store and
// through schedules, and whoever could write one must not be able to have
// the bot's token sent to a host of their choice.
func TestTokenStaysAmongTrustedHosts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	var mu sync.Mutex
	var leaked []string
	evil := newEvilServer(t, func(authorization string) {
		mu.Lock()
		defer mu.Unlock()
		leaked = append(leaked, authorization)
	})
	ctx := t.Context()

	for _, channel := range []string{
		channelID + "|" + evil,
		channelID + "|https://smba.trafficmanager.net.evil.example/teams/",
		channelID + "|" + w.connector.URL + "@evil.example/",
		channelID + "|not a url",
	} {
		thread := chat.Thread{Surface: "teams", Channel: channel}
		_, err := b.Post(ctx, thread, chat.Outgoing{Text: "hello"})
		assert.Error(t, err, channel)
		_, err = b.AskApproval(ctx, thread, chat.Approval{ID: "ap_1", Title: "Merge?"})
		assert.Error(t, err, channel)
		assert.Error(t, b.Update(ctx, chat.MessageRef{Thread: thread, MessageID: "1"}, chat.Outgoing{Text: "x"}), channel)
		assert.Error(t, b.ResolveApproval(ctx, chat.MessageRef{Thread: thread, MessageID: "1"}, chat.Approval{ID: "ap_1"}, "Approved"), channel)
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, leaked)
	tokens, _ := w.counts()
	assert.Zero(t, tokens)
	assert.Empty(t, w.sentCalls())
}

func TestTokenIsCachedAndRefreshed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	now := time.Now()
	b.now = func() time.Time { return now }
	ctx := t.Context()
	post := func() string {
		t.Helper()
		_, err := b.Post(ctx, b.thread(personal), chat.Outgoing{Text: "hello"})
		require.NoError(t, err)
		calls := w.sentCalls(http.MethodPost)
		return calls[len(calls)-1].Token
	}

	assert.Equal(t, "access-token-1", post())
	assert.Equal(t, "access-token-1", post())
	now = now.Add(54 * time.Minute)
	assert.Equal(t, "access-token-1", post(), "still more than five minutes from expiry")
	tokens, _ := w.counts()
	assert.Equal(t, 1, tokens)

	now = now.Add(2 * time.Minute) // 56 of 60 minutes
	assert.Equal(t, "access-token-2", post(), "a token about to expire is replaced before it is used")
	assert.Equal(t, "access-token-2", post())
	tokens, _ = w.counts()
	assert.Equal(t, 2, tokens)

	w.mu.Lock()
	form := w.tokenForms[0]
	w.mu.Unlock()
	assert.Equal(t, "client_credentials", form.Get("grant_type"))
	assert.Equal(t, testAppID, form.Get("client_id"))
	assert.Equal(t, testPassword, form.Get("client_secret"))
	assert.Equal(t, "https://api.botframework.com/.default", form.Get("scope"))
	assert.Equal(t, testTenant, form.Get("tenant"), "a single-tenant bot asks its own tenant")
}

func TestConcurrentCallsShareOneToken(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_, err := b.Post(context.Background(), b.thread(personal), chat.Outgoing{Text: "hello"})
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	tokens, _ := w.counts()
	assert.Equal(t, 1, tokens)
	assert.Len(t, w.sentCalls(http.MethodPost), 20)
}

func TestARefusedTokenIsReplacedOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	ctx := t.Context()
	_, err := b.Post(ctx, b.thread(personal), chat.Outgoing{Text: "one"})
	require.NoError(t, err)

	// The Bot Connector stops accepting the token before it expires.
	w.set(func(w *world) { delete(w.validTokens, "access-token-1") })
	_, err = b.Post(ctx, b.thread(personal), chat.Outgoing{Text: "two"})
	require.NoError(t, err)
	tokens, _ := w.counts()
	assert.Equal(t, 2, tokens)
	posts := w.sentCalls(http.MethodPost)
	assert.Equal(t, "access-token-2", posts[len(posts)-1].Token)

	// A bot the service refuses whatever the token does not loop.
	w.set(func(w *world) { w.rejectTokens = true })
	_, err = b.Post(ctx, b.thread(personal), chat.Outgoing{Text: "three"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401 Unauthorized: Unauthorized: Authorization has been denied")
	tokens, _ = w.counts()
	assert.Equal(t, 3, tokens, "one more token after the first refusal, and no more")
}

func TestThrottledCallsAreRetried(t *testing.T) {
	t.Parallel()

	t.Run("until they work", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)
		w.fail(
			failure{status: http.StatusTooManyRequests, retryAfter: "1", body: `{"error":{"code":"TooManyRequests","message":"slow down"}}`},
			failure{status: http.StatusBadGateway},
		)

		start := time.Now()
		_, err := b.Post(t.Context(), b.thread(personal), chat.Outgoing{Text: "hello"})

		require.NoError(t, err)
		assert.Len(t, w.sentCalls(http.MethodPost), 1)
		assert.Less(t, time.Since(start), time.Second, "Retry-After is capped by the adapter's longest pause")
	})

	t.Run("three times in all", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)
		throttled := failure{status: http.StatusTooManyRequests, body: `{"error":{"code":"TooManyRequests","message":"slow down"}}`}
		w.fail(throttled, throttled, throttled, throttled)

		_, err := b.Post(t.Context(), b.thread(personal), chat.Outgoing{Text: "hello"})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "429 Too Many Requests: TooManyRequests: slow down")
		w.mu.Lock()
		defer w.mu.Unlock()
		assert.Len(t, w.failures, 1, "the fourth answer was never asked for")
	})

	t.Run("other errors are not", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)
		w.fail(failure{status: http.StatusForbidden, body: `{"error":{"code":"BotNotInConversationRoster","message":"The bot is not part of the conversation roster."}}`})

		_, err := b.Post(t.Context(), chat.Thread{Surface: "teams", Channel: channelID}, chat.Outgoing{Text: "hello"})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "teams: post message (part 1 of 1): 403 Forbidden: BotNotInConversationRoster: The bot is not part of the conversation roster.")
		assert.Empty(t, w.sentCalls(http.MethodPost))
	})

	t.Run("a cancelled context stops the waiting", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)
		b.retryDelay, b.maxPause = time.Hour, time.Hour
		w.fail(failure{status: http.StatusTooManyRequests})
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		_, err := b.Post(ctx, b.thread(personal), chat.Outgoing{Text: "hello"})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "429")
	})
}

func TestAnAnswerWithoutAnID(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	w.fail(failure{status: http.StatusOK, body: `{}`})

	_, err := b.Post(t.Context(), b.thread(personal), chat.Outgoing{Text: "hello"})

	assert.ErrorContains(t, err, "no activity ID")
}

func TestCheck(t *testing.T) {
	t.Parallel()

	t.Run("credentials that work", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)

		require.NoError(t, b.Check(t.Context()))
		require.NoError(t, b.Check(t.Context()))

		tokens, keys := w.counts()
		assert.Equal(t, 2, tokens, "every check asks for a token, so a changed password is noticed")
		assert.Equal(t, 2, keys)
	})

	t.Run("a wrong password", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w, func(c *config.Teams) { c.AppPassword = "wrong-password-value" })

		err := b.Check(t.Context())

		require.Error(t, err)
		assert.Equal(t, "teams: get an access token for app "+testAppID+": invalid_client: AADSTS7000215: Invalid client secret provided.", err.Error())
		assert.NotContains(t, err.Error(), "wrong-password-value")
	})

	t.Run("an app the tenant does not know", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.set(func(w *world) { w.tokenError = "unauthorized_client" })
		b := newBot(t, w)

		assert.ErrorContains(t, b.Check(t.Context()), "unauthorized_client")
	})

	t.Run("keys that cannot be fetched", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.set(func(w *world) { w.keysDown = true })
		b := newBot(t, w)

		err := b.Check(t.Context())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "incoming requests cannot be verified")
		assert.Contains(t, err.Error(), "OpenID metadata")
	})

	t.Run("a login service that is down", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w)
		w.login.Close()

		err := b.Check(t.Context())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "teams: get an access token")
		assert.NotContains(t, err.Error(), testPassword)
	})
}

func TestRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx, b.rec) }()

	// Run fetches the signing keys before the first request needs them.
	require.Eventually(t, func() bool {
		_, keys := w.counts()
		return keys == 1
	}, 5*time.Second, 5*time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Run returned before its context ended: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return when its context ended")
	}

	require.Equal(t, http.StatusOK, b.deliver(personalMessage("1", "hello")).Code)
	_, keys := w.counts()
	assert.Equal(t, 1, keys, "the request used the keys Run had fetched")
}

// TestSecretsAreNeverLogged runs a full exchange with debug logging on and
// looks for the password, the access tokens and the incoming bearer token in
// everything that was logged and returned.
func TestSecretsAreNeverLogged(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addMember(anaID, "Ana Ruiz", "ana@example.com", "")
	b := newBot(t, w)
	ctx := t.Context()

	act := channelMessage("2", "1", "<at>kojo</at> hello", botMention())
	bearer := b.signed(w.connector.URL+"/", tokenOptions{})
	require.Equal(t, http.StatusOK, b.deliver(act, tokenOptions{raw: bearer}).Code)
	require.Equal(t, http.StatusOK, b.deliver(act, tokenOptions{raw: bearer}).Code) // a duplicate
	require.Equal(t, http.StatusUnauthorized, b.deliver(personalMessage("3", "x"), tokenOptions{raw: bearer + "tampered"}).Code)
	messages, _ := b.rec.got()
	require.Len(t, messages, 1)
	ref, err := b.Post(ctx, messages[0].Thread, chat.Outgoing{Text: "hello"})
	require.NoError(t, err)
	require.NoError(t, b.Update(ctx, ref, chat.Outgoing{Text: "hello again"}))
	require.NoError(t, b.Check(ctx))

	var errs []string
	w.set(func(w *world) { w.rejectTokens = true })
	_, err = b.Post(ctx, messages[0].Thread, chat.Outgoing{Text: "refused"})
	require.Error(t, err)
	errs = append(errs, err.Error())
	w.set(func(w *world) { w.tokenError = "invalid_client" })
	errs = append(errs, b.Check(ctx).Error())
	w.set(func(w *world) { w.tokenError, w.rejectTokens = "", false })
	w.connector.Close()
	_, err = b.Post(ctx, messages[0].Thread, chat.Outgoing{Text: "nobody home"})
	require.Error(t, err)
	errs = append(errs, err.Error())

	logged := b.logs.String() + strings.Join(errs, "\n")
	require.NotEmpty(t, b.logs.String())
	assert.NotContains(t, logged, testPassword)
	assert.NotContains(t, logged, "access-token-")
	assert.NotContains(t, logged, bearer)
	assert.NotContains(t, logged, strings.Split(bearer, ".")[2], "not even the signature of the incoming token")
	assert.NotContains(t, logged, "Bearer")
}

// countingTransport counts the requests that pass through it.
type countingTransport struct {
	mu   sync.Mutex
	urls []string
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.urls = append(c.urls, r.URL.Path)
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func TestHTTPClientOption(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	transport := &countingTransport{}
	a, err := New(w.config(), WithHTTPClient(&http.Client{Transport: transport}), WithLogger(nil), WithHTTPClient(nil))
	require.NoError(t, err)

	require.NoError(t, a.Check(t.Context()))
	_, err = a.Post(t.Context(), chat.Thread{Surface: "teams", Channel: personal}, chat.Outgoing{Text: "hello"})
	require.NoError(t, err)

	transport.mu.Lock()
	defer transport.mu.Unlock()
	assert.Equal(t, []string{
		"/" + testTenant + "/oauth2/v2.0/token",
		"/v1/.well-known/openidconfiguration",
		"/v1/.well-known/keys",
		"/v3/conversations/" + personal + "/activities",
	}, transport.urls, "the token, the keys and the Bot Connector all go through the given client")
}

// TestRedirectsAreNotFollowed: a login service or a Bot Connector that
// answers with a redirect does not get the password or the token passed on.
func TestRedirectsAreNotFollowed(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var reached int
	elsewhere := newEvilServer(t, func(string) {
		mu.Lock()
		defer mu.Unlock()
		reached++
	})
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)

	w := newWorld(t)
	loginMoved := newBot(t, w, func(c *config.Teams) { c.LoginURL = redirect.URL })
	err := loginMoved.Check(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "307")

	connectorMoved := newBot(t, w, func(c *config.Teams) { c.ServiceURL = redirect.URL })
	_, err = connectorMoved.Post(t.Context(), chat.Thread{Surface: "teams", Channel: personal}, chat.Outgoing{Text: "hello"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "307")

	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, reached, "nothing followed the redirect")
}
