package forgejo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Name is the forge name of this adapter.
const Name = "forgejo"

const (
	userAgent = "kojo"
	// defaultTimeout bounds one request of the default HTTP client.
	defaultTimeout = 30 * time.Second
	// basicUser is the user name of the Basic credential. The forge reads
	// the token from the password and ignores the name.
	basicUser = "kojo"
)

var _ forge.Forge = (*Forge)(nil)

// Forge is a Forgejo or Gitea instance reached with one access token. It is
// safe for concurrent use.
type Forge struct {
	token  string
	secret []byte

	base string // instance root, no trailing slash
	api  string // base + /api/v1
	host string

	http *http.Client
	log  *slog.Logger
	now  func() time.Time

	mu    sync.Mutex
	login string
	// perFile is set once the server turned out not to have the multi-file
	// contents endpoint.
	perFile atomic.Bool
}

// Option configures New.
type Option func(*Forge)

// WithHTTPClient sets the HTTP client. The default has a 30 second timeout.
func WithHTTPClient(c *http.Client) Option {
	return func(f *Forge) {
		if c != nil {
			f.http = c
		}
	}
}

// WithLogger sets the logger. The default is slog.Default.
func WithLogger(l *slog.Logger) Option {
	return func(f *Forge) {
		if l != nil {
			f.log = l
		}
	}
}

// WithClock sets the clock. The default is time.Now.
func WithClock(now func() time.Time) Option {
	return func(f *Forge) {
		if now != nil {
			f.now = now
		}
	}
}

// New builds the adapter from the deployment config. It makes no request.
func New(cfg config.Forgejo, opts ...Option) (*Forge, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("forgejo: base_url is required")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("forgejo: token is required")
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("forgejo: base_url %q is not an http(s) URL", cfg.BaseURL)
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	// Accept the API root as well as the instance root.
	u.Path = strings.TrimSuffix(u.Path, "/api/v1")
	f := &Forge{
		token:  strings.TrimSpace(cfg.Token),
		secret: []byte(cfg.WebhookSecret),
		base:   u.String(),
		api:    u.String() + "/api/v1",
		host:   sandbox.EgressHost(u),
		http:   &http.Client{Timeout: defaultTimeout},
		log:    slog.Default(),
		now:    time.Now,
	}
	for _, opt := range opts {
		opt(f)
	}
	return f, nil
}

// Name is "forgejo", for Gitea too.
func (f *Forge) Name() string { return Name }

// BotLogin is the login of the token's user.
func (f *Forge) BotLogin(ctx context.Context) (string, error) {
	f.mu.Lock()
	login := f.login
	f.mu.Unlock()
	if login != "" {
		return login, nil
	}
	var user apiUser
	if err := f.call(ctx, request{method: http.MethodGet, path: "/user"}, &user); err != nil {
		return "", err
	}
	if user.Login == "" {
		return "", errors.New("forgejo: GET /user returned no login")
	}
	f.mu.Lock()
	f.login = user.Login
	f.mu.Unlock()
	return user.Login, nil
}

// CloneCredentials returns the configured token as a Basic credential for
// the instance's host, which serves both git over HTTPS and the API.
//
// The token is neither short-lived nor read-only: the forge cannot mint a
// narrower one on demand (see the package documentation). Expires is zero
// because the token does not expire.
func (f *Forge) CloneCredentials(_ context.Context, repo forge.Repo) ([]sandbox.HostCredential, error) {
	if _, err := repoPath(repo); err != nil {
		return nil, err
	}
	return []sandbox.HostCredential{{
		Name:        Name,
		Host:        f.host,
		Header:      "Authorization",
		Value:       "Basic " + basicAuth(basicUser, f.token),
		Placeholder: sandbox.Placeholder(Name),
		ReadOnly:    true,
		GitFetch:    true,
	}}, nil
}

// Check verifies that the instance answers and accepts the token. It
// returns one joined error naming every problem. A token's scopes cannot be
// read back, so a token that authenticates but lacks the repository or issue
// scope only shows in the first call that needs it.
func (f *Forge) Check(ctx context.Context) error {
	var version struct {
		Version string `json:"version"`
	}
	if err := f.call(ctx, request{method: http.MethodGet, path: "/version"}, &version); err != nil {
		return fmt.Errorf("forgejo: cannot reach %s: %w", f.base, err)
	}
	var errs []error
	if _, err := f.BotLogin(ctx); err != nil {
		errs = append(errs, fmt.Errorf("forgejo: cannot authenticate at %s: %w", f.base, err))
	}
	if len(f.secret) == 0 {
		errs = append(errs, errors.New("forgejo: webhook_secret is empty: every delivery is rejected"))
	}
	return errors.Join(errs...)
}
