package gitlab

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Name is the forge name of this adapter.
const Name = "gitlab"

const (
	defaultBase = "https://gitlab.com"
	userAgent   = "kojo"
	// defaultTimeout bounds one request of the default HTTP client.
	defaultTimeout = 30 * time.Second
)

var _ forge.Forge = (*Forge)(nil)

// Forge is a GitLab instance reached with one access token. It is safe for
// concurrent use.
type Forge struct {
	token  string
	secret []byte

	base string // web root, no trailing slash
	api  string // base + /api/v4
	host string

	http *http.Client
	log  *slog.Logger
	now  func() time.Time

	mu    sync.Mutex
	login string
	self  *tokenInfo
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
func New(cfg config.GitLab, opts ...Option) (*Forge, error) {
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("gitlab: token is required")
	}
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultBase
	}
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("gitlab: base_url %q is not an http(s) URL", cfg.BaseURL)
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	// Accept the API root as well as the instance root.
	u.Path = strings.TrimSuffix(u.Path, "/api/v4")
	f := &Forge{
		token:  strings.TrimSpace(cfg.Token),
		secret: []byte(cfg.WebhookSecret),
		base:   u.String(),
		api:    u.String() + "/api/v4",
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

// Name is "gitlab".
func (f *Forge) Name() string { return Name }

// BotLogin is the username of the token's user. For a project or group
// access token that is its bot user (project_123_bot_...).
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
	if user.Username == "" {
		return "", errors.New("gitlab: GET /user returned no username")
	}
	f.mu.Lock()
	f.login = user.Username
	f.mu.Unlock()
	return user.Username, nil
}

// tokenInfo is GET /personal_access_tokens/self, which also describes
// project and group access tokens.
type tokenInfo struct {
	Name      string   `json:"name"`
	Scopes    []string `json:"scopes"`
	Active    bool     `json:"active"`
	Revoked   bool     `json:"revoked"`
	ExpiresAt string   `json:"expires_at"` // a date, or null
}

// expires is the moment the token stops working: the start of its expiry
// date, UTC. Zero means it does not expire, or GitLab did not say.
func (t *tokenInfo) expires() time.Time {
	day, err := time.Parse(time.DateOnly, t.ExpiresAt)
	if err != nil {
		return time.Time{}
	}
	return day
}

// tokenSelf describes the configured token. The answer is cached.
func (f *Forge) tokenSelf(ctx context.Context) (*tokenInfo, error) {
	f.mu.Lock()
	self := f.self
	f.mu.Unlock()
	if self != nil {
		return self, nil
	}
	self = &tokenInfo{}
	if err := f.call(ctx, request{method: http.MethodGet, path: "/personal_access_tokens/self"}, self); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.self = self
	f.mu.Unlock()
	return self, nil
}

// CloneCredentials returns the configured token as a credential for git
// over HTTPS on the GitLab host (Basic oauth2:<token>).
//
// The token is neither short-lived nor read-only: GitLab cannot mint a
// narrower one on demand (see the package documentation). It is marked
// ReadOnly and GitFetch, so the proxy sets it on git's fetch only, not on
// the API on the same host, where a Maintainer's reads include CI/CD
// variables and the runners token. Expires is the token's expiry date when
// GitLab reports one.
func (f *Forge) CloneCredentials(ctx context.Context, repo forge.Repo) ([]sandbox.HostCredential, error) {
	if _, err := projectPath(repo); err != nil {
		return nil, err
	}
	var expires time.Time
	if self, err := f.tokenSelf(ctx); err == nil {
		expires = self.expires()
	} else if errors.Is(err, forge.ErrUnauthorized) {
		return nil, err
	}
	return []sandbox.HostCredential{{
		Name:        Name,
		Host:        f.host,
		Header:      "Authorization",
		Value:       "Basic " + basicAuth("oauth2", f.token),
		Placeholder: sandbox.Placeholder(Name),
		Expires:     expires,
		ReadOnly:    true,
		GitFetch:    true,
	}}, nil
}

// Check verifies that GitLab answers, that the token is valid and that it
// has the api scope. It returns one joined error naming every problem.
func (f *Forge) Check(ctx context.Context) error {
	if _, err := f.BotLogin(ctx); err != nil {
		return fmt.Errorf("gitlab: cannot authenticate at %s: %w", f.base, err)
	}
	var errs []error
	if len(f.secret) == 0 {
		errs = append(errs, errors.New("gitlab: webhook_secret is empty: every delivery is rejected"))
	}
	self, err := f.tokenSelf(ctx)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		// GitLab before 15.5 cannot describe a token; the calls themselves
		// will tell.
	case err != nil:
		errs = append(errs, fmt.Errorf("gitlab: reading the token's scopes: %w", err))
	default:
		if self.Revoked || !self.Active {
			errs = append(errs, fmt.Errorf("gitlab: the token %q is revoked or expired", self.Name))
		}
		if !slices.Contains(self.Scopes, "api") {
			errs = append(errs, fmt.Errorf("gitlab: the token %q lacks the api scope (has %s)", self.Name, strings.Join(self.Scopes, ", ")))
		}
		if exp := self.expires(); !exp.IsZero() && !exp.After(f.now()) {
			errs = append(errs, fmt.Errorf("gitlab: the token %q expired on %s", self.Name, self.ExpiresAt))
		}
	}
	return errors.Join(errs...)
}
