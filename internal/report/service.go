package report

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// Audit actions.
const (
	// ActionLink is audited when a person makes a link (never with the
	// link itself).
	ActionLink = "report.link"
	// ActionRevoke is audited when an admin revokes a session's links. The
	// number of these entries is the revocation count every token carries:
	// the audit log is append-only, so a revocation cannot be undone.
	ActionRevoke = "report.revoke"
)

// ErrUnavailable is returned when the server cannot make links at all.
var ErrUnavailable = errors.New("report links need server.auth.session_secret, which signs them, and server.public_url, which they point at")

// Options configure a Service.
type Options struct {
	// Secret is server.auth.session_secret. Without one, there are no links.
	Secret string
	// PublicURL is server.public_url: links are /r/<token> under it.
	PublicURL string
	Store     store.Store
	Config    *config.Manager
	// Public reports whether a stored session's repository, and every
	// repository the session read, was public when it ran
	// (core.PublicSession). Nil counts every session as private.
	Public func(ses *store.Session) bool
	// ConfidentialSkill reports whether a skill of that name is marked
	// confidential (the built-in skills).
	ConfidentialSkill func(name string) bool
	Log               *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Service makes, checks and serves report links.
type Service struct {
	o      Options
	signer *Signer
	// busy bounds the reports rendered at once, since anyone with a link
	// can ask for one.
	busy chan struct{}
}

// New builds a Service.
func New(o Options) *Service {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.PublicURL = strings.TrimSuffix(o.PublicURL, "/")
	return &Service{o: o, signer: NewSigner(o.Secret), busy: make(chan struct{}, 8)}
}

// Enabled reports whether links can be made.
func (s *Service) Enabled() bool { return s != nil && s.signer != nil && s.o.PublicURL != "" }

// Link is a link to a session's report.
type Link struct {
	Session   string    `json:"session"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// revocations counts the revocations of a session's links.
func (s *Service) revocations(ctx context.Context, id string) (int, error) {
	list, err := s.o.Store.ListAudit(ctx, store.AuditFilter{SessionID: id, Action: ActionRevoke, Limit: MaxRevocations + 1})
	if err != nil {
		return 0, err
	}
	return len(list), nil
}

func (s *Service) mint(ctx context.Context, id string, ttl time.Duration) (*Link, error) {
	revs, err := s.revocations(ctx, id)
	if err != nil {
		return nil, err
	}
	if revs >= MaxRevocations {
		return nil, &Refused{Reason: fmt.Sprintf("its links were revoked %d times, the most there can be", revs)}
	}
	exp := s.o.Now().Add(ttl).Truncate(time.Second)
	tok := s.signer.Mint(Claims{Session: id, Revocations: revs, Expires: exp})
	return &Link{Session: id, URL: s.o.PublicURL + "/r/" + tok, ExpiresAt: exp.UTC()}, nil
}

// For is the core's way in: the address of a new link to the report of a
// session at work, or "" when settings/reports or the session do not allow
// one. public and confidential are what the session knows of itself.
func (s *Service) For(ctx context.Context, ses *store.Session, public, confidential bool) (string, error) {
	if !s.Enabled() {
		return "", nil
	}
	set := s.o.Config.Reports(ses.Repo)
	f := Facts{Repo: ses.Repo, Public: public, Confidential: confidential || ses.Request.Confidential, Kind: ses.Request.Kind}
	if Decide(set, f) != nil {
		return "", nil
	}
	l, err := s.mint(ctx, ses.ID, set.Lifetime())
	if err != nil {
		var refused *Refused
		if errors.As(err, &refused) {
			return "", nil
		}
		return "", err
	}
	return l.URL, nil
}

// load reads a stored session and its steps, and checks that it may have a
// report now.
func (s *Service) load(ctx context.Context, id string) (*store.Session, []store.Step, config.ReportSettings, error) {
	ses, err := s.o.Store.GetSession(ctx, id)
	if err != nil {
		return nil, nil, config.ReportSettings{}, err
	}
	steps, err := s.o.Store.ListSteps(ctx, id)
	if err != nil {
		return nil, nil, config.ReportSettings{}, err
	}
	set := s.o.Config.Reports(ses.Repo)
	f := Facts{Repo: ses.Repo, Kind: ses.Request.Kind, Confidential: confidential(ses, steps, s.o.ConfidentialSkill)}
	if s.o.Public != nil {
		f.Public = s.o.Public(ses)
	}
	return ses, steps, set, Decide(set, f)
}

// Share makes a link to a session's report for a person: the settings'
// lifetime, or ttl when it is shorter. It is audited without the link.
func (s *Service) Share(ctx context.Context, id string, ttl time.Duration, actor string) (*Link, error) {
	if !s.Enabled() {
		return nil, ErrUnavailable
	}
	_, _, set, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	life := set.Lifetime()
	if ttl > 0 {
		if ttl < config.MinReportTTL {
			return nil, &Refused{Reason: fmt.Sprintf("a link works for at least %s", config.MinReportTTL)}
		}
		life = min(life, ttl)
	}
	l, err := s.mint(ctx, id, life)
	if err != nil {
		return nil, err
	}
	s.audit(ctx, actor, ActionLink, id, map[string]any{"expires_at": l.ExpiresAt})
	return l, nil
}

// Revoke ends every link to a session's report made so far, the ones in
// pull request descriptions included. A link made afterwards works.
func (s *Service) Revoke(ctx context.Context, id, actor string) (int, error) {
	if _, err := s.o.Store.GetSession(ctx, id); err != nil {
		return 0, err
	}
	revs, err := s.revocations(ctx, id)
	if err != nil {
		return 0, err
	}
	if revs >= MaxRevocations {
		return revs, &Refused{Reason: fmt.Sprintf("its links were revoked %d times already; links can no longer be made for it, so none is left to revoke", revs)}
	}
	if err := s.o.Store.AppendAudit(ctx, store.AuditEntry{Actor: actor, SessionID: id, Action: ActionRevoke, Target: id}); err != nil {
		return 0, err
	}
	return revs + 1, nil
}

func (s *Service) audit(ctx context.Context, actor, action, id string, detail map[string]any) {
	var e store.AuditEntry
	e.Actor, e.SessionID, e.Action, e.Target = actor, id, action, id
	if detail != nil {
		e.Detail = mustJSON(detail)
	}
	if err := s.o.Store.AppendAudit(ctx, e); err != nil {
		s.o.Log.Error("audit write failed", "action", action, "err", err)
	}
}

// HTML is the report page of a session, under the same rules as a link,
// for an operator to save as a file.
func (s *Service) HTML(ctx context.Context, id string) ([]byte, error) {
	ses, steps, _, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	rep := s.build(ses, steps)
	var b bytes.Buffer
	if err := Render(&b, rep); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (s *Service) build(ses *store.Session, steps []store.Step) *Report {
	rep := Build(ses, steps)
	rep.Generated = s.o.Now().UTC()
	if s.o.PublicURL != "" {
		rep.Dashboard = s.o.PublicURL + "/sessions/" + url.PathEscape(ses.ID)
	}
	return rep
}

// ServeHTTP serves GET /r/{token}: the report a link opens, or a page that
// says why it does not. Nothing it logs or audits holds the token.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	SetHeaders(w.Header())
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.page(w, http.StatusMethodNotAllowed, "Not allowed", "A report is only read.")
		return
	}
	gone := func(text string) { s.page(w, http.StatusNotFound, "This report is not available", text) }
	if s == nil || s.signer == nil {
		gone("This server does not serve reports.")
		return
	}
	c, err := s.signer.Parse(r.PathValue("token"), s.o.Now())
	switch {
	case errors.Is(err, ErrExpired):
		gone("The link expired on " + c.Expires.UTC().Format("2006-01-02") + ". Ask a maintainer of the repository for a new one.")
		return
	case err != nil:
		gone("The link is not valid: it may be incomplete. Check that it was copied whole.")
		return
	}
	select {
	case s.busy <- struct{}{}:
		defer func() { <-s.busy }()
	default:
		w.Header().Set("Retry-After", "5")
		s.page(w, http.StatusServiceUnavailable, "Busy", "Too many reports are being read right now. Try again in a few seconds.")
		return
	}
	ctx := r.Context()
	revs, err := s.revocations(ctx, c.Session)
	if err != nil {
		s.fail(w, c.Session, err)
		return
	}
	if revs != c.Revocations {
		gone("The link was revoked. Ask a maintainer of the repository for a new one.")
		return
	}
	ses, steps, _, err := s.load(ctx, c.Session)
	var refused *Refused
	switch {
	case errors.Is(err, store.ErrNotFound):
		gone("The session no longer exists.")
		return
	case errors.As(err, &refused):
		gone("Reports of this session are no longer shared.")
		return
	case err != nil:
		s.fail(w, c.Session, err)
		return
	}
	rep := s.build(ses, steps)
	rep.Expires = c.Expires
	var b bytes.Buffer
	if err := Render(&b, rep); err != nil {
		s.fail(w, c.Session, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(b.Bytes())
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (s *Service) page(w http.ResponseWriter, status int, title, text string) {
	w.WriteHeader(status)
	_ = RenderError(w, title, text)
}

func (s *Service) fail(w http.ResponseWriter, session string, err error) {
	s.o.Log.Error("report", "session", session, "err", err)
	s.page(w, http.StatusInternalServerError, "Something went wrong", "The report could not be made. Try again later.")
}
