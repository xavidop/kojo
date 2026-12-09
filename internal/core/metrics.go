package core

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
)

// Metrics are the factory's Prometheus metrics (design §9): sessions by
// status, critic pass rate and attempts per skill, tokens and cost, sandbox
// start-up time, pull requests opened and merged, what became of each pull
// request (the merge rate and the human-edit rate), and lessons learned.
type Metrics struct {
	sessions       *prometheus.CounterVec
	sessionSeconds *prometheus.HistogramVec
	sessionCost    *prometheus.CounterVec
	requests       *prometheus.CounterVec
	rejected       *prometheus.CounterVec
	critic         *prometheus.CounterVec
	attempts       *prometheus.HistogramVec
	tokens         *prometheus.CounterVec
	modelCost      *prometheus.CounterVec
	sandboxStart   *prometheus.HistogramVec
	prs            *prometheus.CounterVec
	merged         prometheus.Counter
	prOutcomes     *prometheus.CounterVec
	lessons        *prometheus.CounterVec
	proposals      *prometheus.CounterVec
	proposalEnds   *prometheus.CounterVec
	budgetWaits    *prometheus.CounterVec
	budgetStops    *prometheus.CounterVec
	configProps    *prometheus.CounterVec
	mcpCalls       *prometheus.CounterVec
	agentRuns      *prometheus.CounterVec
	agentSeconds   *prometheus.HistogramVec
	knowledgeFlags *prometheus.CounterVec
	curations      *prometheus.CounterVec
	knowledgeOps   *prometheus.CounterVec
	loginRefresh   *prometheus.CounterVec
}

// NewMetrics registers the metrics on reg. A nil reg keeps them unregistered
// (tests).
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		sessions: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_sessions_total",
			Help: "Sessions that ended, by status, surface and trigger."}, []string{"status", "surface", "trigger"}),
		sessionSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kojo_session_duration_seconds",
			Help: "Time from a session's start to its end.", Buckets: prometheus.ExponentialBuckets(15, 2, 12)}, []string{"status"}),
		sessionCost: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_session_cost_usd_total",
			Help: "Model cost of ended sessions, by repository."}, []string{"repo"}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_requests_total",
			Help: "Requests accepted into the queue, by surface and kind."}, []string{"surface", "kind"}),
		rejected: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_requests_rejected_total",
			Help: "Requests refused before queueing, by reason."}, []string{"reason"}),
		critic: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_critic_verdicts_total",
			Help: "Final goal critic verdicts per delegated skill run."}, []string{"skill", "passed"}),
		attempts: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kojo_skill_attempts",
			Help: "Attempts a skill run needed.", Buckets: []float64{1, 2, 3, 4, 5, 10}}, []string{"skill"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_model_tokens_total",
			Help: "Model tokens, by tier, model and direction."}, []string{"tier", "model", "direction"}),
		modelCost: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_model_cost_usd_total",
			Help: "Model cost, by tier and model."}, []string{"tier", "model"}),
		sandboxStart: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kojo_sandbox_startup_seconds",
			Help: "Time to create a sandbox until it accepts commands.", Buckets: prometheus.ExponentialBuckets(0.25, 2, 10)}, []string{"driver"}),
		prs: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_pull_requests_opened_total",
			Help: "Pull requests opened, by whether they are drafts."}, []string{"draft"}),
		merged: prometheus.NewCounter(prometheus.CounterOpts{Name: "kojo_pull_requests_merged_total",
			Help: "Pull requests merged by the merge policy."}),
		prOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_pull_requests_closed_total",
			Help: "Pull requests kōjō opened that were merged or closed without merging, by whoever did it, with whether a person pushed commits to them first. A pull request closed, reopened and then merged counts under both outcomes."},
			[]string{"repo", "skill", "outcome", "human_edited"}),
		lessons: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_lessons_learned_total",
			Help: "Lessons saved to team memory from maintainers' reviews of kōjō's pull requests."}, []string{"repo", "skill"}),
		proposals: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_skill_proposals_total",
			Help: "Proposals kōjō started for its own skills, by scope, skill and trigger (schedule or manual)."}, []string{"scope", "skill", "trigger"}),
		proposalEnds: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_skill_proposal_outcomes_total",
			Help: "What became of the proposals: ready (measured and left for a person), approved, rejected, did_not_hold_up, refused, nothing_to_propose or failed. A proposal counts under ready and again under what a person decided."},
			[]string{"scope", "skill", "outcome"}),
		budgetWaits: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_budget_waits_total",
			Help: "Times a session that had not started was put back in the queue for 10 minutes because a budget it counts against was spent, by whose budget it was (install, team, repo, skill, person) and its window (day, month)."},
			[]string{"limit", "window"}),
		budgetStops: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_budget_stops_total",
			Help: "Model calls refused because a budget was spent, by whose budget it was (session, install, team, repo, skill, person) and its window (session, day, month). A skill's limit stops only the subagent working on that skill; every other limit stops the session."},
			[]string{"limit", "window"}),
		configProps: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_config_proposals_total",
			Help: "Edits of a repository's settings kept in .factory/ that became pull requests, by object and outcome."},
			[]string{"object", "outcome"}),
		mcpCalls: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_mcp_calls_total",
			Help: "Calls of external MCP servers' tools, by server and outcome: ok, tool_error (the tool reported a failure), failed (no answer), refused (not listed for the server) or dry_run (answered without a server)."},
			[]string{"server", "outcome"}),
		agentRuns: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_agent_runs_total",
			Help: "Runs of a skill on a coding-agent CLI, by engine and outcome: ok, error, timeout, cancelled, step_limit, skill_limit, budget or unverified_tools."},
			[]string{"engine", "outcome"}),
		agentSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kojo_agent_run_seconds",
			Help: "Time a coding-agent CLI ran for one attempt of a skill, by engine.", Buckets: prometheus.ExponentialBuckets(5, 2, 12)},
			[]string{"engine"}),
		knowledgeFlags: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_knowledge_flags_total",
			Help: "Knowledge flags agents raised (flag_knowledge), by what the knowledge is (skill, memory, repository, source, other) and what is the matter with it (missing, wrong, outdated)."},
			[]string{"about", "kind"}),
		curations: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_knowledge_proposals_total",
			Help: "What became of the curator's proposals for team memory: ready (left for a person), nothing_to_propose, failed or expired, and what a person decided. A proposal counts under ready and again under how it ended; one approved through a pull request (knowledge in git) counts under approved and again when its pull request merges (applied, partly_applied) or closes (rejected)."},
			[]string{"outcome"}),
		knowledgeOps: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_knowledge_operations_total",
			Help: "Operations of the curator's proposals a person decided, by operation (merge, rewrite, retire, add, note, dismiss, for_people, file, remove_file) and decision: applied, or declined (not chosen, changed since the proposal was written, or in a rejected proposal). An operation that waits for a proposal's pull request counts when the pull request merges or closes."},
			[]string{"op", "decision"}),
		loginRefresh: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kojo_mcp_login_refresh_total",
			Help: "Refreshes of the stored logins of MCP servers, by server and outcome (ok, failed, lost)."}, []string{"server", "outcome"}),
	}
	if reg != nil {
		reg.MustRegister(m.sessions, m.sessionSeconds, m.sessionCost, m.requests, m.rejected, m.critic, m.attempts,
			m.tokens, m.modelCost, m.sandboxStart, m.prs, m.merged, m.prOutcomes, m.lessons, m.proposals, m.proposalEnds,
			m.budgetWaits, m.budgetStops, m.configProps, m.mcpCalls, m.agentRuns, m.agentSeconds, m.knowledgeFlags, m.curations,
			m.knowledgeOps, m.loginRefresh)
	}
	return m
}

// flagRaised counts a knowledge flag (flags.go).
func (m *Metrics) flagRaised(about, kind string) { m.knowledgeFlags.WithLabelValues(about, kind).Inc() }

// curationOutcome counts what became of a curator's proposal (curate.go).
func (m *Metrics) curationOutcome(outcome string) { m.curations.WithLabelValues(outcome).Inc() }

// curationOps counts an operation of a proposal a person decided, by what
// became of it: applied or declined (curate_apply.go).
func (m *Metrics) curationOps(op, decision string) {
	m.knowledgeOps.WithLabelValues(op, decision).Inc()
}

// configProposal counts a proposal of a repository's .factory/ setting:
// opened, updated or refused (ProposeFactoryChange), by object (and move).
func (m *Metrics) configProposal(object, outcome string) {
	m.configProps.WithLabelValues(object, outcome).Inc()
}

// mcpCall counts a call of an MCP server's tool (mcptools.go).
func (m *Metrics) mcpCall(server, outcome string) { m.mcpCalls.WithLabelValues(server, outcome).Inc() }

// LoginRefresh counts a refresh of an MCP server's stored login, by its
// outcome: ok, failed (nothing stored, or the provider refused for another
// reason than invalid_grant) or lost (the login needs a sign-in). It is the
// login resolver's OnRefresh. A nil Metrics counts nothing.
func (m *Metrics) LoginRefresh(server, outcome string) {
	if m == nil {
		return
	}
	m.loginRefresh.WithLabelValues(server, outcome).Inc()
}

// agentRun counts a coding-agent CLI's run and its duration (agentrun.go).
func (m *Metrics) agentRun(engine, outcome string, d time.Duration) {
	m.agentRuns.WithLabelValues(engine, outcome).Inc()
	m.agentSeconds.WithLabelValues(engine).Observe(d.Seconds())
}

func boolLabel(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func (m *Metrics) sessionDone(s *store.Session, status store.SessionStatus) {
	m.sessions.WithLabelValues(string(status), s.Surface, s.Trigger).Inc()
	if !s.StartedAt.IsZero() {
		m.sessionSeconds.WithLabelValues(string(status)).Observe(time.Since(s.StartedAt).Seconds())
	}
	if s.CostUSD > 0 {
		m.sessionCost.WithLabelValues(s.Repo).Add(s.CostUSD)
	}
}

func (m *Metrics) requestAccepted(surface, kind string) {
	m.requests.WithLabelValues(surface, kind).Inc()
}
func (m *Metrics) requestRejected(reason string) { m.rejected.WithLabelValues(reason).Inc() }

func (m *Metrics) skillDone(skill string, r *SkillResult) {
	m.critic.WithLabelValues(skill, boolLabel(r.Passed)).Inc()
	m.attempts.WithLabelValues(skill).Observe(float64(r.Attempts))
}

func (m *Metrics) modelCall(tier string, r *models.Response) {
	m.tokens.WithLabelValues(tier, r.Model, "input").Add(float64(r.TokensIn))
	m.tokens.WithLabelValues(tier, r.Model, "output").Add(float64(r.TokensOut))
	if r.CostUSD > 0 {
		m.modelCost.WithLabelValues(tier, r.Model).Add(r.CostUSD)
	}
}

func (m *Metrics) sandboxStarted(driver string, d time.Duration) {
	m.sandboxStart.WithLabelValues(driver).Observe(d.Seconds())
}
func (m *Metrics) prOpened(draft bool) { m.prs.WithLabelValues(boolLabel(draft)).Inc() }
func (m *Metrics) prMerged()           { m.merged.Inc() }

// prClosed counts the fate of a pull request kōjō opened. outcome is merged
// or closed. The merge rate of a skill is merged over all of them; its
// human-edit rate is the share of the merged ones with human_edited true.
func (m *Metrics) prClosed(repo, skill, outcome string, humanEdited bool) {
	m.prOutcomes.WithLabelValues(repo, skill, outcome, boolLabel(humanEdited)).Inc()
}

func (m *Metrics) lessonLearned(repo, skill string) { m.lessons.WithLabelValues(repo, skill).Inc() }

// proposalStarted counts a proposal kōjō began to write for one of its
// skills; proposalOutcome counts what became of one.
func (m *Metrics) proposalStarted(scope, skill, trigger string) {
	m.proposals.WithLabelValues(scope, skill, trigger).Inc()
}

func (m *Metrics) proposalOutcome(scope, skill, outcome string) {
	m.proposalEnds.WithLabelValues(scope, skill, outcome).Inc()
}

// budgetWait counts a session held in the queue by a spent budget;
// budgetStop a model call refused by one.
func (m *Metrics) budgetWait(h *BudgetHold) { m.budgetWaits.WithLabelValues(h.Scope, h.Window).Inc() }
func (m *Metrics) budgetStop(h *BudgetHold) { m.budgetStops.WithLabelValues(h.Scope, h.Window).Inc() }
