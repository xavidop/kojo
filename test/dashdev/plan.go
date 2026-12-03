package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// seedPlan adds a session that wrote a plan before changing code and waits
// for the go-ahead: the plan was revised once at a maintainer's request.
// Its checkpoint is in the plan phase and its approval is pending, so the
// Approve and Decline buttons work against the demo server.
func seedPlan(ctx context.Context, st store.Store, cfg *config.Manager, repo string) error {
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjPlan, config.PlanSettings{Mode: config.PlanSkills, Skills: []string{"build-feature"}},
		"dev@localhost", "plan before build-feature"); err != nil {
		return err
	}
	ses, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: repo, Number: 426,
		Title: "Rate-limit the public search endpoint", Text: "@kojo rate-limit GET /search per API key",
		Actor: store.Actor{ID: "ana", Trusted: true}})
	if err != nil {
		return err
	}
	if claimed, err := st.Claim(ctx, "dashdev", time.Hour); err != nil || claimed == nil || claimed.ID != ses.ID {
		return fmt.Errorf("claim the plan's demo session: %v", err)
	}
	start := time.Now().Add(-14 * time.Minute)
	asked := time.Now().Add(-3 * time.Minute)
	plan := &store.Plan{
		Skill: "build-feature", Task: "Add a per-API-key rate limit to GET /search (issue #426).",
		Why: "settings/plan asks for a plan before build-feature",
		Approach: "Search requests go through `internal/http/router.go`, which already resolves the API key in `authMiddleware`. " +
			"Add a token-bucket limiter keyed by API key in a new `internal/ratelimit` package, wire it into the search route only, " +
			"and answer `429 Too Many Requests` with a `Retry-After` header when a key is out of tokens.\n\n" +
			"The limit is read from a new `search.rate_limit` setting (default 10 requests per second, burst 20). " +
			"Per your comment, the limiter keeps its buckets in memory per replica for now; a shared store is a later change.",
		Files: []string{"internal/ratelimit/bucket.go", "internal/ratelimit/bucket_test.go", "internal/http/router.go",
			"internal/http/search_test.go", "internal/config/config.go", "docs/api/search.md"},
		Risks: []string{"Each replica counts on its own, so the effective limit is the limit times the number of replicas.",
			"Clients that retry at once on 429 could make bursts worse; Retry-After tells them how long to wait."},
		Tests:    []string{"Unit tests of the bucket: refill, burst, one bucket per key.", "A handler test that the 21st request in a burst gets 429 with Retry-After.", "go test ./..."},
		NotDoing: []string{"No limit on other endpoints.", "No shared store for the buckets (Redis) in this change."},
		Estimate: &store.PlanEstimate{TypicalUSD: 2.85, Samples: 7, CapUSD: 10},
		Revision: 1, MaxRevisions: 3, CostUSD: 0.38, Status: store.PlanPending,
		Deadline: asked.Add(2 * time.Hour), URL: "https://github.com/acme/api/issues/426#issuecomment-2311", CreatedAt: asked,
	}
	ap := &store.Approval{SessionID: ses.ID, Kind: "plan", Title: "Go ahead with this revised plan (revision 1)?", Deadline: plan.Deadline, CreatedAt: asked}
	if err := st.PutApproval(ctx, ap); err != nil {
		return err
	}
	plan.ApprovalID = ap.ID
	ses.Status, ses.StartedAt, ses.Revisions = store.SessionRunning, start, cfg.Snapshot(repo).Revisions
	ses.CostUSD, ses.TokensIn, ses.TokensOut = 0.46, 81000, 4100
	ses.Result = &store.SessionResult{Plan: plan}
	ses.Checkpoint, _ = json.Marshal(map[string]any{"phase": "plan", "plan": map[string]any{"current": plan}})
	if err := st.UpdateSession(ctx, ses); err != nil {
		return err
	}
	step := func(parent string, kind store.StepKind, name string, in, out any, at time.Time, cost float64) string {
		s := &store.Step{SessionID: ses.ID, ParentID: parent, Kind: kind, Name: name, Status: "ok", Input: raw(in), Output: raw(out),
			StartedAt: at, EndedAt: at.Add(15 * time.Second), CostUSD: cost}
		if cost > 0 {
			s.Model, s.TokensIn, s.TokensOut = "anthropic/claude-opus-5-5", int64(cost*150000), int64(cost*8000)
		}
		_ = st.AppendStep(ctx, s)
		return s.ID
	}
	step("", store.StepOrchestrator, "orchestrator", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"text": "A feature: build-feature.", "tool_calls": []map[string]any{{"name": "delegate",
			"input": map[string]string{"skill": "build-feature", "task": plan.Task}}}}, start, 0.08)
	first := step("", store.StepPlan, "plan for build-feature", map[string]any{"skill": "build-feature", "why": plan.Why, "revision": 0},
		map[string]any{"status": "pending"}, start.Add(30*time.Second), 0)
	step(first, store.StepModel, "plan:build-feature", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"tool_calls": []map[string]any{{"name": "read_file", "input": map[string]string{"path": "internal/http/router.go"}}}}, start.Add(35*time.Second), 0.11)
	step(first, store.StepTool, "read_file", map[string]string{"path": "internal/http/router.go"}, map[string]any{"lines": 212}, start.Add(50*time.Second), 0)
	step(first, store.StepModel, "plan:build-feature", map[string]any{"tier": "strong", "messages": 3},
		map[string]any{"tool_calls": []map[string]any{{"name": "submit_plan"}}}, start.Add(60*time.Second), 0.09)
	step("", store.StepSurface, "comment", map[string]any{"number": 426}, map[string]any{"url": "https://github.com/acme/api/issues/426#issuecomment-2297"}, start.Add(80*time.Second), 0)

	// The maintainer asked for a change, which the revised plan answers.
	at := asked.Add(-6 * time.Minute)
	msg := &store.SessionMessage{SessionID: ses.ID, Surface: "github", Author: store.Actor{ID: "ana", Trusted: true}, Number: 426,
		URL: "https://github.com/acme/api/issues/426#issuecomment-2304", Text: "@kojo keep the buckets in memory for now, no Redis in this change."}
	if err := st.AddSessionMessage(ctx, msg, 20); err != nil {
		return err
	}
	if _, err := st.MarkSessionMessages(ctx, ses.ID, []string{msg.ID}, store.MessageDelivered, "planner"); err != nil {
		return err
	}
	second := step("", store.StepPlan, "plan for build-feature", map[string]any{"skill": "build-feature", "why": plan.Why, "revision": 1},
		plan, at.Add(time.Minute), 0)
	step(second, store.StepMessage, "message from ana", map[string]any{"seq": msg.Seq, "surface": "github", "author": "ana", "text": msg.Text, "url": msg.URL, "sent_at": at},
		map[string]any{"delivered_to": "planner"}, at.Add(time.Minute), 0)
	step(second, store.StepModel, "plan:build-feature", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"tool_calls": []map[string]any{{"name": "submit_plan"}}}, at.Add(80*time.Second), 0.18)
	step("", store.StepSurface, "comment", map[string]any{"number": 426}, map[string]any{"url": plan.URL}, asked, 0)
	_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "session.start", Target: repo, At: start})
	_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "plan.ask", Target: ap.ID, At: asked,
		Detail: raw(map[string]any{"skill": "build-feature", "revision": 1, "deadline": plan.Deadline})})
	// It waits until someone answers, or until the deadline.
	return st.Release(ctx, ses.ID, "dashdev", store.SessionWaiting, plan.Deadline)
}
