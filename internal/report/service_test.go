package report_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/report"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

type fixture struct {
	t      *testing.T
	st     *memory.Store
	cfg    *config.Manager
	svc    *report.Service
	srv    *httptest.Server
	logs   *bytes.Buffer
	mu     sync.Mutex
	now    time.Time
	public map[string]bool
}

func newFixture(t *testing.T, secret string) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, st: memory.New(), logs: &bytes.Buffer{}, now: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
		public: map[string]bool{}}
	log := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.cfg = config.NewManager(f.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, f.cfg.Load(ctx))
	f.svc = report.New(report.Options{Secret: secret, PublicURL: "https://kojo.test/", Store: f.st, Config: f.cfg, Log: log,
		Public: func(ses *store.Session) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.public[ses.ID]
		},
		ConfidentialSkill: func(name string) bool { return name == "security-audit" },
		Now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.now
		}})
	mux := http.NewServeMux()
	mux.Handle("GET /r/{token}", f.svc)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) session(repo string, public bool, steps ...store.Step) *store.Session {
	f.t.Helper()
	ctx := context.Background()
	ses, err := f.st.Enqueue(ctx, store.Request{Surface: "github", Repo: repo, Number: 4, Title: "Pagination", Text: "The last page repeats items."})
	require.NoError(f.t, err)
	ses.Status, ses.Result = store.SessionSucceeded, &store.SessionResult{Outcome: "draft_pr_opened", Passed: true, Summary: "Counted with the filter."}
	require.NoError(f.t, f.st.UpdateSession(ctx, ses))
	for i := range steps {
		steps[i].SessionID = ses.ID
		require.NoError(f.t, f.st.AppendStep(ctx, &steps[i]))
	}
	f.mu.Lock()
	f.public[ses.ID] = public
	f.mu.Unlock()
	return ses
}

func (f *fixture) setMode(scope, mode string) {
	f.t.Helper()
	_, err := f.cfg.Put(context.Background(), scope, config.ObjReports, config.ReportSettings{Mode: mode}, "test", "")
	require.NoError(f.t, err)
}

func (f *fixture) open(link string) (int, http.Header, string) {
	f.t.Helper()
	u := strings.Replace(link, "https://kojo.test", f.srv.URL, 1)
	resp, err := f.srv.Client().Get(u)
	require.NoError(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(f.t, err)
	return resp.StatusCode, resp.Header, string(b)
}

func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func TestShareOpenAndRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, "a-session-secret")
	ses := f.session("github/acme/api", true)

	l, err := f.svc.Share(ctx, ses.ID, 0, "ana@acme.test")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(l.URL, "https://kojo.test/r/"), l.URL)
	assert.Equal(t, f.now.Add(config.DefaultReportTTL), l.ExpiresAt, "the default lifetime is 30 days")

	status, h, page := f.open(l.URL)
	require.Equal(t, http.StatusOK, status, page)
	assert.Contains(t, page, "Counted with the filter.")
	assert.Contains(t, page, "The last page repeats items.")
	assert.Contains(t, page, "this link works until 2027-01-02 10:00 UTC")
	assert.Contains(t, page, `href="https://kojo.test/sessions/`+ses.ID+`"`, "maintainers are pointed at the dashboard")
	assertSecurityHeaders(t, h, page)

	audit, err := f.st.ListAudit(ctx, store.AuditFilter{SessionID: ses.ID, Action: report.ActionLink})
	require.NoError(t, err)
	require.Len(t, audit, 1)
	assert.Equal(t, "ana@acme.test", audit[0].Actor)
	token := strings.TrimPrefix(l.URL, "https://kojo.test/r/")
	assert.NotContains(t, string(audit[0].Detail), token, "the link is not audited")

	// Revoking ends every link made so far; a link made afterwards works.
	n, err := f.svc.Revoke(ctx, ses.ID, "admin@acme.test")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	status, h, page = f.open(l.URL)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Contains(t, page, "The link was revoked")
	assertSecurityHeaders(t, h, page)
	fresh, err := f.svc.Share(ctx, ses.ID, 0, "ana@acme.test")
	require.NoError(t, err)
	status, _, _ = f.open(fresh.URL)
	assert.Equal(t, http.StatusOK, status)
	_, err = f.svc.Revoke(ctx, ses.ID, "admin@acme.test")
	require.NoError(t, err)
	status, _, _ = f.open(fresh.URL)
	assert.Equal(t, http.StatusNotFound, status, "a second revocation ends the second link")

	// A shorter lifetime than the setting's is kept, a longer one is not.
	short, err := f.svc.Share(ctx, ses.ID, 2*time.Hour, "ana@acme.test")
	require.NoError(t, err)
	assert.Equal(t, f.now.Add(2*time.Hour), short.ExpiresAt)
	long, err := f.svc.Share(ctx, ses.ID, 400*24*time.Hour, "ana@acme.test")
	require.NoError(t, err)
	assert.Equal(t, f.now.Add(config.DefaultReportTTL), long.ExpiresAt)
	_, err = f.svc.Share(ctx, ses.ID, time.Minute, "ana@acme.test")
	assert.Error(t, err, "a link works for at least an hour")

	// Expiry.
	f.advance(2 * time.Hour)
	status, _, page = f.open(short.URL)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Contains(t, page, "The link expired")
	status, _, _ = f.open(long.URL)
	assert.Equal(t, http.StatusOK, status)

	assert.NotContains(t, f.logs.String(), strings.TrimPrefix(long.URL, "https://kojo.test/r/"), "nothing logs a link")
}

func TestLinksFollowTheSettings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, "a-session-secret")
	public := f.session("github/acme/api", true)
	private := f.session("github/acme/secret", false)

	// public_repos, the default: the public repository only.
	l, err := f.svc.Share(ctx, public.ID, 0, "ana")
	require.NoError(t, err)
	_, err = f.svc.Share(ctx, private.ID, 0, "ana")
	var refused *report.Refused
	require.ErrorAs(t, err, &refused)
	assert.Contains(t, refused.Reason, "public repositories only")
	u, err := f.svc.For(ctx, private, false, false)
	require.NoError(t, err)
	assert.Empty(t, u, "the core gets no link for a private repository")
	u, err = f.svc.For(ctx, public, true, false)
	require.NoError(t, err)
	assert.NotEmpty(t, u)
	u, err = f.svc.For(ctx, public, true, true)
	require.NoError(t, err)
	assert.Empty(t, u, "nor for a confidential session")

	// all, for one repository: its private sessions get links too.
	f.setMode(store.RepoScope("github/acme/secret"), config.ReportsAll)
	pl, err := f.svc.Share(ctx, private.ID, 0, "ana")
	require.NoError(t, err)
	status, _, _ := f.open(pl.URL)
	assert.Equal(t, http.StatusOK, status)

	// off, for the org: every link stops working at once, and the
	// repository's own value still wins for its repository.
	f.setMode(store.ScopeOrg, config.ReportsOff)
	status, _, page := f.open(l.URL)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Contains(t, page, "no longer shared")
	_, err = f.svc.Share(ctx, public.ID, 0, "ana")
	assert.ErrorAs(t, err, &refused)
	status, _, _ = f.open(pl.URL)
	assert.Equal(t, http.StatusOK, status)
}

func TestConfidentialSessionsHaveNoReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, "a-session-secret")
	f.setMode(store.ScopeOrg, config.ReportsAll)
	in, _ := json.Marshal(map[string]any{"task": "audit", "confidential": true})
	audit := f.session("github/acme/api", true, store.Step{Kind: store.StepSubagent, Name: "security-audit", Input: in})
	renamed := f.session("github/acme/api", true, store.Step{Kind: store.StepSubagent, Name: "our-audit", Input: in})
	old := f.session("github/acme/api", true, store.Step{Kind: store.StepSubagent, Name: "security-audit"})
	for _, ses := range []*store.Session{audit, renamed, old} {
		_, err := f.svc.Share(ctx, ses.ID, 0, "ana")
		assert.ErrorContains(t, err, "confidential", ses.ID)
		_, err = f.svc.HTML(ctx, ses.ID)
		assert.ErrorContains(t, err, "confidential", ses.ID)
	}

	// A link made while a session was at work stops working once the
	// session runs a confidential skill: each opening checks again.
	later := f.session("github/acme/api", true)
	l, err := f.svc.Share(ctx, later.ID, 0, "ana")
	require.NoError(t, err)
	require.NoError(t, f.st.AppendStep(ctx, &store.Step{SessionID: later.ID, Kind: store.StepSubagent, Name: "x", Input: in}))
	status, _, _ := f.open(l.URL)
	assert.Equal(t, http.StatusNotFound, status)
}

func TestNoSecretNoLinks(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "")
	ses := f.session("github/acme/api", true)
	assert.False(t, f.svc.Enabled())
	_, err := f.svc.Share(context.Background(), ses.ID, 0, "ana")
	assert.ErrorIs(t, err, report.ErrUnavailable)
	u, err := f.svc.For(context.Background(), ses, true, false)
	assert.NoError(t, err)
	assert.Empty(t, u)
	status, h, page := f.open("https://kojo.test/r/anything")
	assert.Equal(t, http.StatusNotFound, status)
	assertSecurityHeaders(t, h, page)
}

func TestBadLinks(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a-session-secret")
	other := report.NewSigner("another-secret").Mint(report.Claims{Session: "ses_1", Expires: time.Now().Add(time.Hour)})
	for _, link := range []string{"https://kojo.test/r/x", "https://kojo.test/r/" + other, "https://kojo.test/r/" + strings.Repeat("A", 300)} {
		status, h, page := f.open(link)
		assert.Equal(t, http.StatusNotFound, status, link)
		assert.Contains(t, page, "not valid")
		assertSecurityHeaders(t, h, page)
	}
	// A valid token for a session that does not exist.
	missing := report.NewSigner("a-session-secret").Mint(report.Claims{Session: "ses_gone", Expires: f.now.Add(time.Hour)})
	status, _, page := f.open("https://kojo.test/r/" + missing)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Contains(t, page, "no longer exists")

	// A report is only read.
	ses := f.session("github/acme/api", true)
	l, err := f.svc.Share(context.Background(), ses.ID, 0, "ana")
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/r/x", nil)
	w := httptest.NewRecorder()
	f.svc.ServeHTTP(w, req)
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	head, err := http.NewRequest(http.MethodHead, strings.Replace(l.URL, "https://kojo.test", f.srv.URL, 1), nil)
	require.NoError(t, err)
	resp, err := f.srv.Client().Do(head)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

var styleBlock = regexp.MustCompile(`(?s)<style>(.*?)</style>`)

// assertSecurityHeaders checks what every answer of /r/ carries: a CSP that
// allows no script and only the page's own style, by its hash.
func assertSecurityHeaders(t *testing.T, h http.Header, page string) {
	t.Helper()
	assert.Equal(t, "text/html; charset=utf-8", h.Get("Content-Type"))
	assert.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
	assert.Equal(t, "no-referrer", h.Get("Referrer-Policy"))
	assert.Equal(t, "noindex, nofollow, noarchive", h.Get("X-Robots-Tag"))
	assert.Equal(t, "DENY", h.Get("X-Frame-Options"))
	assert.Equal(t, "no-store", h.Get("Cache-Control"))
	csp := h.Get("Content-Security-Policy")
	assert.Contains(t, csp, "default-src 'none'")
	assert.Contains(t, csp, "frame-ancestors 'none'")
	assert.Contains(t, csp, "base-uri 'none'")
	assert.Contains(t, csp, "form-action 'none'")
	assert.NotContains(t, csp, "script-src")
	assert.NotContains(t, csp, "unsafe-inline")
	m := styleBlock.FindStringSubmatch(page)
	require.NotNil(t, m, "the page has its style")
	sum := sha256.Sum256([]byte(m[1]))
	assert.Contains(t, csp, "style-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'", "the CSP allows the page's style by its hash")
	assert.NotContains(t, strings.ToLower(page), "<script")
	assert.Contains(t, page, `<meta name="robots" content="noindex, nofollow, noarchive">`)
	assert.Contains(t, page, `<meta name="referrer" content="no-referrer">`)
}
