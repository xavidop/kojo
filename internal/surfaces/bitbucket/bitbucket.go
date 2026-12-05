package bitbucket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Name is the forge name of this adapter.
const Name = "bitbucket"

const (
	userAgent = "kojo"
	// defaultTimeout bounds one request of the default HTTP client.
	defaultTimeout = 30 * time.Second
	// apiRoot is Bitbucket Cloud's REST API.
	apiRoot = "https://api.bitbucket.org/2.0"
	// gitHost serves git over HTTPS.
	gitHost = "bitbucket.org"
	// gitUser is the static user name Bitbucket documents for git over
	// HTTPS with an API token.
	gitUser = "x-bitbucket-api-token-auth"
	// maxSHAs bounds the cache of abbreviated commit hashes.
	maxSHAs = 4096
	// mergePollEvery and mergePollFor bound the wait for a merge Bitbucket
	// runs as a task.
	mergePollEvery = 2 * time.Second
	mergePollFor   = 2 * time.Minute
)

var _ forge.Forge = (*Forge)(nil)

// workspaceRE matches a workspace ID.
var workspaceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Forge is Bitbucket Cloud reached with one API token. It is safe for
// concurrent use.
type Forge struct {
	token     string
	secret    []byte
	workspace string

	api     string // API root, no trailing slash
	apiURL  *url.URL
	apiHost string
	gitHost string

	http *http.Client
	log  *slog.Logger
	now  func() time.Time
	// pollEvery and pollFor pace and bound the wait for a merge task.
	pollEvery, pollFor time.Duration

	mu  sync.Mutex
	bot *apiAccount
	// shas maps "workspace/repo@abbreviated" to the full commit hash.
	// A commit's hash never changes, so an entry never goes stale.
	shas map[string]string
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

// WithAPIURL sets the API root instead of https://api.bitbucket.org/2.0.
// Tests point it at a fake.
func WithAPIURL(raw string) Option {
	return func(f *Forge) {
		if raw != "" {
			f.api = strings.TrimRight(raw, "/")
		}
	}
}

// New builds the adapter from the deployment config. It makes no request.
func New(cfg config.Bitbucket, opts ...Option) (*Forge, error) {
	ws := strings.TrimSpace(cfg.Workspace)
	if ws == "" {
		return nil, errors.New("bitbucket: workspace is required")
	}
	if !workspaceRE.MatchString(ws) {
		return nil, fmt.Errorf("bitbucket: workspace %q is not a workspace ID", cfg.Workspace)
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("bitbucket: token is required")
	}
	f := &Forge{
		token:     strings.TrimSpace(cfg.Token),
		secret:    []byte(cfg.WebhookSecret),
		workspace: ws,
		api:       apiRoot,
		gitHost:   gitHost,
		http:      &http.Client{Timeout: defaultTimeout},
		log:       slog.Default(),
		now:       time.Now,
		pollEvery: mergePollEvery,
		pollFor:   mergePollFor,
		shas:      map[string]string{},
	}
	for _, opt := range opts {
		opt(f)
	}
	u, err := url.Parse(f.api)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("bitbucket: API URL %q is not an http(s) URL", f.api)
	}
	f.apiURL, f.apiHost = u, sandbox.EgressHost(u)
	return f, nil
}

// Name is "bitbucket".
func (f *Forge) Name() string { return Name }

// apiAccount is an account as the API and the webhooks show it: a user, a
// team or an app user. Logins are gone from Bitbucket; account_id is the
// Atlassian account ID that mentions carry, uuid Bitbucket's own ID.
type apiAccount struct {
	Type        string `json:"type"`
	AccountID   string `json:"account_id"`
	UUID        string `json:"uuid"`
	Nickname    string `json:"nickname"`
	DisplayName string `json:"display_name"`
}

// login is what kōjō calls the account: its Atlassian account ID, or its
// UUID for an account that has none.
func (a apiAccount) login() string {
	if a.AccountID != "" {
		return a.AccountID
	}
	return a.UUID
}

// same reports whether a and b are one account.
func (a apiAccount) same(b apiAccount) bool {
	switch {
	case a.AccountID != "" && b.AccountID != "":
		return strings.EqualFold(a.AccountID, b.AccountID)
	case a.UUID != "" && b.UUID != "":
		return strings.EqualFold(a.UUID, b.UUID)
	}
	return false
}

// account is the token's own account, read once.
func (f *Forge) account(ctx context.Context) (apiAccount, error) {
	f.mu.Lock()
	bot := f.bot
	f.mu.Unlock()
	if bot != nil {
		return *bot, nil
	}
	var a apiAccount
	if err := f.call(ctx, request{method: http.MethodGet, path: "/user"}, &a); err != nil {
		return apiAccount{}, err
	}
	if a.login() == "" {
		return apiAccount{}, errors.New("bitbucket: GET /user returned no account ID")
	}
	f.mu.Lock()
	f.bot = &a
	f.mu.Unlock()
	return a, nil
}

// BotLogin is the Atlassian account ID of the token's account: what a
// mention of it carries (@{account_id}) and what Permission takes.
func (f *Forge) BotLogin(ctx context.Context) (string, error) {
	a, err := f.account(ctx)
	if err != nil {
		return "", err
	}
	return a.login(), nil
}

// CloneCredentials returns the configured token for bitbucket.org, as the
// Basic credential Bitbucket documents for git over HTTPS with an API
// token, and for the API host as a Bearer token. Both are marked ReadOnly;
// only bitbucket.org is marked GitFetch, so no POST to the API host carries
// it (POST /2.0/repositories/{workspace}/{slug} creates a repository).
//
// The token is neither short-lived nor read-only: Bitbucket cannot mint a
// narrower one on demand (see the package documentation). Expires is zero
// because the API does not say when an API token expires.
func (f *Forge) CloneCredentials(_ context.Context, repo forge.Repo) ([]sandbox.HostCredential, error) {
	if _, err := repoPath(repo); err != nil {
		return nil, err
	}
	git := sandbox.HostCredential{
		Name:        Name,
		Host:        f.gitHost,
		Header:      "Authorization",
		Value:       "Basic " + basicAuth(gitUser, f.token),
		Placeholder: sandbox.Placeholder(Name),
		ReadOnly:    true,
		GitFetch:    true,
	}
	api := git
	api.Host, api.Value, api.GitFetch = f.apiHost, "Bearer "+f.token, false
	return []sandbox.HostCredential{git, api}, nil
}

// Check verifies that the API accepts the token and that the token's
// account can list the workspace's repositories. It returns one joined
// error naming every problem. An API token's scopes cannot be read back,
// so a token that authenticates but lacks a scope only shows in the first
// call that needs it.
func (f *Forge) Check(ctx context.Context) error {
	var errs []error
	if _, err := f.account(ctx); err != nil {
		errs = append(errs, fmt.Errorf("bitbucket: cannot authenticate at %s (the token needs the read:user:bitbucket scope): %w", f.api, err))
	} else {
		rq := request{method: http.MethodGet, path: "/repositories/" + url.PathEscape(f.workspace), query: url.Values{"pagelen": {"10"}}}
		if err := f.call(ctx, rq, nil); err != nil {
			errs = append(errs, fmt.Errorf("bitbucket: cannot list the repositories of workspace %s: %w", f.workspace, err))
		}
	}
	if len(f.secret) == 0 {
		errs = append(errs, errors.New("bitbucket: webhook_secret is empty: every delivery is rejected"))
	}
	return errors.Join(errs...)
}
