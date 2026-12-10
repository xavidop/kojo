package dashboard

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/report"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

//go:embed all:web
var webFS embed.FS

// Evaluator runs skill evals. internal/eval implements it.
type Evaluator interface {
	// Start begins an eval of a skill (or of a draft of it) and returns the
	// run's ID at once; the run continues in the background.
	Start(ctx context.Context, skill, draftID, author string) (string, error)
	// HasFixtures reports whether the skill has eval fixtures at all.
	HasFixtures(skill string) bool
}

// EngineEvaluator is an Evaluator that can run the cases on an engine
// other than the configured one.
type EngineEvaluator interface {
	StartOn(ctx context.Context, skill, draftID, author, engine string) (string, error)
}

// DoctorFunc runs the doctor checks and returns its report. skipProbe leaves
// out the check that creates a test sandbox.
type DoctorFunc func(ctx context.Context, skipProbe bool) any

// Deps is everything the dashboard needs.
type Deps struct {
	Boot    *config.Boot
	Store   store.Store
	Config  *config.Manager
	Skills  *skills.Resolver
	Engine  *core.Engine
	Models  models.Gateway
	Forges  map[string]forge.Forge
	Eval    Evaluator
	History HistoryEvaluator
	Doctor  DoctorFunc
	Schemas map[string]json.RawMessage
	Log     *slog.Logger
	Version string
	// Reports serves shareable session reports. Nil builds one from the
	// rest of the deps.
	Reports *report.Service
	// Logins resolves named credentials and MCP servers' logins: the
	// engine's resolver in a running server, so that sessions, doctor and
	// the dashboard share one. Nil builds one from Boot and Store
	// (mcplogin.FromBoot).
	Logins *mcplogin.Resolver
}

// Server is the dashboard: the web UI and the JSON API under /api/v1.
type Server struct {
	d       Deps
	auth    *auth
	mux     *http.ServeMux
	table   []Route
	reports *report.Service
	// verdicts keeps doctor's verdict of each engine entry for a minute.
	verdicts verdictCache
}

// Route is a pattern the dashboard serves and the role it needs. Role is
// empty for a route that is public by design: sign-in, the sign-in probe, a
// report link (its token is the key), the API's 404 and the web UI.
type Route struct {
	Pattern string
	Role    string
}

// Routes lists every pattern the dashboard serves, in the order they were
// registered, so a test can walk each one as every role.
func (s *Server) Routes() []Route { return slices.Clone(s.table) }

// handle registers a pattern. Every route goes through here, so Routes is
// the whole router.
func (s *Server) handle(pattern, role string, h http.Handler) {
	s.mux.Handle(pattern, h)
	s.table = append(s.table, Route{Pattern: pattern, Role: role})
}

// New builds the dashboard. It contacts the OIDC issuer when one is
// configured.
func New(ctx context.Context, d Deps) (*Server, error) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Logins == nil {
		logins, err := mcplogin.FromBoot(d.Boot, d.Store, d.Log)
		if err != nil {
			return nil, err
		}
		d.Logins = logins
	}
	s := &Server{d: d, mux: http.NewServeMux(), reports: d.Reports}
	if s.reports == nil {
		s.reports = newReports(d)
	}
	a, err := newAuth(ctx, s)
	if err != nil {
		return nil, err
	}
	s.auth = a
	s.routes()
	return s, nil
}

// Handler serves the UI and the API.
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	viewer, editor, operator, admin := config.RoleViewer, config.RoleSkillEdit, config.RoleOperator, config.RoleAdmin
	api := func(method, path, role string, h http.HandlerFunc) {
		s.handle(method+" /api/v1"+path, role, s.auth.require(role, h))
	}
	public := func(pattern string, h http.HandlerFunc) { s.handle(pattern, "", h) }

	public("GET /auth/login", s.auth.login)
	public("GET /auth/callback", s.auth.callback)
	public("GET /auth/logout", s.auth.logout)
	public("GET /api/v1/auth", s.authInfo)
	// An admin's OAuth sign-in to an MCP server (mcplogins.go): the
	// authorization server sends the browser back to the callback, and
	// reads kōjō's client ID metadata document.
	public("GET /mcp/oauth/callback", s.mcpCallback)
	public("GET /mcp/oauth/client.json", s.mcpClientDocument)

	api("GET", "/me", viewer, s.me)
	api("GET", "/stats", viewer, s.stats)
	api("GET", "/limits", viewer, s.limits)
	api("GET", "/agents", operator, s.agents)
	api("GET", "/mcp/servers", admin, s.mcpServers)
	api("POST", "/mcp/logins/connect", admin, s.connectMCP)
	api("GET", "/mcp/logins", admin, s.mcpLogins)
	api("DELETE", "/mcp/logins", admin, s.logoutMCP)
	api("GET", "/credentials", admin, s.credentials)

	api("GET", "/sessions", viewer, s.listSessions)
	api("POST", "/sessions", operator, s.createSession)
	api("GET", "/sessions/{id}", viewer, s.getSession)
	api("GET", "/sessions/{id}/steps", viewer, s.listSteps)
	api("POST", "/sessions/{id}/cancel", operator, s.cancelSession)
	api("GET", "/sessions/{id}/messages", viewer, s.listMessages)
	api("POST", "/sessions/{id}/messages", operator, s.sendMessage)
	// Shareable reports: a read-only page of a session, opened by link
	// without signing in (reports.go, internal/report).
	api("GET", "/sessions/{id}/report", operator, s.sessionReport)
	api("POST", "/sessions/{id}/report", operator, s.shareReport)
	api("DELETE", "/sessions/{id}/report", admin, s.revokeReport)
	api("POST", "/sessions/{id}/plan/approve", operator, s.approvePlan)
	api("POST", "/sessions/{id}/plan/decline", operator, s.declinePlan)

	// Campaigns: one task across many repositories (campaigns.go).
	api("GET", "/campaigns", viewer, s.listCampaigns)
	api("POST", "/campaigns", operator, s.createCampaign)
	api("GET", "/campaigns/{id}", viewer, s.getCampaign)
	api("POST", "/campaigns/{id}/confirm", operator, s.confirmCampaign)
	api("POST", "/campaigns/{id}/continue", operator, s.continueCampaign)
	api("POST", "/campaigns/{id}/cancel", operator, s.cancelCampaign)
	api("POST", "/campaigns/{id}/retry", operator, s.retryCampaign)

	api("GET", "/skills", viewer, s.listSkills)
	api("GET", "/skills/{name}", viewer, s.getSkill)
	api("DELETE", "/skills/{name}", operator, s.deleteSkill)
	api("POST", "/skills/validate", viewer, s.validateSkill)
	api("GET", "/tools", viewer, s.listTools)
	api("GET", "/schemas", viewer, s.listSchemas)
	api("GET", "/schemas/{name}", viewer, s.getSchema)

	api("GET", "/drafts", viewer, s.listDrafts)
	api("POST", "/drafts", editor, s.createDraft)
	api("GET", "/drafts/{id}", viewer, s.getDraft)
	api("PUT", "/drafts/{id}", editor, s.updateDraft)
	api("DELETE", "/drafts/{id}", editor, s.deleteDraft)
	api("POST", "/drafts/{id}/test", editor, s.testDraft)
	api("POST", "/drafts/{id}/eval", editor, s.evalDraft)
	api("POST", "/drafts/{id}/activate", operator, s.activateDraft)

	// Changes kōjō proposes to its own skills. Approving one needs a person,
	// not a token (proposals.go).
	api("GET", "/proposals", viewer, s.listProposals)
	api("POST", "/proposals", operator, s.startProposal)
	api("GET", "/proposals/{id}", viewer, s.getProposal)
	api("POST", "/proposals/{id}/approve", operator, s.approveProposal)
	api("POST", "/proposals/{id}/reject", operator, s.rejectProposal)

	// Team knowledge: flags skill runs raised, and the curator's proposals
	// to change team memory. Approving or rejecting one needs a person, not
	// a token (knowledge.go).
	api("GET", "/knowledge/flags", viewer, s.listFlags)
	api("POST", "/knowledge/flags/{id}/dismiss", operator, s.dismissFlag)
	api("GET", "/knowledge/proposals", viewer, s.listCurations)
	api("GET", "/knowledge/proposals/{id}", viewer, s.getCuration)
	api("POST", "/knowledge/proposals/{id}/approve", operator, s.approveCuration)
	api("POST", "/knowledge/proposals/{id}/reject", operator, s.rejectCuration)
	api("POST", "/knowledge/curate", operator, s.startCuration)

	api("GET", "/config", viewer, s.listConfig)
	api("GET", "/config/object", viewer, s.getConfig)
	api("PUT", "/config/object", operator, s.putConfig) // the object decides the role
	api("GET", "/config/export", admin, s.exportConfig)
	api("POST", "/config/apply", admin, s.applyConfig)
	api("GET", "/revisions", viewer, s.listRevisions)
	api("GET", "/revisions/{id}", viewer, s.getRevision)
	api("POST", "/revisions/{id}/activate", operator, s.activateRevision)

	api("GET", "/schedules", viewer, s.listSchedules)
	api("POST", "/schedules/parse", operator, s.parseSchedule)
	api("GET", "/repos", viewer, s.listRepos)
	// POST /repos/<forge/owner/name>/factory: a repository ID has slashes.
	api("POST", "/repos/{path...}", admin, s.moveToFactory)

	api("GET", "/audit", viewer, s.listAudit)
	api("GET", "/audit/export", operator, s.exportAudit)
	api("GET", "/evals", viewer, s.listEvals)
	api("POST", "/evals", editor, s.startEval)
	api("GET", "/evals/{id}", viewer, s.getEval)
	// Evals from a repository's history run live models once confirmed.
	api("POST", "/evals/history", operator, s.startHistoryEval)
	api("POST", "/evals/{id}/confirm", operator, s.confirmHistoryEval)
	// Memory: the handlers decide by whose memory it is. Team memory is
	// changed by operators; a personal memory by its owner, or an admin.
	api("GET", "/memory", viewer, s.listMemory)
	api("POST", "/memory", viewer, s.addMemory)
	api("DELETE", "/memory", viewer, s.eraseMemory)
	api("DELETE", "/memory/{id}", viewer, s.deleteMemory)
	api("POST", "/memory/{id}/restore", operator, s.restoreMemory)
	api("GET", "/users", admin, s.listUsers)
	api("GET", "/doctor", operator, s.doctor)

	public("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such API endpoint")
	})
	// A report link: no sign-in, the token is the key.
	s.handle("GET /r/{token}", "", s.reports)
	s.handle("/", "", s.ui())
}

// ui serves the embedded single-page app: real files as they are, every
// other path as index.html so client-side routes survive a reload.
func (s *Server) ui() http.Handler {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	files := http.FileServerFS(sub)
	// The UI is embedded, so it changes only with the binary: one ETag for
	// the build lets a browser revalidate every module with a 304 instead of
	// fetching it again, and never mix modules of two builds.
	etag := `"` + buildID(sub) + `"`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("ETag", etag)
		if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		if f, err := sub.Open(p); err == nil {
			st, serr := f.Stat()
			_ = f.Close()
			if serr == nil && !st.IsDir() {
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=3600")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
				files.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-cache")
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/"
		files.ServeHTTP(w, r2)
	})
}

// buildID hashes the embedded UI.
func buildID(fsys fs.FS) string {
	h := sha256.New()
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, err := fs.ReadFile(fsys, p); err == nil {
			_, _ = io.WriteString(h, p)
			_, _ = h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// fail maps an error to a status: not found, conflict, rejected input, or a
// server error whose detail goes to the log, not to the client.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var bad *badRequest
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "it changed since you loaded it: reload and try again")
	case errors.Is(err, errForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, core.ErrRejected), errors.As(err, &bad):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, core.ErrFactoryUnparsable):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, core.ErrFactoryConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, core.ErrFactoryUnavailable):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		s.d.Log.Error("api", "method", r.Method, "path", r.URL.Path, "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

type badRequest struct{ msg string }

func (b *badRequest) Error() string { return b.msg }

func bad(msg string) error { return &badRequest{msg: msg} }

// decode reads a JSON body of at most 4 MiB, refusing unknown fields.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return bad("invalid JSON body: " + err.Error())
	}
	return nil
}

func intParam(r *http.Request, name string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func timeParam(r *http.Request, name string) time.Time {
	t, _ := time.Parse(time.RFC3339, r.URL.Query().Get(name))
	return t
}

func (s *Server) audit(r *http.Request, action, target string, detail any) {
	var d json.RawMessage
	if detail != nil {
		d, _ = json.Marshal(detail)
	}
	if err := s.d.Store.AppendAudit(r.Context(), store.AuditEntry{Actor: identity(r).Actor(), Action: action, Target: target, Detail: d}); err != nil {
		s.d.Log.Error("audit write failed", "action", action, "err", err)
	}
}

func (s *Server) authInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"oidc":       s.auth.oauth != nil,
		"dev":        s.d.Boot.Dev,
		"signed_in":  s.auth.identify(r) != nil,
		"login_url":  "/auth/login",
		"logout_url": "/auth/logout",
		"version":    s.d.Version,
	})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"identity": identity(r), "version": s.d.Version, "dev": s.d.Boot.Dev,
		"forges": s.d.Boot.ForgeNames(), "sandbox_driver": s.d.Boot.Sandbox.Driver, "models_mode": s.d.Models.Mode()})
}
