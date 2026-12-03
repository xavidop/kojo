package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/version"
)

const (
	// maxResponse bounds a response body. A server with many roles is the
	// largest thing the adapter reads.
	maxResponse = 4 << 20
	// restAttempts is how often one call is tried when Discord answers 429
	// or, for calls that are safe to repeat, 5xx.
	restAttempts = 4
	// restMaxWait is the longest a call waits for a rate limit to reset.
	// A longer wait fails the call instead of holding it.
	restMaxWait = 30 * time.Second
	// bucketLimit is how many rate limit buckets are remembered before the
	// expired ones are dropped.
	bucketLimit = 1024

	// Discord JSON error codes the adapter tells apart
	// (https://discord.com/developers/docs/topics/opcodes-and-status-codes#json).
	codeUnknownMember     = 10007
	codeReplyNeedsHistory = 160002
)

// userAgent follows the form Discord requires: DiscordBot ($url, $version).
func userAgent() string {
	return "DiscordBot (https://github.com/xavidop/kojo, " + version.Version + ")"
}

// APIError is an error response of the Discord HTTP API.
type APIError struct {
	// Method and Route name the call, with placeholders instead of IDs and
	// tokens: "POST /channels/:id/messages".
	Method, Route string
	Status        int
	// Code and Message are Discord's JSON error, when the body carried one.
	Code    int
	Message string
	// RetryAfter is how long Discord asked to wait, on a 429.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: HTTP %d", e.Method, e.Route, e.Status)
	if e.Message != "" {
		b.WriteString(" " + e.Message)
	}
	if e.Code != 0 {
		fmt.Fprintf(&b, " (code %d)", e.Code)
	}
	if e.Status == http.StatusTooManyRequests && e.RetryAfter > 0 {
		fmt.Fprintf(&b, ", retry after %s", e.RetryAfter.Round(time.Millisecond))
	}
	return b.String()
}

// isStatus reports whether err is a Discord API error with that HTTP status.
func isStatus(err error, status int) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && e.Status == status
}

// isCode reports whether err is a Discord API error with that JSON code.
func isCode(err error, code int) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && e.Code == code
}

// restClient calls the Discord HTTP API and keeps to its rate limits: it
// holds a call back while the call's bucket or the global limit is
// exhausted, and repeats a call Discord answered with 429 after the time
// Discord names.
type restClient struct {
	base  string // https://discord.com/api/v10
	token string
	http  *http.Client
	log   *slog.Logger
	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	attempts int
	maxWait  time.Duration

	mu          sync.Mutex
	globalUntil time.Time
	buckets     map[string]time.Time // bucket → not before
}

func newRESTClient(base, token string, client *http.Client, log *slog.Logger) *restClient {
	return &restClient{
		base:     base,
		token:    token,
		http:     client,
		log:      log,
		now:      time.Now,
		sleep:    sleepCtx,
		attempts: restAttempts,
		maxWait:  restMaxWait,
		buckets:  map[string]time.Time{},
	}
}

// call is one request.
type call struct {
	method string
	// route is the path with placeholders. It names the call in errors and
	// logs, so that no interaction token ends up there.
	route string
	// major is the ID Discord keeps separate limits for: the channel or
	// the server of the path.
	major string
	path  string
	body  any
	// interaction marks the interaction endpoints: the token in their path
	// authorises them, and the global rate limit does not apply.
	interaction bool
}

// do sends a call and decodes the answer into out (which may be nil).
func (c *restClient) do(ctx context.Context, r call, out any) error {
	var payload []byte
	if r.body != nil {
		var err error
		if payload, err = json.Marshal(r.body); err != nil {
			return fmt.Errorf("%s %s: encode the body: %w", r.method, r.route, err)
		}
	}
	bucket := r.method + " " + r.route + " " + r.major

	for attempt := 1; ; attempt++ {
		if err := c.await(ctx, r, bucket); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, r.method, c.base+r.path, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("%s %s: %w", r.method, r.route, bareError(err))
		}
		req.Header.Set("User-Agent", userAgent())
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if !r.interaction {
			req.Header.Set("Authorization", "Bot "+c.token)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("%s %s: %w", r.method, r.route, bareError(err))
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
		_ = resp.Body.Close()
		c.observe(bucket, resp.Header)

		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			wait, global := retryAfter(resp.Header, body)
			c.block(bucket, wait, global && !r.interaction)
			if attempt >= c.attempts {
				return apiError(r, resp.StatusCode, body, wait)
			}
			c.log.Debug("discord: rate limited", "call", r.method+" "+r.route, "retry_after", wait, "global", global)
			continue
		case resp.StatusCode >= 500 && r.method != http.MethodPost && attempt < c.attempts:
			// A POST is not repeated: Discord may have created the message.
			if err := c.sleep(ctx, time.Duration(attempt)*500*time.Millisecond); err != nil {
				return fmt.Errorf("%s %s: %w", r.method, r.route, err)
			}
			continue
		case resp.StatusCode >= 400:
			return apiError(r, resp.StatusCode, body, 0)
		}

		if readErr != nil {
			return fmt.Errorf("%s %s: read the response: %w", r.method, r.route, readErr)
		}
		if out == nil || resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
			return nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("%s %s: decode the response: %w", r.method, r.route, err)
		}
		return nil
	}
}

// await holds a call back until its bucket and the global limit allow it.
func (c *restClient) await(ctx context.Context, r call, bucket string) error {
	for {
		c.mu.Lock()
		until := c.buckets[bucket]
		if !r.interaction && c.globalUntil.After(until) {
			until = c.globalUntil
		}
		c.mu.Unlock()

		wait := until.Sub(c.now())
		if wait <= 0 {
			return nil
		}
		if wait > c.maxWait {
			return &APIError{Method: r.method, Route: r.route, Status: http.StatusTooManyRequests,
				Message: "the rate limit resets too late to wait for", RetryAfter: wait}
		}
		if err := c.sleep(ctx, wait); err != nil {
			return fmt.Errorf("%s %s: %w", r.method, r.route, err)
		}
	}
}

// observe reads the rate limit headers of a response: a bucket with nothing
// remaining is closed until it resets, so that the next call waits instead
// of earning a 429.
func (c *restClient) observe(bucket string, h http.Header) {
	if h.Get("X-RateLimit-Remaining") != "0" {
		return
	}
	after, err := strconv.ParseFloat(h.Get("X-RateLimit-Reset-After"), 64)
	if err != nil || after <= 0 {
		return
	}
	c.block(bucket, seconds(after), false)
}

// block closes a bucket, or everything when the limit is the global one.
func (c *restClient) block(bucket string, wait time.Duration, global bool) {
	if wait <= 0 {
		return
	}
	until := c.now().Add(wait)
	c.mu.Lock()
	defer c.mu.Unlock()
	if global {
		if until.After(c.globalUntil) {
			c.globalUntil = until
		}
		return
	}
	if len(c.buckets) >= bucketLimit {
		now := c.now()
		for k, t := range c.buckets {
			if !t.After(now) {
				delete(c.buckets, k)
			}
		}
	}
	if until.After(c.buckets[bucket]) {
		c.buckets[bucket] = until
	}
}

// retryAfter reads how long a 429 asks to wait: retry_after of the JSON body
// (seconds, with decimals), else the Retry-After header, else one second.
func retryAfter(h http.Header, body []byte) (wait time.Duration, global bool) {
	var rl struct {
		RetryAfter float64 `json:"retry_after"`
		Global     bool    `json:"global"`
	}
	_ = json.Unmarshal(body, &rl)
	global = rl.Global || strings.EqualFold(h.Get("X-RateLimit-Global"), "true")
	if rl.RetryAfter > 0 {
		return seconds(rl.RetryAfter), global
	}
	if s, err := strconv.ParseFloat(h.Get("Retry-After"), 64); err == nil && s > 0 {
		return seconds(s), global
	}
	return time.Second, global
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func apiError(r call, status int, body []byte, wait time.Duration) *APIError {
	e := &APIError{Method: r.method, Route: r.route, Status: status, RetryAfter: wait}
	var d struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &d) == nil {
		e.Code, e.Message = d.Code, d.Message
	}
	return e
}

// bareError strips the URL from an HTTP client error. The URL of an
// interaction call carries the interaction's token.
func bareError(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// The parts of Discord's objects the adapter reads.

type apiUser struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	GlobalName string `json:"global_name"`
	Bot        bool   `json:"bot"`
}

// member is a server member: the roles are role IDs.
type member struct {
	User  *apiUser `json:"user,omitempty"`
	Nick  string   `json:"nick"`
	Roles []string `json:"roles"`
}

type apiGuild struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Roles []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"roles"`
}

type apiApplication struct {
	ID string `json:"id"`
}

type apiChannel struct {
	ID string `json:"id"`
}

// gatewayInfo is the answer of GET /gateway/bot.
type gatewayInfo struct {
	URL               string `json:"url"`
	Shards            int    `json:"shards"`
	SessionStartLimit struct {
		Total      int   `json:"total"`
		Remaining  int   `json:"remaining"`
		ResetAfter int64 `json:"reset_after"` // milliseconds
	} `json:"session_start_limit"`
}

// apiMessage is a message, as a gateway event or as the answer to a post.
type apiMessage struct {
	ID        string    `json:"id"`
	ChannelID string    `json:"channel_id"`
	GuildID   string    `json:"guild_id"`
	Author    apiUser   `json:"author"`
	Member    *member   `json:"member"`
	Content   string    `json:"content"`
	Type      int       `json:"type"`
	WebhookID string    `json:"webhook_id"`
	Mentions  []apiUser `json:"mentions"`
	// MessageReference is the message a reply answers; ReferencedMessage
	// is that message, as the gateway sends it with a reply.
	MessageReference  *messageReference `json:"message_reference,omitempty"`
	ReferencedMessage *apiMessage       `json:"referenced_message,omitempty"`
}

// messageBody is what a message is created or edited with. Fields left nil
// are not sent, which on an edit leaves them as they are.
type messageBody struct {
	Content          *string           `json:"content,omitempty"`
	AllowedMentions  *allowedMentions  `json:"allowed_mentions,omitempty"`
	MessageReference *messageReference `json:"message_reference,omitempty"`
	// Components is a pointer so that an empty list is sent as [], which
	// removes the buttons of a message.
	Components *[]component `json:"components,omitempty"`
	Flags      int          `json:"flags,omitempty"`
}

type allowedMentions struct {
	// Parse lists the kinds of mention that notify. It is always sent, and
	// empty: nothing in a message kōjō writes pings anyone.
	Parse       []string `json:"parse"`
	RepliedUser bool     `json:"replied_user"`
}

type messageReference struct {
	MessageID       string `json:"message_id"`
	FailIfNotExists bool   `json:"fail_if_not_exists"`
}

// component is an action row (type 1) or a button (type 2).
type component struct {
	Type       int         `json:"type"`
	Style      int         `json:"style,omitempty"`
	Label      string      `json:"label,omitempty"`
	CustomID   string      `json:"custom_id,omitempty"`
	Components []component `json:"components,omitempty"`
}

func (c *restClient) currentUser(ctx context.Context) (apiUser, error) {
	var u apiUser
	err := c.do(ctx, call{method: http.MethodGet, route: "/users/@me", path: "/users/@me"}, &u)
	return u, err
}

func (c *restClient) currentApplication(ctx context.Context) (apiApplication, error) {
	var app apiApplication
	err := c.do(ctx, call{method: http.MethodGet, route: "/applications/@me", path: "/applications/@me"}, &app)
	return app, err
}

func (c *restClient) gatewayBot(ctx context.Context) (gatewayInfo, error) {
	var g gatewayInfo
	err := c.do(ctx, call{method: http.MethodGet, route: "/gateway/bot", path: "/gateway/bot"}, &g)
	return g, err
}

func (c *restClient) guild(ctx context.Context, guildID string) (apiGuild, error) {
	var g apiGuild
	err := c.do(ctx, call{method: http.MethodGet, route: "/guilds/:id", major: guildID,
		path: "/guilds/" + url.PathEscape(guildID)}, &g)
	return g, err
}

func (c *restClient) guildMember(ctx context.Context, guildID, userID string) (member, error) {
	var m member
	err := c.do(ctx, call{method: http.MethodGet, route: "/guilds/:id/members/:id", major: guildID,
		path: "/guilds/" + url.PathEscape(guildID) + "/members/" + url.PathEscape(userID)}, &m)
	return m, err
}

func (c *restClient) createDM(ctx context.Context, userID string) (apiChannel, error) {
	var ch apiChannel
	err := c.do(ctx, call{method: http.MethodPost, route: "/users/@me/channels", path: "/users/@me/channels",
		body: map[string]string{"recipient_id": userID}}, &ch)
	return ch, err
}

func (c *restClient) createMessage(ctx context.Context, channelID string, body messageBody) (apiMessage, error) {
	var m apiMessage
	err := c.do(ctx, call{method: http.MethodPost, route: "/channels/:id/messages", major: channelID,
		path: "/channels/" + url.PathEscape(channelID) + "/messages", body: body}, &m)
	return m, err
}

func (c *restClient) editMessage(ctx context.Context, channelID, messageID string, body messageBody) error {
	return c.do(ctx, call{method: http.MethodPatch, route: "/channels/:id/messages/:id", major: channelID,
		path: "/channels/" + url.PathEscape(channelID) + "/messages/" + url.PathEscape(messageID), body: body}, nil)
}

// interactionCallback answers an interaction. It must reach Discord within
// three seconds of the click.
func (c *restClient) interactionCallback(ctx context.Context, id, token string, body any) error {
	return c.do(ctx, call{method: http.MethodPost, route: "/interactions/:id/:token/callback", major: id,
		path: "/interactions/" + url.PathEscape(id) + "/" + url.PathEscape(token) + "/callback",
		body: body, interaction: true}, nil)
}

// followup sends a further message for an interaction that was answered.
// The interaction's token works for fifteen minutes.
func (c *restClient) followup(ctx context.Context, applicationID, token string, body messageBody) error {
	return c.do(ctx, call{method: http.MethodPost, route: "/webhooks/:id/:token", major: applicationID,
		path: "/webhooks/" + url.PathEscape(applicationID) + "/" + url.PathEscape(token),
		body: body, interaction: true}, nil)
}
