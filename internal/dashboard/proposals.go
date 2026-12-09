package dashboard

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// Proposals are the changes kōjō proposes to its own skills
// (internal/core/improve.go). Starting, reading and rejecting one are
// ordinary API calls. Approving one is activating its draft, which goes
// through the same gate as any draft and, on top of it, only a person signed
// in to the dashboard may do: no API token, so no script, MCP client or
// automation acting for someone.

// skillProposalDecision is what only a person may do with a skill
// proposal, in requirePerson's words.
const skillProposalDecision = "approve a change kōjō proposed to its own skills"

// requirePerson refuses an API token. what names what only a person may
// do, and the refusal says it.
func requirePerson(id *Identity, what string) error {
	if id.Token {
		return fmt.Errorf("%w: only a person signed in to the dashboard can %s; an API token cannot", errForbidden, what)
	}
	return nil
}

// listProposals lists proposals, newest first. The listing leaves out the
// files; GET /proposals/{id} has them.
func (s *Server) listProposals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	list, err := s.d.Store.ListProposals(r.Context(), store.ProposalFilter{Scope: q.Get("scope"), Skill: q.Get("skill"),
		Open: q.Get("open") == "true", Limit: min(intParam(r, "limit", 100), 500)})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if list == nil {
		list = []store.Proposal{}
	}
	for i := range list {
		list[i].Files, list[i].BaseFiles = nil, nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposals": list})
}

// startProposal asks kōjō to propose a change to one skill of one scope now,
// instead of waiting for the periodic check. It is refused when
// self-improvement is off for the skill, when there is not enough evidence,
// and while the skill has an open proposal.
func (s *Server) startProposal(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Scope string `json:"scope"`
		Skill string `json:"skill"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Scope == "" {
		in.Scope = store.ScopeOrg
	}
	if !validScope(in.Scope) || in.Skill == "" {
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>, and skill is required"))
		return
	}
	id := identity(r)
	surface := "dashboard"
	if id.Token {
		surface = "cli"
	}
	if v := r.Header.Get("X-Kojo-Surface"); v == "mcp" || v == "cli" {
		surface = v
	}
	p, ses, err := s.d.Engine.StartImprovement(r.Context(), in.Scope, in.Skill, surface, store.Actor{ID: id.Actor(), Email: id.Email})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"proposal": p, "session": ses})
}

// getProposal returns a proposal with what a person needs to decide on it:
// its draft, the version in use now, what the draft widens and loosens
// against that version (computed again, not taken from the proposal), and
// the eval of the draft next to the eval of the version in use.
func (s *Server) getProposal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.d.Store.GetProposal(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	res := map[string]any{"proposal": p}
	files := p.Files
	var d *store.SkillDraft
	if p.DraftID != "" {
		if d, err = s.d.Store.GetDraft(ctx, p.DraftID); err == nil {
			res["draft"] = d
			files = d.Files
		}
	}
	repo := strings.TrimPrefix(p.Scope, "repo:")
	if p.Scope == store.ScopeOrg {
		repo = ""
	}
	if set, err := s.d.Skills.Resolve(ctx, repo, s.d.Config.Snapshot(repo)); err == nil {
		if cur, ok := set.Skills[p.Skill]; ok {
			res["active"] = map[string]any{"layer": cur.Layer, "revision": cur.Revision, "sha": cur.SHA, "files": cur.Files}
		}
	}
	if store.ProposalOpen(p.Status) && len(files) > 0 {
		if change, err := s.d.Engine.CompareWithInUse(ctx, p.Scope, p.Skill, files); err == nil {
			res["change"] = change
		}
	}
	// The draft's latest eval is the one that counts: after an edit it is
	// not the eval the proposal was measured with.
	evalID := p.EvalRunID
	if d != nil && d.EvalRunID != "" {
		evalID = d.EvalRunID
	}
	if evalID != "" {
		if run, err := s.d.Store.GetEvalRun(ctx, evalID); err == nil {
			res["eval"] = run
		}
	}
	if p.BaselineRunID != "" {
		if run, err := s.d.Store.GetEvalRun(ctx, p.BaselineRunID); err == nil {
			res["baseline"] = run
		}
	}
	res["has_fixtures"] = s.d.Eval != nil && s.d.Eval.HasFixtures(p.Skill)
	accepted := false
	if d != nil {
		for _, sid := range d.Tests {
			if ses, err := s.d.Store.GetSession(ctx, sid); err == nil && ses.Status == store.SessionSucceeded && ses.Result != nil && ses.Result.Passed {
				accepted = true
			}
		}
	}
	res["accepted_test"] = accepted
	writeJSON(w, http.StatusOK, res)
}

// approveProposal activates a ready proposal's draft. It is the draft
// activation, with its gate, for a person only.
func (s *Server) approveProposal(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Message string `json:"message"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	ctx := r.Context()
	if err := requirePerson(identity(r), skillProposalDecision); err != nil {
		s.fail(w, r, err)
		return
	}
	p, err := s.d.Store.GetProposal(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if p.DraftID == "" {
		s.fail(w, r, bad("the proposal is "+strings.ReplaceAll(p.Status, "_", " ")+": it has no draft to approve"))
		return
	}
	d, err := s.d.Store.GetDraft(ctx, p.DraftID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.activate(w, r, d, in.Message)
}

// rejectProposal closes a proposal a person turned down. The reason is kept:
// the next proposal for the skill is told it, and the same change is not
// proposed again.
func (s *Server) rejectProposal(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	p, err := s.d.Engine.RejectProposal(r.Context(), r.PathValue("id"), identity(r).Actor(), in.Reason)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// proposalGate is the part of activation that applies to a proposal's draft
// only. It returns the proposal, or an error that refuses the activation.
func (s *Server) proposalGate(r *http.Request, d *store.SkillDraft, secondReviewer bool) (*store.Proposal, error) {
	id := identity(r)
	if err := requirePerson(id, skillProposalDecision); err != nil {
		return nil, err
	}
	p, err := s.d.Store.GetProposal(r.Context(), d.ProposalID)
	if err != nil {
		return nil, err
	}
	if p.Status != store.ProposalReady || p.DraftID != d.ID {
		return nil, bad("the proposal is " + strings.ReplaceAll(p.Status, "_", " ") + ": only a proposal that is ready can be approved")
	}
	// kōjō wrote the proposal, so whoever approves it is its second pair
	// of eyes, unless they changed it themselves, last or before.
	if secondReviewer && (p.EditedBy == id.Actor() || slices.Contains(p.Editors, id.Actor())) {
		return nil, bad("the activation policy needs a second reviewer: you edited this proposal, so someone else must approve it")
	}
	// The skill in use may have changed since the proposal was written: it
	// is compared again, and one that would now widen the skill is refused.
	change, err := s.d.Engine.CompareWithInUse(r.Context(), d.Scope, d.Name, d.Files)
	if err != nil {
		return nil, err
	}
	if len(change.Widens) > 0 {
		return nil, bad("the proposal would widen the skill as it is in use now: " + strings.Join(change.Widens, "; "))
	}
	return p, nil
}

// proposalDraftEdit checks an edit of a proposal's draft: the proposal must
// be ready, and the edited files may not widen the skill. It returns what
// they change, for the proposal's record.
func (s *Server) proposalDraftEdit(r *http.Request, d *store.SkillDraft, files map[string]string) (core.SkillChange, error) {
	p, err := s.d.Store.GetProposal(r.Context(), d.ProposalID)
	if err != nil {
		return core.SkillChange{}, err
	}
	if p.Status != store.ProposalReady {
		return core.SkillChange{}, bad("the proposal is " + strings.ReplaceAll(p.Status, "_", " ") + ": its draft can be edited once it is ready")
	}
	change, err := s.d.Engine.CompareWithInUse(r.Context(), d.Scope, d.Name, files)
	if err != nil {
		return core.SkillChange{}, err
	}
	if len(change.Widens) > 0 {
		return core.SkillChange{}, bad("a proposal may not widen the skill: " + strings.Join(change.Widens, "; "))
	}
	return change, nil
}
