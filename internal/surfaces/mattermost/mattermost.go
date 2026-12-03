// Package mattermost is the Mattermost chat adapter: mentions and direct
// messages in, threaded replies and approval buttons out.
//
// It signs in as a bot account with an access token. Messages arrive over
// the server's WebSocket (/api/v4/websocket), which the adapter opens, so
// kōjō needs no ingress for them. A click on an approval button goes the
// other way: the Mattermost server calls <public_url>/mattermost/actions.
// Mattermost does not sign that request. Every button therefore carries a
// context signed with the action secret, which Mattermost keeps on the
// server and sends back with the click, and the endpoint accepts a click
// only when the signature holds.
//
// The WebSocket has no acknowledgements. A message the Handler refuses is
// tried again a few times and then dropped with an error in the log. After
// a dropped connection the adapter resumes the same connection, and the
// server replays what was missed for as long as it keeps the connection's
// queue; messages sent during a longer outage are not delivered.
package mattermost

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// Surface is the adapter's name, as it appears in chat.Thread.Surface.
	Surface = "mattermost"

	// ActionsPath is where the Mattermost server posts button clicks.
	ActionsPath = "/mattermost/actions"
)

const (
	// ackBudget is how long a click waits for the Handler before it is
	// answered anyway. Mattermost gives an integration 30 seconds by
	// default (ServiceSettings.OutgoingIntegrationRequestsTimeout).
	ackBudget = 10 * time.Second
	// workTimeout bounds the handling of one message or click, user lookup
	// and retries included.
	workTimeout = 60 * time.Second
	// httpTimeout bounds one API call of the default HTTP client.
	httpTimeout = 30 * time.Second

	// The server pings every 60 seconds. A connection that stays silent for
	// pongWait is taken for dead.
	pongWait = 90 * time.Second
	// helloWait is how long a new connection may take to say hello.
	helloWait = 20 * time.Second
	// writeWait bounds one write on the WebSocket.
	writeWait = 10 * time.Second

	backoffMin = time.Second
	backoffMax = time.Minute

	seenLimit    = 4096 // post IDs remembered for de-duplication
	seenTTL      = time.Hour
	userLimit    = 2048 // users kept
	userTTL      = time.Hour
	channelLimit = 2048 // channel names and usernames resolved to channel IDs
	channelTTL   = time.Hour
	identWait    = 10 * time.Second

	// deliveryTries is how often a message is offered to the Handler.
	deliveryTries = 3
	deliveryPause = time.Second
)

// Adapter is the Mattermost implementation of chat.Adapter.
type Adapter struct {
	cfg       config.Mattermost
	base      string // the server's URL, without a trailing slash
	wsURL     string
	actionURL string
	secret    []byte
	log       *slog.Logger
	http      *http.Client
	dialer    *websocket.Dialer
	now       func() time.Time

	ackBudget     time.Duration
	pongWait      time.Duration
	helloWait     time.Duration
	backoffMin    time.Duration
	backoffMax    time.Duration
	deliveryPause time.Duration

	seen     *lru[string, struct{}]
	users    *lru[string, userInfo]
	channels *lru[string, string]

	identMu   sync.Mutex
	ident     identity
	identTry  time.Time
	identDone bool

	clickMu sync.Mutex
	clicks  map[string][]*click // by post ID: clicks being answered
}

// identity is the account the token belongs to.
type identity struct {
	userID   string
	username string
	isBot    bool
}

var _ chat.Adapter = (*Adapter)(nil)

type options struct {
	log    *slog.Logger
	client *http.Client
}

// Option configures New.
type Option func(*options)

// WithLogger sets the logger. The default is slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.log = l
		}
	}
}

// WithHTTPClient sets the HTTP client used for Mattermost API calls. The
// default is a client with a 30 second timeout.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) {
		if c != nil {
			o.client = c
		}
	}
}

// New builds the adapter from the Mattermost section of kojo.yaml.
// publicURL is server.public_url: the Mattermost server must be able to
// reach it, because that is where button clicks are sent. New fails when a
// URL is not usable or the token is missing; it makes no network call
// (Check does).
//
// Without an action secret New makes one up. Buttons posted before a
// restart then stop working, and so do buttons posted by another replica.
func New(cfg config.Mattermost, publicURL string, opts ...Option) (*Adapter, error) {
	o := options{log: slog.Default(), client: &http.Client{Timeout: httpTimeout}}
	for _, opt := range opts {
		opt(&o)
	}

	base, err := httpURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("mattermost: url: %w", err)
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("mattermost: token is required")
	}
	public, err := httpURL(publicURL)
	if err != nil {
		return nil, fmt.Errorf("mattermost: the public URL of kōjō, which approval buttons call: %w", err)
	}

	secret := []byte(cfg.ActionSecret)
	if len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("mattermost: generate an action secret: %w", err)
		}
		o.log.Warn("mattermost: no action_secret is configured: approval buttons stop working when kōjō restarts, and do not work with several replicas")
	}

	return &Adapter{
		cfg:           cfg,
		base:          base,
		wsURL:         "ws" + strings.TrimPrefix(base, "http") + apiPrefix + "/websocket",
		actionURL:     public + ActionsPath,
		secret:        secret,
		log:           o.log,
		http:          o.client,
		dialer:        &websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: httpTimeout},
		now:           time.Now,
		ackBudget:     ackBudget,
		pongWait:      pongWait,
		helloWait:     helloWait,
		backoffMin:    backoffMin,
		backoffMax:    backoffMax,
		deliveryPause: deliveryPause,
		seen:          newLRU[string, struct{}](seenLimit, seenTTL, time.Now),
		users:         newLRU[string, userInfo](userLimit, userTTL, time.Now),
		channels:      newLRU[string, string](channelLimit, channelTTL, time.Now),
	}, nil
}

// httpURL checks that raw is an http or https URL with a host and returns
// it without a trailing slash, query or fragment. A path stays: Mattermost
// can be served under one.
func httpURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("it is empty")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("%q is not an http(s) URL", raw)
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return strings.TrimRight(u.String(), "/"), nil
}

// Name is the surface name: mattermost.
func (a *Adapter) Name() string { return Surface }

// Check verifies the configuration against the server: the token must be
// accepted and belong to a bot account, whose username and ID are logged.
// It is what kojo doctor runs.
func (a *Adapter) Check(ctx context.Context) error {
	id, err := a.whoAmI(ctx)
	if err != nil {
		if refused(err) {
			return fmt.Errorf("mattermost: %s does not accept the token: %w", a.base, err)
		}
		return fmt.Errorf("mattermost: %s: users/me: %w", a.base, err)
	}
	a.setIdentity(id)
	if !id.isBot {
		// With a person's token every direct message to that person would
		// be taken for a request to kōjō.
		return fmt.Errorf("mattermost: the token belongs to the user account @%s, not to a bot account: create a bot account and use its token", id.username)
	}
	a.log.Info("mattermost: the token works", "server", a.base, "username", id.username, "user_id", id.userID)
	return nil
}

// whoAmI asks the server whose token this is.
func (a *Adapter) whoAmI(ctx context.Context) (identity, error) {
	var me user
	if err := a.call(ctx, http.MethodGet, "/users/me", nil, &me); err != nil {
		return identity{}, err
	}
	if me.ID == "" {
		return identity{}, errors.New("the answer names no user: is this the URL of a Mattermost server?")
	}
	return identity{userID: me.ID, username: me.Username, isBot: me.IsBot}, nil
}

// self returns the bot's own identity, asking the server for it the first
// time. ok is false while the server cannot be reached; the lookup is then
// tried again, at most every identWait.
func (a *Adapter) self(ctx context.Context) (id identity, ok bool) {
	a.identMu.Lock()
	defer a.identMu.Unlock()
	if a.identDone {
		return a.ident, true
	}
	if !a.identTry.IsZero() && a.now().Sub(a.identTry) < identWait {
		return identity{}, false
	}
	a.identTry = a.now()
	me, err := a.whoAmI(ctx)
	if err != nil {
		a.log.Warn("mattermost: users/me failed, the bot does not know its own user ID yet", "error", err)
		return identity{}, false
	}
	a.ident, a.identDone = me, true
	return a.ident, true
}

// identity returns the bot's identity when it is already known. It makes no
// network call.
func (a *Adapter) identity() (identity, bool) {
	a.identMu.Lock()
	defer a.identMu.Unlock()
	return a.ident, a.identDone
}

func (a *Adapter) setIdentity(id identity) {
	a.identMu.Lock()
	defer a.identMu.Unlock()
	a.ident, a.identDone = id, true
}

// userInfo is what the users API tells about a sender.
type userInfo struct {
	name  string
	email string
}

// lookupUser resolves a user's name and email and caches the answer. The
// email is empty when the server hides it from the bot; the request then
// runs without a kōjō role. An answer without an email is not cached, so
// that a changed server setting takes effect at the next message. A failed
// lookup is logged and returns empty values: the message is still delivered.
func (a *Adapter) lookupUser(ctx context.Context, userID string) userInfo {
	if userID == "" {
		return userInfo{}
	}
	if u, ok := a.users.get(userID); ok {
		return u
	}
	var u user
	if err := a.call(ctx, http.MethodGet, "/users/"+url.PathEscape(userID), nil, &u); err != nil {
		a.log.Warn("mattermost: the user lookup failed", "user", userID, "error", err)
		return userInfo{}
	}
	info := userInfo{email: strings.TrimSpace(u.Email)}
	for _, name := range []string{strings.TrimSpace(u.FirstName + " " + u.LastName), u.Nickname, u.Username} {
		if name != "" {
			info.name = name
			break
		}
	}
	if info.email != "" {
		a.users.put(userID, info)
	}
	return info
}
