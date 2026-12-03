package discord

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeAPI serves a scripted sequence of answers and records the requests.
type fakeAPI struct {
	mu       sync.Mutex
	requests []*http.Request
	answers  []func(http.ResponseWriter)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	var answer func(http.ResponseWriter)
	if len(f.answers) > 0 {
		answer, f.answers = f.answers[0], f.answers[1:]
	}
	f.mu.Unlock()
	if answer == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1"}`))
		return
	}
	answer(w)
}

func (f *fakeAPI) seen() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.requests...)
}

func status(code int, body string, header ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

func newFakeAPI(t *testing.T, answers ...func(http.ResponseWriter)) (*fakeAPI, *restClient) {
	t.Helper()
	api := &fakeAPI{answers: answers}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	c := newRESTClient(srv.URL, "the-bot-token", srv.Client(), slog.New(slog.DiscardHandler))
	// No real waiting: record what was asked for.
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return api, c
}

func TestRESTSendsTheBotTokenAndUserAgent(t *testing.T) {
	t.Parallel()
	api, c := newFakeAPI(t)

	_, err := c.createMessage(t.Context(), "5", messageBody{})
	require.NoError(t, err)
	r := api.seen()[0]
	assert.Equal(t, "Bot the-bot-token", r.Header.Get("Authorization"))
	assert.Equal(t, "DiscordBot (https://github.com/xavidop/kojo, dev)", r.Header.Get("User-Agent"))
	assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
	assert.Equal(t, "/channels/5/messages", r.URL.Path)
}

func TestRESTInteractionCallsCarryNoBotToken(t *testing.T) {
	t.Parallel()
	api, c := newFakeAPI(t, status(http.StatusNoContent, ""), status(http.StatusOK, `{"id":"9"}`))

	require.NoError(t, c.interactionCallback(t.Context(), "7", "tok", map[string]int{"type": 6}))
	require.NoError(t, c.followup(t.Context(), "8", "tok", messageBody{}))
	for _, r := range api.seen() {
		assert.Empty(t, r.Header.Get("Authorization"), r.URL.Path)
	}
	assert.Equal(t, "/interactions/7/tok/callback", api.seen()[0].URL.Path)
	assert.Equal(t, "/webhooks/8/tok", api.seen()[1].URL.Path)
}

func TestRESTRepeatsAServerErrorOnlyWhenThatIsSafe(t *testing.T) {
	t.Parallel()
	api, c := newFakeAPI(t, status(http.StatusBadGateway, "bad gateway"), status(http.StatusServiceUnavailable, ""))
	g, err := c.guild(t.Context(), "1")
	require.NoError(t, err, "a GET is tried again")
	assert.Equal(t, "1", g.ID)
	assert.Len(t, api.seen(), 3)

	// Discord may have created the message before it failed.
	api, c = newFakeAPI(t, status(http.StatusBadGateway, "bad gateway"))
	_, err = c.createMessage(t.Context(), "5", messageBody{})
	require.ErrorContains(t, err, "POST /channels/:id/messages: HTTP 502")
	assert.Len(t, api.seen(), 1)

	// And a GET is not tried for ever.
	api, c = newFakeAPI(t, status(500, ""), status(500, ""), status(500, ""), status(500, ""), status(500, ""))
	_, err = c.guild(t.Context(), "1")
	require.ErrorContains(t, err, "HTTP 500")
	assert.Len(t, api.seen(), restAttempts)
}

func TestRESTErrorCarriesDiscordsCode(t *testing.T) {
	t.Parallel()
	_, c := newFakeAPI(t, status(http.StatusForbidden, `{"code": 50013, "message": "Missing Permissions"}`))

	_, err := c.createMessage(t.Context(), "5", messageBody{})
	require.EqualError(t, err, "POST /channels/:id/messages: HTTP 403 Missing Permissions (code 50013)")
	assert.True(t, isStatus(err, http.StatusForbidden))
	assert.True(t, isCode(err, 50013))
	assert.False(t, isCode(err, codeUnknownMember))
	assert.False(t, isStatus(context.Canceled, 403))
}

func TestRetryAfter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		header     http.Header
		body       string
		wantWait   time.Duration
		wantGlobal bool
	}{
		{"the body's retry_after, with decimals", nil, `{"retry_after": 1.5, "global": false}`, 1500 * time.Millisecond, false},
		{"a global limit", nil, `{"retry_after": 0.25, "global": true}`, 250 * time.Millisecond, true},
		{"the header when the body has none", http.Header{"Retry-After": {"3"}}, `<html>banned</html>`, 3 * time.Second, false},
		{"the global header", http.Header{"Retry-After": {"2"}, "X-Ratelimit-Global": {"true"}}, ``, 2 * time.Second, true},
		{"nothing to go by", nil, ``, time.Second, false},
	}
	for _, tt := range tests {
		wait, global := retryAfter(tt.header, []byte(tt.body))
		assert.Equal(t, tt.wantWait, wait, tt.name)
		assert.Equal(t, tt.wantGlobal, global, tt.name)
	}
}

func TestRESTWaitsOutARateLimit(t *testing.T) {
	t.Parallel()
	api, c := newFakeAPI(t,
		status(http.StatusTooManyRequests, `{"message": "You are being rate limited.", "retry_after": 0.4, "global": false}`),
	)
	var slept []time.Duration
	now := time.Now()
	c.now = func() time.Time { return now }
	c.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	}

	_, err := c.createMessage(t.Context(), "5", messageBody{})
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{400 * time.Millisecond}, slept)
	assert.Len(t, api.seen(), 2)
}

func TestRESTDoesNotWaitLongerThanItsLimit(t *testing.T) {
	t.Parallel()
	api, c := newFakeAPI(t,
		status(http.StatusTooManyRequests, `{"message": "The resource is being rate limited.", "retry_after": 1336.57, "global": false}`),
	)
	var slept atomic.Int32
	c.sleep = func(context.Context, time.Duration) error { slept.Add(1); return nil }

	_, err := c.createMessage(t.Context(), "5", messageBody{})
	require.ErrorContains(t, err, "HTTP 429 the rate limit resets too late to wait for")
	assert.Zero(t, slept.Load())
	assert.Len(t, api.seen(), 1, "the call is not repeated into a closed bucket")

	// Another channel is another bucket.
	_, err = c.createMessage(t.Context(), "6", messageBody{})
	require.NoError(t, err)
	// So is editing in the same channel.
	require.NoError(t, c.editMessage(t.Context(), "5", "1", messageBody{}))
}

func TestRESTGlobalLimitSparesInteractionCalls(t *testing.T) {
	t.Parallel()
	api, c := newFakeAPI(t,
		status(http.StatusTooManyRequests, `{"retry_after": 3600, "global": true}`, "X-RateLimit-Global", "true"),
	)

	_, err := c.createMessage(t.Context(), "5", messageBody{})
	require.Error(t, err)
	_, err = c.currentUser(t.Context())
	require.ErrorContains(t, err, "resets too late", "the global limit holds every bot call")

	// A click must still be answered within three seconds, and Discord
	// does not count interaction calls against the global limit.
	require.NoError(t, c.interactionCallback(t.Context(), "7", "tok", map[string]int{"type": 6}))
	assert.Len(t, api.seen(), 2)
}

func TestRESTStopsWaitingWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	_, c := newFakeAPI(t, status(http.StatusTooManyRequests, `{"retry_after": 5}`))
	c.sleep = sleepCtx

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.createMessage(ctx, "5", messageBody{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestRESTErrorsDoNotCarryTheInteractionToken(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	c := newRESTClient(srv.URL, "the-bot-token", srv.Client(), slog.New(slog.DiscardHandler))
	srv.Close() // every call now fails to connect

	err := c.interactionCallback(t.Context(), "7", "secret-interaction-token", map[string]int{"type": 6})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "POST /interactions/:id/:token/callback")
	assert.NotContains(t, err.Error(), "secret-interaction-token")
	assert.NotContains(t, err.Error(), "the-bot-token")
}

func TestRESTForgetsBucketsThatHaveReset(t *testing.T) {
	t.Parallel()
	_, c := newFakeAPI(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	for i := range bucketLimit {
		c.block("bucket "+time.Duration(i).String(), time.Second, false)
	}
	require.Len(t, c.buckets, bucketLimit)

	now = now.Add(2 * time.Second)
	c.block("one more", time.Second, false)
	assert.Len(t, c.buckets, 1)
}

func TestAPIErrorText(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "GET /guilds/:id: HTTP 500", (&APIError{Method: "GET", Route: "/guilds/:id", Status: 500}).Error())
	assert.Equal(t, "POST /x: HTTP 429 slow down, retry after 1.5s",
		(&APIError{Method: "POST", Route: "/x", Status: 429, Message: "slow down", RetryAfter: 1500 * time.Millisecond}).Error())
}
