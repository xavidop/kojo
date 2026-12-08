// Package teams is the Microsoft Teams chat adapter: personal messages and
// mentions in, threaded replies and approval cards out.
//
// A Teams bot is an Azure Bot registration. Teams hands every message to the
// Bot Connector service, which POSTs it as an activity to the bot's messaging
// endpoint, /teams/messages, with a bearer token. kōjō answers by calling the
// Bot Connector REST API at the service URL the activity named, with an
// access token it gets from Microsoft Entra ID with the bot's app ID and
// password.
//
// Every incoming request is authenticated: the token must be signed by a key
// the Bot Connector publishes, name the Bot Connector as issuer and this bot
// as audience, be within its validity period, and carry the service URL the
// activity carries. The activity must come from an allowed tenant, and its
// service URL must be a Teams endpoint, since that is where the bot's own
// token is sent next.
//
// A chat.Thread of this surface carries what a reply needs, so that a
// session can answer an hour later from another replica: Channel is the
// conversation ID and the service URL, joined by "|". A bare conversation ID
// is accepted as well and uses the configured service URL; that is what a
// schedule's notify holds.
//
// Delivery is at least once. An activity is acknowledged once the Handler
// has accepted it; when the Handler returns an error the request fails with
// 500 and the activity is handled afresh if it is sent again. Activities
// repeated after they were accepted are dropped.
package teams

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/netguard"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// Surface is the adapter's name, as it appears in chat.Thread.Surface.
	Surface = "teams"

	// MessagesPath is the bot's messaging endpoint, under the public URL.
	MessagesPath = "/teams/messages"

	// DefaultLoginURL is where the bot gets its access token.
	DefaultLoginURL = "https://login.microsoftonline.com"
	// DefaultTokenScope is the scope of that token: the Bot Connector API.
	DefaultTokenScope = "https://api.botframework.com/.default"
	// DefaultOpenIDMetadataURL names the keys the Bot Connector signs its
	// requests with.
	DefaultOpenIDMetadataURL = "https://login.botframework.com/v1/.well-known/openidconfiguration"
	// DefaultServiceURL is the Bot Connector endpoint of the public cloud,
	// for messages that answer no incoming activity.
	DefaultServiceURL = "https://smba.trafficmanager.net/teams/"

	// FormatExtended is Teams' extended Markdown mode. It is the default.
	FormatExtended = "extendedmarkdown"
	// FormatMarkdown is Teams' older Markdown mode, without tables.
	FormatMarkdown = "markdown"
)

const (
	// multiTenantAuthority is the Entra ID tenant a multi-tenant bot
	// registration gets its token from.
	multiTenantAuthority = "botframework.com"
	// defaultIssuer signs the Bot Connector's requests when the OpenID
	// metadata names no issuer.
	defaultIssuer = "https://api.botframework.com"
	// channelTeams is the channelId of activities that come from Teams.
	channelTeams = "msteams"

	// ackBudget is how long a request waits for the Handler before it is
	// acknowledged anyway. The Bot Connector waits 25 seconds for an answer.
	ackBudget = 10 * time.Second
	// workTimeout bounds the handling of one activity, member lookup included.
	workTimeout = 30 * time.Second
	// httpTimeout bounds one call of the default HTTP client.
	httpTimeout = 30 * time.Second
	// retryDelay is the first pause before a throttled call is tried again.
	retryDelay = 500 * time.Millisecond

	seenLimit   = 4096 // activity IDs remembered for de-duplication
	seenTTL     = time.Hour
	memberLimit = 2048 // conversation member lookups kept
	memberTTL   = time.Hour
)

// teamsHosts are the Bot Connector hosts of Microsoft Teams: the public
// cloud, GCC, GCC High and DoD. The bot's token is sent to these hosts and to
// the host of the configured service URL, and nowhere else.
var teamsHosts = map[string]bool{
	"smba.trafficmanager.net":            true,
	"smba.infra.gcc.teams.microsoft.com": true,
	"smba.infra.gov.teams.microsoft.us":  true,
	"smba.infra.dod.teams.microsoft.us":  true,
}

// Adapter is the Microsoft Teams implementation of chat.Adapter.
type Adapter struct {
	cfg  config.Teams
	log  *slog.Logger
	http *http.Client
	now  func() time.Time

	appID       string
	tokenURL    string
	scope       string
	metadataURL string
	serviceURL  string // for threads that name none
	trustedBase string // scheme://host of serviceURL
	extended    bool   // send extendedmarkdown
	tenants     map[string]bool

	ackBudget  time.Duration
	retryDelay time.Duration // first pause before a throttled call is retried
	maxPause   time.Duration // longest such pause

	tokens tokenCache
	keys   keyCache

	seen    *lru[string, struct{}]
	members *lru[string, member]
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

// WithHTTPClient sets the HTTP client used for every outgoing call: the
// token endpoint, the signing keys and the Bot Connector. The default is a
// client with a 30 second timeout that follows no redirects.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) {
		if c != nil {
			o.client = c
		}
	}
}

// New builds the adapter from the Teams section of kojo.yaml. It fails when
// a required value is missing or a URL does not parse; it makes no network
// call (Check does).
func New(cfg config.Teams, opts ...Option) (*Adapter, error) {
	o := options{log: slog.Default(), client: &http.Client{
		Timeout: httpTimeout,
		// None of the endpoints redirects, and a redirect that is followed
		// would repeat the password or an activity to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for _, opt := range opts {
		opt(&o)
	}

	appID := strings.TrimSpace(cfg.AppID)
	if appID == "" {
		return nil, errors.New("teams: app_id is required")
	}
	if cfg.AppPassword == "" {
		return nil, errors.New("teams: app_password is required")
	}

	tenant := strings.TrimSpace(cfg.TenantID)
	tenants := map[string]bool{}
	for _, t := range append([]string{tenant}, cfg.AllowedTenants...) {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			tenants[t] = true
		}
	}
	if len(tenants) == 0 {
		return nil, errors.New("teams: tenant_id (a single-tenant bot registration) or allowed_tenants (a multi-tenant one) is required")
	}

	extended := true
	switch strings.ToLower(strings.TrimSpace(cfg.TextFormat)) {
	case "", FormatExtended:
	case FormatMarkdown:
		extended = false
	default:
		return nil, fmt.Errorf("teams: unknown text_format %q (want %s or %s)", cfg.TextFormat, FormatExtended, FormatMarkdown)
	}

	login, err := baseURL("login_url", cfg.LoginURL, DefaultLoginURL)
	if err != nil {
		return nil, err
	}
	metadata, err := baseURL("openid_metadata_url", cfg.OpenIDMetadataURL, DefaultOpenIDMetadataURL)
	if err != nil {
		return nil, err
	}
	service, err := baseURL("service_url", cfg.ServiceURL, DefaultServiceURL)
	if err != nil {
		return nil, err
	}
	authority := tenant
	if authority == "" {
		authority = multiTenantAuthority
	}
	scope := strings.TrimSpace(cfg.TokenScope)
	if scope == "" {
		scope = DefaultTokenScope
	}

	a := &Adapter{
		cfg:         cfg,
		log:         o.log,
		http:        o.client,
		now:         time.Now,
		appID:       appID,
		tokenURL:    login.String() + "/" + url.PathEscape(authority) + "/oauth2/v2.0/token",
		scope:       scope,
		metadataURL: metadata.String(),
		serviceURL:  service.String(),
		trustedBase: service.Scheme + "://" + service.Host,
		extended:    extended,
		tenants:     tenants,
		ackBudget:   ackBudget,
		retryDelay:  retryDelay,
		maxPause:    maxPause,
	}
	a.seen = newLRU[string, struct{}](seenLimit, seenTTL, a.clock)
	a.members = newLRU[string, member](memberLimit, memberTTL, a.clock)
	return a, nil
}

// baseURL parses a configured URL, or its default when it is empty, and
// drops a trailing slash.
func baseURL(name, raw, def string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = def
	}
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	switch {
	case err != nil:
		// The parse error would repeat the value, which may hold a password.
		return nil, fmt.Errorf("teams: %s is not a URL", name)
	case u.User != nil:
		return nil, fmt.Errorf("teams: %s must not hold a user name or a password", name)
	case u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
		return nil, fmt.Errorf("teams: %s %q is not an http(s) URL", name, raw)
	}
	u.RawQuery, u.Fragment = "", ""
	return u, nil
}

// clock is the adapter's time source. The caches read it through this
// method, so that a test which replaces a.now moves them as well.
func (a *Adapter) clock() time.Time { return a.now() }

// Name is the surface name: teams.
func (a *Adapter) Name() string { return Surface }

// Run blocks until ctx ends. Meanwhile it keeps the Bot Connector's signing
// keys fresh, so that an incoming request rarely waits for them. A failed
// refresh is logged; the keys are then fetched when a request needs them.
func (a *Adapter) Run(ctx context.Context, _ chat.Handler) error {
	refresh := func() {
		rctx, cancel := context.WithTimeout(ctx, httpTimeout)
		defer cancel()
		if err := a.refreshKeys(rctx); err != nil && ctx.Err() == nil {
			a.log.Warn("teams: could not refresh the Bot Connector's signing keys", "error", err)
		}
	}
	refresh()
	t := time.NewTicker(keysRefreshEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			refresh()
		}
	}
}

// Check verifies the configuration against Microsoft: it gets a fresh access
// token with the app ID and password, and fetches the keys incoming requests
// are verified with. It is what kojo doctor runs.
func (a *Adapter) Check(ctx context.Context) error {
	if _, err := a.freshToken(ctx); err != nil {
		return err
	}
	if err := a.refreshKeys(ctx); err != nil {
		return fmt.Errorf("teams: the credentials work, but incoming requests cannot be verified: %w", err)
	}
	return nil
}

// trusted checks that raw is a Bot Connector endpoint the bot's token may be
// sent to, and returns it without a trailing slash. Teams' own hosts qualify
// over HTTPS, and so does the host of the configured service URL. A host is
// compared with A to Z lower-cased and nothing else (netguard.LowerASCII):
// Unicode's case rules would take smba.traffİcmanager.net for a Teams host,
// which net/http dials as another name.
func (a *Adapter) trusted(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("teams: %q is not a service URL", raw)
	}
	switch {
	case u.Scheme+"://"+u.Host == a.trustedBase:
	case u.Scheme == "https" && teamsHosts[netguard.LowerASCII(u.Hostname())] && (u.Port() == "" || u.Port() == "443"):
	default:
		return "", fmt.Errorf("teams: %s://%s is not a Teams service URL; the bot's token is not sent there (chat.teams.service_url names another host to trust)", u.Scheme, u.Host)
	}
	return u.String(), nil
}

// allowedTenant reports whether activities of the tenant are accepted.
func (a *Adapter) allowedTenant(id string) bool {
	return id != "" && a.tenants[strings.ToLower(id)]
}
