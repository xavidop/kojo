// Package slack is the Slack chat adapter: mentions and DMs in, threaded
// replies and approval buttons out.
//
// It runs in one of two modes. In socket mode it holds a Socket Mode
// WebSocket opened with the app-level token, so kōjō needs no public ingress.
// In http mode Slack calls /slack/events and /slack/interactive, and every
// request is checked against the signing secret.
//
// Delivery is at least once. An event or click is acknowledged to Slack once
// the Handler has accepted it; when the Handler returns an error the request
// is not acknowledged (HTTP 500, or no Socket Mode ack) so that Slack sends
// it again. Events Slack repeats after they were accepted are dropped.
package slack

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	slackapi "github.com/slack-go/slack"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// Surface is the adapter's name, as it appears in chat.Thread.Surface.
	Surface = "slack"

	// ModeSocket holds a Socket Mode connection. It is the default.
	ModeSocket = "socket"
	// ModeHTTP receives events and clicks as signed HTTP requests.
	ModeHTTP = "http"

	// EventsPath is where Slack posts Events API requests in http mode.
	EventsPath = "/slack/events"
	// InteractivePath is where Slack posts button clicks in http mode.
	InteractivePath = "/slack/interactive"
)

const (
	// ackBudget is how long a request waits for the Handler before it is
	// acknowledged anyway. Slack wants an answer within 3 seconds.
	ackBudget = 2 * time.Second
	// workTimeout bounds the handling of one event, user lookup included.
	workTimeout = 30 * time.Second
	// httpTimeout bounds one Slack API call of the default HTTP client.
	httpTimeout = 30 * time.Second

	seenLimit = 4096 // event and message IDs remembered for de-duplication
	seenTTL   = time.Hour
	userLimit = 2048 // users.info results kept
	userTTL   = time.Hour
	dmLimit   = 2048 // user ID → DM channel ID
	identWait = 10 * time.Second
)

// Adapter is the Slack implementation of chat.Adapter.
type Adapter struct {
	cfg  config.Slack
	mode string
	log  *slog.Logger
	api  *slackapi.Client
	now  func() time.Time

	ackBudget    time.Duration
	restartDelay time.Duration // pause before Socket Mode is started again
	pingInterval time.Duration // Socket Mode dead-connection timeout; 0 keeps the library default

	seen  *lru[string, struct{}]
	users *lru[string, userInfo]
	dms   *lru[string, string]

	identMu   sync.Mutex
	ident     identity
	identTry  time.Time
	identDone bool
}

// identity is who the bot token belongs to.
type identity struct {
	userID string // the bot user: U…
	botID  string // B…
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

// WithHTTPClient sets the HTTP client used for Slack Web API calls. The
// default is a client with a 30 second timeout.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) {
		if c != nil {
			o.client = c
		}
	}
}

// New builds the adapter from the Slack section of kojo.yaml. It fails when
// the mode is unknown or a token the mode needs is missing; it makes no
// network call (Check does).
func New(cfg config.Slack, opts ...Option) (*Adapter, error) {
	o := options{log: slog.Default(), client: &http.Client{Timeout: httpTimeout}}
	for _, opt := range opts {
		opt(&o)
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = ModeSocket
	}
	if cfg.BotToken == "" {
		return nil, errors.New("slack: bot_token is required")
	}
	switch mode {
	case ModeSocket:
		if cfg.AppToken == "" {
			return nil, errors.New("slack: app_token is required in socket mode")
		}
	case ModeHTTP:
		if cfg.SigningSecret == "" {
			return nil, errors.New("slack: signing_secret is required in http mode")
		}
	default:
		return nil, fmt.Errorf("slack: unknown mode %q (want %s or %s)", cfg.Mode, ModeSocket, ModeHTTP)
	}

	apiOpts := []slackapi.Option{
		slackapi.OptionHTTPClient(o.client),
		slackapi.OptionLog(logOutput{o.log}),
		// After OptionHTTPClient, so that the retry wraps the client above.
		// It retries rate limited calls (HTTP 429) only.
		slackapi.OptionRetry(2),
	}
	if cfg.APIURL != "" {
		apiOpts = append(apiOpts, slackapi.OptionAPIURL(strings.TrimRight(cfg.APIURL, "/")+"/"))
	}
	if cfg.AppToken != "" {
		apiOpts = append(apiOpts, slackapi.OptionAppLevelToken(cfg.AppToken))
	}

	return &Adapter{
		cfg:          cfg,
		mode:         mode,
		log:          o.log,
		api:          slackapi.New(cfg.BotToken, apiOpts...),
		now:          time.Now,
		ackBudget:    ackBudget,
		restartDelay: 2 * time.Second,
		seen:         newLRU[string, struct{}](seenLimit, seenTTL, time.Now),
		users:        newLRU[string, userInfo](userLimit, userTTL, time.Now),
		dms:          newLRU[string, string](dmLimit, 0, time.Now),
	}, nil
}

// Name is the surface name: slack.
func (a *Adapter) Name() string { return Surface }

// Mode is the mode the adapter runs in: socket or http.
func (a *Adapter) Mode() string { return a.mode }

// Check verifies the configuration against Slack: the bot token with
// auth.test, and in socket mode that the app-level token is an xapp- token.
// It is what kojo doctor runs.
func (a *Adapter) Check(ctx context.Context) error {
	if a.mode == ModeSocket && !strings.HasPrefix(a.cfg.AppToken, "xapp-") {
		return errors.New("slack: app_token is not an app-level token (it must start with xapp-)")
	}
	resp, err := a.api.AuthTestContext(ctx)
	if err != nil {
		return fmt.Errorf("slack: auth.test: %w", err)
	}
	if resp.BotID == "" {
		return errors.New("slack: bot_token does not belong to a bot user (use the xoxb- bot token)")
	}
	a.setIdentity(identity{userID: resp.UserID, botID: resp.BotID})
	return nil
}

// self returns the bot's own identity, asking auth.test for it the first
// time. ok is false while Slack cannot be reached; the lookup is then tried
// again, at most every identWait.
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
	resp, err := a.api.AuthTestContext(ctx)
	if err != nil {
		a.log.Warn("slack: auth.test failed, the bot does not know its own user ID yet", "error", err)
		return identity{}, false
	}
	a.ident = identity{userID: resp.UserID, botID: resp.BotID}
	a.identDone = true
	return a.ident, true
}

func (a *Adapter) setIdentity(id identity) {
	a.identMu.Lock()
	defer a.identMu.Unlock()
	a.ident, a.identDone = id, true
}

// userInfo is what users.info tells about a sender.
type userInfo struct {
	name  string
	email string
}

// lookupUser resolves a user's display name and email with users.info and
// caches the answer. A failed lookup is logged and returns empty values: the
// message is still delivered, without a name.
func (a *Adapter) lookupUser(ctx context.Context, userID string) userInfo {
	if userID == "" {
		return userInfo{}
	}
	if u, ok := a.users.get(userID); ok {
		return u
	}
	u, err := a.api.GetUserInfoContext(ctx, userID)
	if err != nil {
		a.log.Warn("slack: users.info failed", "user", userID, "error", err)
		return userInfo{}
	}
	info := userInfo{email: u.Profile.Email}
	for _, name := range []string{u.Profile.DisplayName, u.RealName, u.Profile.RealName, u.Name} {
		if name != "" {
			info.name = name
			break
		}
	}
	a.users.put(userID, info)
	return info
}

// logOutput sends slack-go's log lines to slog at debug level.
type logOutput struct{ log *slog.Logger }

// Output implements the logger interface of slack-go.
func (l logOutput) Output(_ int, s string) error {
	l.log.Debug("slack-go: " + strings.TrimSpace(s))
	return nil
}
