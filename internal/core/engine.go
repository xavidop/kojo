// Package core is the factory itself: the orchestrator that delegates to
// skill subagents, the goal critic that checks their work, the merge policy
// that decides what happens to a change, and the scheduler.
//
// The core holds every credential and never runs a repository command: all
// untrusted code runs in a sandbox, reached only through a sandbox.Driver.
// Pushes, pull requests and comments are made by the core through the
// forge's API.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// lease is how long a worker's claim on a session lasts without a heartbeat.
const lease = 2 * time.Minute

// Engine runs sessions.
type Engine struct {
	Store  store.Store
	Config *config.Manager
	Skills *skills.Resolver
	Models models.Gateway
	Driver sandbox.Driver
	// Forges and Chats are the configured surfaces, by name.
	Forges map[string]forge.Forge
	Chats  map[string]chat.Adapter
	// Trackers are the configured issue trackers, by name (tickets.go).
	Trackers map[string]tracker.Tracker
	// NamedCredentials are kojo.yaml's `credentials`, by name. They are
	// read only through the resolver logins() builds when Logins is nil;
	// with Logins set, its own copy is the one used. Values are never
	// logged.
	NamedCredentials map[string]config.NamedCredential
	// Logins resolves kojo.yaml's named credentials for whoever names
	// them (internal/mcplogin). Nil is a resolver of NamedCredentials,
	// Store, MCPPrivateHosts, Dev and PublicURL, built at each use.
	Logins *mcplogin.Resolver
	// Fixtures opens an eval fixture's repository by name. Nil outside evals.
	Fixtures func(name string) (fs.FS, error)
	// FixtureForge opens the forge an eval fixture seeds with issues, pull
	// requests and comments, by fixture name, and the repository on it they
	// belong to. The forge tools of an eval session read it. Nil outside
	// evals; forge.ErrNotFound for a fixture that seeds none.
	FixtureForge func(name string) (forge.Forge, forge.Repo, error)
	// FixtureMCP gives the canned answers an eval fixture gives the tools
	// of settings/mcp's servers, by fixture name: server, then tool. A dry
	// run never reaches a real server; a call the fixture gives no answer
	// is "not available in a dry run". Nil outside evals.
	FixtureMCP func(name string) (map[string]map[string]mcpclient.Canned, error)
	// MCPPrivateHosts are kojo.yaml's mcp.private_hosts: hosts a url MCP
	// server's address may resolve to a private address for.
	MCPPrivateHosts []string
	// Dev is kojo.yaml's dev: a url MCP server may then be http:// and at
	// any address.
	Dev bool
	// MCPDial connects to a url MCP server. Nil is mcpclient.DialURL;
	// tests replace it.
	MCPDial func(ctx context.Context, url string, o mcpclient.Options) (*mcpclient.Client, error)
	// Evals measures the proposals kōjō makes for its own skills. Without
	// one a proposal is left for review unmeasured.
	Evals Evaluator
	// Reports makes links to shareable session reports for pull request
	// descriptions. Without it they link the dashboard only.
	Reports ReportLinks

	// DefaultImage is the sandbox image of kits that name none.
	DefaultImage string
	// SandboxTTL bounds a sandbox's life.
	SandboxTTL time.Duration
	// PublicURL is the dashboard's address, for links in comments.
	PublicURL string
	// Workers is how many sessions run at once.
	Workers int
	// KeepSandboxes leaves sandboxes running after a session, for debugging.
	KeepSandboxes bool
	// TestAgentPath is a directory put first on PATH for a coding-agent
	// CLI's run, so tests can stand in for the CLIs. Only tests set it,
	// in code: nothing reads it from kojo.yaml, a flag or the
	// environment, and the scripts that run a CLI read no variable for it.
	TestAgentPath string
	// Reap removes sandboxes whose TTL has passed, when the driver can.
	Reap func(ctx context.Context) error

	Log     *slog.Logger
	Metrics *Metrics

	workerID string
	tracer   trace.Tracer
	once     sync.Once
	wake     chan struct{}

	healthOnce sync.Once
	health     sandbox.Health

	// improveNext is when the scheduler loop next runs the periodic check
	// of self-improvement; curateNext the curator's (curate.go).
	improveNext time.Time
	curateNext  time.Time
	// embedTimeout bounds the embedding of what an approval wrote; zero is
	// curateEmbedTimeout (curate_apply.go). Only tests set it.
	embedTimeout time.Duration
	// embedDims is how many dimensions the embedder's latest answer had, 0
	// before one (embed in curate_apply.go).
	embedDims atomic.Int64
	// endedWordTimeout bounds what kōjō says on the pull request of a proposal
	// that ended; zero is knowledgeEndedTimeout (curate_git.go). Only tests
	// set it.
	endedWordTimeout time.Duration

	// spent, spentSkills and spentPeople keep the month's older spend, by
	// repository, skill and person, for the monthly limits (limits.go).
	spent, spentSkills, spentPeople spendCache

	// alertMu makes the last look at an alert's bounds and its queueing
	// one step (alerts.go).
	alertMu sync.Mutex
	// campaignKick wakes the campaign feeder (RunCampaigns) when a
	// campaign session ends; kicked holds the campaigns to look at
	// (campaign_run.go).
	campaignKick chan struct{}
	kickMu       sync.Mutex
	kicked       map[string]bool

	// budgets holds the per-session budget of the settings/models
	// revisions campaign sessions pinned, by revision ID (revisions never
	// change), for the campaign feeder (campaign_run.go).
	budgetMu sync.Mutex
	budgets  map[string]float64

	// factoryPending is the open pull requests kōjō opened on each
	// repository's .factory/, kept a minute for FactoryState
	// (factoryconfig.go).
	factoryMu      sync.Mutex
	factoryPending map[string]pendingEntry

	// curations makes the decisions on one curator's proposal in this
	// process wait for each other; across processes the claim an approval
	// writes on the proposal does (curate_claim.go).
	curations store.IDLocks

	// clock is the time approval deadlines, and the sandbox creation times
	// that cap them, are measured in; nil means time.Now. Tests move it.
	clock func() time.Time
	// heartbeat is how often a running session's lock is renewed and its
	// cancellation looked for; zero means lease/4. Tests shorten it.
	heartbeat time.Duration
}

// dockerAvailable reports whether the driver's sandboxes can run their own
// Docker daemon. The driver is asked once.
func (e *Engine) dockerAvailable(ctx context.Context) bool {
	e.healthOnce.Do(func() {
		h, err := e.Driver.Health(ctx)
		if err != nil {
			e.Log.Warn("sandbox driver health", "err", err)
		}
		e.health = h
	})
	return e.health.Docker
}

// logins is the resolver of named credentials: Logins, or one built from
// the engine's fields when that is nil. It is built at each use, so a
// change to NamedCredentials is read.
func (e *Engine) logins() *mcplogin.Resolver {
	if e.Logins != nil {
		return e.Logins
	}
	return mcplogin.New(mcplogin.Deps{Credentials: e.NamedCredentials, Store: e.Store, PrivateHosts: e.MCPPrivateHosts,
		Dev: e.Dev, PublicURL: e.PublicURL, Log: e.Log})
}

func (e *Engine) init() {
	e.once.Do(func() {
		if e.Log == nil {
			e.Log = slog.Default()
		}
		if e.Metrics == nil {
			e.Metrics = NewMetrics(nil)
		}
		if e.Workers <= 0 {
			e.Workers = 4
		}
		if e.SandboxTTL <= 0 {
			e.SandboxTTL = 4 * time.Hour
		}
		host, _ := os.Hostname()
		e.workerID = fmt.Sprintf("%s-%d-%s", host, os.Getpid(), store.NewID("w")[2:10])
		e.tracer = otel.Tracer("github.com/xavidop/kojo/internal/core")
		e.wake = make(chan struct{}, 1)
		e.campaignKick = make(chan struct{}, 1)
	})
}

// Wake makes an idle worker look at the queue now instead of at its next
// poll. Surfaces call it after enqueueing.
func (e *Engine) Wake() {
	e.init()
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Run claims and runs sessions until ctx ends, then waits for the sessions
// in flight to checkpoint.
func (e *Engine) Run(ctx context.Context) error {
	e.init()
	var wg sync.WaitGroup
	for i := 0; i < e.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.worker(ctx)
		}()
	}
	wg.Wait()
	return ctx.Err()
}

func (e *Engine) worker(ctx context.Context) {
	poll := time.NewTicker(2 * time.Second)
	defer poll.Stop()
	for {
		ran, err := e.RunOne(ctx)
		if err != nil && ctx.Err() == nil {
			e.Log.Error("worker", "err", err)
		}
		// A session that ran into the end of ctx was released for another
		// worker to resume: claiming again would take it back and release
		// it at once, for as long as the store answers.
		if ctx.Err() != nil {
			return
		}
		if ran {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		case <-e.wake:
		}
	}
}

// RunOne claims one session, if there is one, and runs it to its next stop:
// done, failed, or waiting for a human. It reports whether it ran one.
func (e *Engine) RunOne(ctx context.Context) (bool, error) {
	e.init()
	// The caps of settings/limits are applied by the claim itself, so a
	// session over a cap is never started (limits.go).
	ses, err := e.Store.ClaimWithin(ctx, e.workerID, lease, e.limitsNow().caps())
	if err != nil || ses == nil {
		return false, err
	}
	e.runClaimed(ctx, ses)
	return true, nil
}

// runClaimed runs one claimed session, keeping its lock alive.
func (e *Engine) runClaimed(ctx context.Context, ses *store.Session) {
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Heartbeat: keeps the lock, and notices cancellation requests.
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		every := lease / 4
		if e.heartbeat > 0 {
			every = e.heartbeat
		}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-t.C:
				if err := e.Store.Heartbeat(sctx, ses.ID, e.workerID, lease); errors.Is(err, store.ErrConflict) {
					cancel(errLostLock)
					return
				}
				if cur, err := e.Store.GetSession(sctx, ses.ID); err == nil && cur.CancelRequested {
					cancel(errCancelled)
					return
				}
			}
		}
	}()

	// A new variable: the heartbeat goroutine is reading sctx.
	tctx, span := e.tracer.Start(sctx, "session", trace.WithAttributes(
		attribute.String("kojo.session", ses.ID), attribute.String("kojo.repo", ses.Repo),
		attribute.String("kojo.trigger", ses.Trigger)))
	r := &run{e: e, ses: ses, log: e.Log.With("session", ses.ID, "repo", ses.Repo)}
	status, runAfter := r.execute(tctx)
	span.SetAttributes(attribute.String("kojo.status", string(status)))
	span.End()
	cancel(nil)
	<-hbDone

	// The parent context may be ending (shutdown): the release must still
	// be written, or the session would wait out its lease.
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer rcancel()
	if err := e.Store.Release(rctx, ses.ID, e.workerID, status, runAfter); err != nil && !errors.Is(err, store.ErrConflict) {
		e.Log.Error("release session", "session", ses.ID, "err", err)
	}
	if status.Terminal() {
		e.Metrics.sessionDone(ses, status)
		// The session's status says it is over, so no message can be added
		// any more: the ones no model read are closed (messages.go).
		e.closeMessages(rctx, ses)
		// A campaign starts its next repository soon (campaign_run.go).
		e.campaignSessionEnded(ses)
	}
}

var (
	errLostLock  = errors.New("the session's lock was taken by another worker")
	errCancelled = errors.New("the session was cancelled")
	// errBudget stops a session that reached its spend cap.
	errBudget = errors.New("budget reached")
)

// run is one session being executed by this worker.
type run struct {
	e    *Engine
	ses  *store.Session
	log  *slog.Logger
	snap *config.Snapshot
	set  *skills.Set
	st   *state
	ws   *workspace
	// fixtureForge is the forge an eval fixture seeds, once a forge tool
	// opened it (toolForge).
	fixtureForge *openedForge
	// shared is the link to the session's shareable report this run's
	// pull request descriptions use (report.go).
	shared *reportLink
	// overSkills are the skills found over their spend limit while a plan
	// was considered for them (plan.go): their delegate stops without
	// running, so a limit raised in between never lets a writing skill run
	// without its plan. Not checkpointed.
	overSkills map[string]*BudgetHold
	// prDiff is the diff of the pull request the session works on, once
	// the judge read it (critic.go). It is not checkpointed.
	prDiff *prDiffRead
}

type prDiffRead struct {
	text string
	ok   bool
}

type openedForge struct {
	f    forge.Forge
	repo forge.Repo
}

// audit appends an audit entry for the session. The audit log is how every
// action is traced back to a session and an actor, so a failed write is
// logged loudly but does not stop the work.
func (r *run) audit(ctx context.Context, action, target string, detail any) {
	var d json.RawMessage
	if detail != nil {
		d, _ = json.Marshal(detail)
	}
	err := r.e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{
		Actor: "kojo", SessionID: r.ses.ID, Action: action, Target: target, Detail: d})
	if err != nil {
		r.log.Error("audit write failed", "action", action, "err", err)
	}
}

// step records the start of a step and returns a function that completes
// it. Steps are what session replay shows.
func (r *run) step(ctx context.Context, parent string, kind store.StepKind, name string, input any) (*store.Step, func(output any, err error)) {
	st := &store.Step{SessionID: r.ses.ID, ParentID: parent, Kind: kind, Name: name, Status: "running", StartedAt: time.Now().UTC()}
	if input != nil {
		st.Input, _ = json.Marshal(input)
	}
	wctx := context.WithoutCancel(ctx)
	if err := r.e.Store.AppendStep(wctx, st); err != nil {
		r.log.Error("record step", "err", err)
	}
	return st, func(output any, err error) {
		st.Status, st.EndedAt = "ok", time.Now().UTC()
		if output != nil {
			st.Output, _ = json.Marshal(output)
		}
		if err != nil {
			st.Status, st.Error = "failed", err.Error()
		}
		if st.ID == "" {
			return
		}
		if uerr := r.e.Store.UpdateStep(wctx, st); uerr != nil {
			r.log.Error("record step", "err", uerr)
		}
	}
}

// generate is the only way the session calls a model: it enforces the
// budgets first, records the turn as a step and adds its cost to the session.
func (r *run) generate(ctx context.Context, parent string, kind store.StepKind, req models.Request) (*models.Response, error) {
	if err := r.spendLimit(ctx, req.Purpose); err != nil {
		return nil, err
	}
	req.Settings, req.SessionID = r.snap.Models, r.ses.ID
	st, done := r.step(ctx, parent, kind, req.Purpose, map[string]any{"tier": req.Tier, "messages": len(req.Messages)})
	resp, err := r.e.Models.Generate(ctx, req)
	if err != nil {
		done(nil, err)
		return nil, err
	}
	st.Model, st.TokensIn, st.TokensOut, st.CostUSD = resp.Model, resp.TokensIn, resp.TokensOut, resp.CostUSD
	done(map[string]any{"text": resp.Message.Text, "tool_calls": resp.Message.ToolCalls}, nil)
	r.ses.CostUSD += resp.CostUSD
	r.ses.TokensIn += resp.TokensIn
	r.ses.TokensOut += resp.TokensOut
	r.e.Metrics.modelCall(req.Tier, resp)
	return resp, nil
}

// spendLimit is what a model call for purpose meets before it is made: the
// session's own budget, then the install's day and month, the team's, the
// repository's, the skill's the call is made for, and the person's limits.
// A skill's limit stops only the subagent working on it (skillLimitError);
// any other wraps errBudget, which stops the session. A coding-agent CLI's
// run meets it before it starts and after each turn (agentrun.go).
func (r *run) spendLimit(ctx context.Context, purpose string) error {
	b := r.snap.Models.Budgets
	if b.PerSessionUSD > 0 && r.ses.CostUSD >= b.PerSessionUSD {
		r.e.Metrics.budgetStop(&BudgetHold{Scope: "session", Window: "session"})
		return fmt.Errorf("%w: the session spent $%.2f of its $%.2f cap", errBudget, r.ses.CostUSD, b.PerSessionUSD)
	}
	sub := subject{repo: r.ses.Repo, person: r.ses.Person}
	if countsSkills(r.ses.Request) {
		sub.skill = store.SkillOfPurpose(purpose)
	}
	h, err := r.e.overBudget(ctx, b, sub)
	if err != nil {
		return err
	}
	if h == nil {
		return nil
	}
	r.e.Metrics.budgetStop(h)
	if h.Scope == "skill" {
		return &skillLimitError{hold: h}
	}
	return fmt.Errorf("%w: %s", errBudget, h)
}

// save writes the session with its checkpoint. It is called after every
// completed step of the orchestrator, so a restart resumes from there.
func (r *run) save(ctx context.Context) {
	if err := r.saved(ctx); err != nil {
		r.log.Error("checkpoint session", "err", err)
	}
}

// saved is save for a step that must not go ahead unless the checkpoint is
// written: it returns the store's error, and logs nothing.
func (r *run) saved(ctx context.Context) error {
	if r.st != nil {
		r.ses.Checkpoint, _ = json.Marshal(r.st)
		r.ses.Sandboxes = r.st.sandboxIDs()
	}
	return r.e.Store.UpdateSession(context.WithoutCancel(ctx), r.ses)
}
