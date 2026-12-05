package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	// jwtLifetime is how long an App JWT is valid. GitHub allows ten minutes.
	jwtLifetime = 9 * time.Minute
	// jwtBackdate covers a clock that runs ahead of GitHub's.
	jwtBackdate = time.Minute
	// tokenSlack is how long before its expiry a cached installation token
	// is replaced.
	tokenSlack = 5 * time.Minute
)

// cachedToken is the installation token of one installation.
type cachedToken struct {
	mu      sync.Mutex
	value   string
	expires time.Time
}

// appAuth returns the Authorization header that authenticates as the App.
func (f *Forge) appAuth() (string, error) {
	now := f.now()
	claims := jwt.RegisteredClaims{
		Issuer:    f.appID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-jwtBackdate)),
		ExpiresAt: jwt.NewNumericDate(now.Add(jwtLifetime)),
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(f.key)
	if err != nil {
		return "", fmt.Errorf("github: signing the App JWT: %w", err)
	}
	return "Bearer " + signed, nil
}

// appCall performs a request authenticated as the App.
func (f *Forge) appCall(ctx context.Context, rq request, out any) error {
	auth, err := f.appAuth()
	if err != nil {
		return err
	}
	rq.auth = auth
	return f.call(ctx, rq, out)
}

// installationID finds the installation that covers repo. The answer is
// cached; forgetInstallation drops it.
func (f *Forge) installationID(ctx context.Context, repo forge.Repo) (int64, error) {
	key := strings.ToLower(repo.Path)
	f.mu.Lock()
	id, ok := f.repoInst[key]
	f.mu.Unlock()
	if ok {
		return id, nil
	}
	base, err := repoPath(repo)
	if err != nil {
		return 0, err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err := f.appCall(ctx, request{method: http.MethodGet, path: base + "/installation"}, &inst); err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return 0, fmt.Errorf("github: the App is not installed on %s: %w", repo.Path, err)
		}
		return 0, err
	}
	f.mu.Lock()
	f.repoInst[key] = inst.ID
	f.mu.Unlock()
	return inst.ID, nil
}

func (f *Forge) forgetInstallation(repo forge.Repo) {
	f.mu.Lock()
	delete(f.repoInst, strings.ToLower(repo.Path))
	f.mu.Unlock()
}

// tokenRequest is the body of POST /app/installations/{id}/access_tokens.
type tokenRequest struct {
	Repositories []string          `json:"repositories,omitempty"`
	Permissions  map[string]string `json:"permissions,omitempty"`
}

// createToken asks GitHub for an installation token. body narrows it; nil
// asks for everything the installation has.
func (f *Forge) createToken(ctx context.Context, installation int64, body *tokenRequest) (string, time.Time, error) {
	rq := request{
		method: http.MethodPost,
		path:   "/app/installations/" + strconv.FormatInt(installation, 10) + "/access_tokens",
	}
	if body != nil {
		rq.body = body
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := f.appCall(ctx, rq, &out); err != nil {
		return "", time.Time{}, err
	}
	if out.Token == "" {
		return "", time.Time{}, fmt.Errorf("github: installation %d returned an empty token", installation)
	}
	return out.Token, out.ExpiresAt, nil
}

// installationToken returns the cached token of an installation, replacing
// it when it has less than tokenSlack left.
func (f *Forge) installationToken(ctx context.Context, installation int64) (string, error) {
	f.mu.Lock()
	ct := f.tokens[installation]
	if ct == nil {
		ct = &cachedToken{}
		f.tokens[installation] = ct
	}
	f.mu.Unlock()

	// One request at a time per installation; other installations are not
	// held up.
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if ct.value != "" && f.now().Before(ct.expires.Add(-tokenSlack)) {
		return ct.value, nil
	}
	token, expires, err := f.createToken(ctx, installation, nil)
	if err != nil {
		return "", err
	}
	ct.value, ct.expires = token, expires
	return token, nil
}

// dropToken forgets a cached token GitHub no longer accepts.
func (f *Forge) dropToken(installation int64, token string) {
	f.mu.Lock()
	ct := f.tokens[installation]
	f.mu.Unlock()
	if ct == nil {
		return
	}
	ct.mu.Lock()
	if ct.value == token {
		ct.value = ""
	}
	ct.mu.Unlock()
}

// repoToken returns an installation token for repo. An installation that
// disappeared (the App was reinstalled) is looked up again once.
func (f *Forge) repoToken(ctx context.Context, repo forge.Repo) (installation int64, token string, err error) {
	for attempt := 0; ; attempt++ {
		installation, err = f.installationID(ctx, repo)
		if err != nil {
			return 0, "", err
		}
		token, err = f.installationToken(ctx, installation)
		if err == nil {
			return installation, token, nil
		}
		if attempt > 0 || !errors.Is(err, forge.ErrNotFound) {
			return 0, "", err
		}
		f.forgetInstallation(repo)
	}
}

// forRepo prefixes rq.path with the repository's path and signs it with the
// installation token.
func (f *Forge) forRepo(ctx context.Context, repo forge.Repo, rq request) (request, int64, string, error) {
	base, err := repoPath(repo)
	if err != nil {
		return rq, 0, "", err
	}
	installation, token, err := f.repoToken(ctx, repo)
	if err != nil {
		return rq, 0, "", err
	}
	rq.path = base + rq.path
	rq.auth = "Bearer " + token
	return rq, installation, token, nil
}

// repoSend performs a repository request and returns the raw answer.
func (f *Forge) repoSend(ctx context.Context, repo forge.Repo, rq request) (*response, error) {
	rq, installation, token, err := f.forRepo(ctx, repo, rq)
	if err != nil {
		return nil, err
	}
	resp, err := f.send(ctx, rq)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusUnauthorized {
			f.dropToken(installation, token)
		}
		return nil, err
	}
	return resp, nil
}

// repoCall performs a repository request and decodes its JSON answer.
func (f *Forge) repoCall(ctx context.Context, repo forge.Repo, rq request, out any) error {
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		return err
	}
	return decode(rq, resp.body, out)
}

// repoList collects every page of a repository list.
func repoList[T any](ctx context.Context, f *Forge, repo forge.Repo, rq request, limit int, items func([]byte) ([]T, error)) ([]T, error) {
	rq, _, _, err := f.forRepo(ctx, repo, rq)
	if err != nil {
		return nil, err
	}
	return paginate(ctx, f, rq, limit, items)
}

// appSlug returns the App's slug, asking GitHub once.
func (f *Forge) appSlug(ctx context.Context) (string, error) {
	f.mu.Lock()
	slug := f.slug
	f.mu.Unlock()
	if slug != "" {
		return slug, nil
	}
	app, err := f.app(ctx)
	if err != nil {
		return "", err
	}
	if app.Slug == "" {
		return "", fmt.Errorf("github: GET /app returned no slug")
	}
	f.mu.Lock()
	f.slug = app.Slug
	f.mu.Unlock()
	return app.Slug, nil
}

// appInfo is GET /app.
type appInfo struct {
	Slug        string            `json:"slug"`
	Name        string            `json:"name"`
	Permissions map[string]string `json:"permissions"`
	Events      []string          `json:"events"`
}

func (f *Forge) app(ctx context.Context) (*appInfo, error) {
	var app appInfo
	if err := f.appCall(ctx, request{method: http.MethodGet, path: "/app"}, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// BotLogin is the App's bot account, "<slug>[bot]".
func (f *Forge) BotLogin(ctx context.Context) (string, error) {
	slug, err := f.appSlug(ctx)
	if err != nil {
		return "", err
	}
	return slug + "[bot]", nil
}

// CloneCredentials returns a fresh installation token that can only read
// the contents of repo, as one credential for the git host (Basic) and one
// for the API host (Bearer). On Enterprise Server both are the same host, so
// it returns the Basic credential alone: the API accepts it too.
func (f *Forge) CloneCredentials(ctx context.Context, repo forge.Repo) ([]sandbox.HostCredential, error) {
	_, name, _ := strings.Cut(repo.Path, "/")
	body := &tokenRequest{
		Repositories: []string{name},
		Permissions:  map[string]string{"contents": "read", "metadata": "read"},
	}
	var token string
	var expires time.Time
	for attempt := 0; ; attempt++ {
		installation, err := f.installationID(ctx, repo)
		if err != nil {
			return nil, err
		}
		token, expires, err = f.createToken(ctx, installation, body)
		if err == nil {
			break
		}
		if attempt > 0 || !errors.Is(err, forge.ErrNotFound) {
			return nil, err
		}
		f.forgetInstallation(repo)
	}

	git := sandbox.HostCredential{
		Name:        Name,
		Host:        f.gitHost,
		Header:      "Authorization",
		Value:       "Basic " + basicAuth("x-access-token", token),
		Placeholder: sandbox.Placeholder(Name),
		Expires:     expires,
		ReadOnly:    true,
		GitFetch:    true,
	}
	if f.apiHost == f.gitHost {
		// Enterprise Server: the API is under /api/v3 and /api/graphql of
		// the git host.
		return []sandbox.HostCredential{git}, nil
	}
	api := git
	api.Host = f.apiHost
	api.Value = "Bearer " + token
	api.GitFetch = false
	return []sandbox.HostCredential{git, api}, nil
}
