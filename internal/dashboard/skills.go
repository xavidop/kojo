package dashboard

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

type skillView struct {
	*skills.Skill
	Tier         string `json:"tier"`
	NeedsSandbox bool   `json:"needs_sandbox"`
	Writes       bool   `json:"writes"`
}

func view(sk *skills.Skill) skillView {
	return skillView{Skill: sk, Tier: sk.Tier(), NeedsSandbox: sk.NeedsSandbox(), Writes: sk.Writes()}
}

// listSkills shows the skills a repository (or the org) resolves to, each
// with the layer it comes from and the layers it overrides.
func (s *Server) listSkills(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	snap := s.d.Config.Snapshot(repo)
	set, err := s.d.Skills.Resolve(r.Context(), repo, snap)
	if err != nil {
		s.fail(w, r, bad(err.Error()))
		return
	}
	out := make([]skillView, 0, len(set.Skills))
	for _, name := range set.Names() {
		v := view(set.Skills[name])
		c := *v.Skill
		c.Files, c.Instructions = nil, "" // the listing is light
		v.Skill = &c
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": out, "problems": set.Problems, "repo_sha": set.RepoSHA,
		"source": snap.SkillsSource})
}

func (s *Server) getSkill(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	set, err := s.d.Skills.Resolve(r.Context(), repo, s.d.Config.Snapshot(repo))
	if err != nil {
		s.fail(w, r, bad(err.Error()))
		return
	}
	sk, ok := set.Skills[r.PathValue("name")]
	if !ok {
		s.fail(w, r, store.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, view(sk))
}

func (s *Server) listTools(w http.ResponseWriter, r *http.Request) {
	snap := s.d.Config.Snapshot(r.URL.Query().Get("repo"))
	tiers := make([]string, 0, len(snap.Models.Tiers))
	for t := range snap.Models.Tiers {
		tiers = append(tiers, t)
	}
	sort.Strings(tiers)
	writeJSON(w, http.StatusOK, map[string]any{"tools": skills.Tools, "tiers": tiers,
		"credentials": snap.Egress.AllowedCredentials, "egress_hosts": snap.Egress.AllowedHosts})
}

func (s *Server) listSchemas(w http.ResponseWriter, r *http.Request) {
	names := make([]string, 0, len(s.d.Schemas))
	for n := range s.d.Schemas {
		names = append(names, n)
	}
	sort.Strings(names)
	writeJSON(w, http.StatusOK, map[string]any{"schemas": names})
}

func (s *Server) getSchema(w http.ResponseWriter, r *http.Request) {
	b, ok := s.d.Schemas[r.PathValue("name")]
	if !ok {
		s.fail(w, r, store.ErrNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/schema+json")
	_, _ = w.Write(b)
}

// checkSkill parses and validates a skill's files and checks its kit against
// the scope's egress limits.
func (s *Server) checkSkill(scope string, files map[string]string) (sk *skills.Skill, errs, limitErrs []string) {
	sk, err := skills.Parse(files)
	if err != nil {
		return nil, splitErrors(err), nil
	}
	repo := strings.TrimPrefix(scope, "repo:")
	if scope == store.ScopeOrg || scope == "" {
		repo = ""
	}
	if err := sk.CheckLimits(s.d.Config.Snapshot(repo).Egress); err != nil {
		limitErrs = splitErrors(err)
	}
	return sk, nil, limitErrs
}

func splitErrors(err error) []string {
	var out []string
	for _, line := range strings.Split(err.Error(), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (s *Server) validateSkill(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Scope string            `json:"scope"`
		Files map[string]string `json:"files"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	sk, errs, limitErrs := s.checkSkill(in.Scope, in.Files)
	res := map[string]any{"valid": len(errs) == 0 && len(limitErrs) == 0, "errors": errs, "limit_errors": limitErrs}
	if sk != nil {
		res["skill"] = view(sk)
	}
	writeJSON(w, http.StatusOK, res)
}

func validScope(scope string) bool {
	if scope == store.ScopeOrg {
		return true
	}
	_, err := skills.ParseRepoID(strings.TrimPrefix(scope, "repo:"))
	return strings.HasPrefix(scope, "repo:") && err == nil
}

func (s *Server) listDrafts(w http.ResponseWriter, r *http.Request) {
	list, err := s.d.Store.ListDrafts(r.Context(), r.URL.Query().Get("scope"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The copy of the version in use that a proposal is measured against
	// is kōjō's own working file, gone once its eval is done.
	out := make([]store.SkillDraft, 0, len(list))
	for _, d := range list {
		if d.Author != core.BaselineAuthor {
			out = append(out, d)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"drafts": out})
}

// createDraft starts a draft. Without files it copies the skill the scope
// currently resolves to: for a built-in skill that is "customise", which
// forks it into the scope.
func (s *Server) createDraft(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Scope string            `json:"scope"`
		Name  string            `json:"name"`
		Files map[string]string `json:"files"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Scope == "" {
		in.Scope = store.ScopeOrg
	}
	if !validScope(in.Scope) || in.Name == "" {
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>, and name is required"))
		return
	}
	actor := identity(r).Actor()
	d := &store.SkillDraft{Scope: in.Scope, Name: in.Name, Files: in.Files, Author: actor, Editors: []string{actor}}
	repo := strings.TrimPrefix(in.Scope, "repo:")
	if in.Scope == store.ScopeOrg {
		repo = ""
	}
	if set, err := s.d.Skills.Resolve(r.Context(), repo, s.d.Config.Snapshot(repo)); err == nil {
		if cur, ok := set.Skills[in.Name]; ok {
			d.BaseRevision, d.BaseSHA = cur.Revision, cur.SHA
			if len(d.Files) == 0 {
				d.Files = cur.Files
			}
		}
	}
	if len(d.Files) == 0 {
		d.Files = map[string]string{skills.FileSkill: fmt.Sprintf("---\nname: %s\ndescription: \nmodel_tier: fast\ntools: []\n---\n\n", in.Name)}
	}
	if err := s.d.Store.PutDraft(r.Context(), d); err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "skill.draft.create", d.Scope+"/"+d.Name, map[string]string{"draft": d.ID})
	writeJSON(w, http.StatusCreated, d)
}

func (s *Server) getDraft(w http.ResponseWriter, r *http.Request) {
	d, err := s.d.Store.GetDraft(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	sk, errs, limitErrs := s.checkSkill(d.Scope, d.Files)
	res := map[string]any{"draft": d, "valid": len(errs) == 0 && len(limitErrs) == 0, "errors": errs, "limit_errors": limitErrs}
	if sk != nil {
		res["skill"] = view(sk)
	}
	// The active version, for the diff view.
	repo := strings.TrimPrefix(d.Scope, "repo:")
	if d.Scope == store.ScopeOrg {
		repo = ""
	}
	if set, err := s.d.Skills.Resolve(r.Context(), repo, s.d.Config.Snapshot(repo)); err == nil {
		if cur, ok := set.Skills[d.Name]; ok {
			res["active"] = map[string]any{"layer": cur.Layer, "revision": cur.Revision, "sha": cur.SHA, "files": cur.Files}
		}
	}
	if d.EvalRunID != "" {
		if run, err := s.d.Store.GetEvalRun(r.Context(), d.EvalRunID); err == nil {
			res["eval"] = run
		}
	}
	// Without eval fixtures the activation gate takes an accepted test run
	// of the draft instead of an eval.
	res["has_fixtures"] = s.d.Eval != nil && s.d.Eval.HasFixtures(d.Name)
	accepted := false
	for _, id := range d.Tests {
		if ses, err := s.d.Store.GetSession(r.Context(), id); err == nil && ses.Status == store.SessionSucceeded && ses.Result != nil && ses.Result.Passed {
			accepted = true
		}
	}
	res["accepted_test"] = accepted
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) updateDraft(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Files   map[string]string `json:"files"`
		Version int               `json:"version"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	d, err := s.d.Store.GetDraft(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(in.Files) == 0 {
		s.fail(w, r, bad("files are required"))
		return
	}
	total := 0
	for name, content := range in.Files {
		if total += len(content); strings.Contains(name, "..") || strings.HasPrefix(name, "/") || total > 1<<20 {
			s.fail(w, r, bad("a skill's files must be relative paths and at most 1 MiB together"))
			return
		}
	}
	if d.Author == core.BaselineAuthor {
		s.fail(w, r, bad("this draft is the copy of the version in use that a proposal is measured against: it cannot be edited"))
		return
	}
	// A proposal's draft may be edited by a person, within the same limits
	// as the proposal itself; what it then loosens is recorded on it.
	var change core.SkillChange
	if d.ProposalID != "" {
		if change, err = s.proposalDraftEdit(r, d, in.Files); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	// An edit invalidates what was measured on the previous content, and
	// its author is one more person who wrote the draft.
	d.Files, d.Version, d.EvalRunID, d.Tests = in.Files, in.Version, "", nil
	d.Editors = withEditor(d, identity(r).Actor())
	if err := s.d.Store.PutDraft(r.Context(), d); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.ProposalID != "" {
		if _, err := s.d.Engine.ProposalEdited(r.Context(), d.ProposalID, identity(r).Actor(), d.Files, change); err != nil {
			s.d.Log.Error("record the edit of a proposal", "proposal", d.ProposalID, "err", err)
		}
	}
	s.audit(r, "skill.draft.update", d.Scope+"/"+d.Name, map[string]any{"draft": d.ID, "version": d.Version, "proposal": d.ProposalID})
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) deleteDraft(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := s.d.Store.GetDraft(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if d.ProposalID != "" {
		s.fail(w, r, bad("this draft is a change kōjō proposed: reject the proposal instead, so the reason is kept"))
		return
	}
	if err := s.d.Store.DeleteDraft(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "skill.draft.delete", id, nil)
	w.WriteHeader(http.StatusNoContent)
}

// testDraft runs the draft against a chosen issue or pull request in a
// throwaway sandbox. Nothing is pushed or posted: it is a dry run.
func (s *Server) testDraft(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Repo   string `json:"repo"`
		Number int    `json:"number"`
		IsPR   bool   `json:"is_pr"`
		Text   string `json:"text"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	d, err := s.d.Store.GetDraft(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if repoScope := strings.TrimPrefix(d.Scope, "repo:"); d.Scope != store.ScopeOrg && in.Repo == "" {
		in.Repo = repoScope
	}
	id := identity(r)
	req := store.Request{Surface: "dashboard", Kind: store.KindSkillTest, Repo: in.Repo, Number: in.Number, IsPR: in.IsPR,
		Text: in.Text, Skill: d.Name, DraftID: d.ID, DryRun: true,
		Actor: store.Actor{ID: id.Actor(), Email: id.Email, Trusted: true}}
	if req.Text == "" {
		req.Text = "Test run of the draft of " + d.Name + "."
	}
	ses, err := s.d.Engine.Submit(r.Context(), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d.Tests = append(d.Tests, ses.ID)
	if err := s.d.Store.PutDraft(r.Context(), d); err != nil && !errors.Is(err, store.ErrConflict) {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "skill.draft.test", d.Scope+"/"+d.Name, map[string]string{"draft": d.ID, "session": ses.ID})
	writeJSON(w, http.StatusAccepted, map[string]any{"session": ses, "draft": d})
}

func (s *Server) evalDraft(w http.ResponseWriter, r *http.Request) {
	d, err := s.d.Store.GetDraft(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if s.d.Eval == nil {
		s.fail(w, r, bad("evals are not available in this process"))
		return
	}
	runID, err := s.d.Eval.Start(r.Context(), d.Name, d.ID, identity(r).Actor())
	if err != nil {
		s.fail(w, r, bad(err.Error()))
		return
	}
	d.EvalRunID = runID
	if err := s.d.Store.PutDraft(r.Context(), d); err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "skill.draft.eval", d.Scope+"/"+d.Name, map[string]string{"draft": d.ID, "run": runID})
	writeJSON(w, http.StatusAccepted, map[string]any{"eval_run_id": runID, "draft": d})
}

// activateDraft makes a draft the live skill. It must validate, stay inside
// the scope's egress limits, and pass the activation policy (an eval at the
// minimum pass rate, a second reviewer). Where the scope's source of truth
// is git, activating opens a pull request instead of changing anything here.
func (s *Server) activateDraft(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Message string `json:"message"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	d, err := s.d.Store.GetDraft(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.activate(w, r, d, in.Message)
}

// activate is the activation of a draft, for activateDraft and for the
// approval of a proposal, whose draft is activated the same way after its
// own checks (proposalGate).
func (s *Server) activate(w http.ResponseWriter, r *http.Request, d *store.SkillDraft, message string) {
	ctx := r.Context()
	id := identity(r)
	if d.Author == core.BaselineAuthor {
		s.fail(w, r, bad("this draft is the copy of the version in use that a proposal is measured against: it cannot be activated"))
		return
	}
	sk, errs, limitErrs := s.checkSkill(d.Scope, d.Files)
	if len(errs) > 0 {
		s.fail(w, r, bad("the draft does not validate: "+strings.Join(errs, "; ")))
		return
	}
	if len(limitErrs) > 0 {
		s.fail(w, r, bad("the draft asks for more than an admin allowed for this scope: "+strings.Join(limitErrs, "; ")))
		return
	}
	if sk.Name != d.Name {
		s.fail(w, r, bad(fmt.Sprintf("SKILL.md names the skill %q but the draft is for %q", sk.Name, d.Name)))
		return
	}
	snap := s.d.Config.Snapshot("")
	pol := snap.Activation
	// A proposal's draft has its own check, against the proposal's editors
	// (proposalGate).
	if pol.RequireSecondReviewer && d.ProposalID == "" && wroteDraft(d, id.Actor()) {
		s.fail(w, r, bad("the activation policy needs a second reviewer: someone who wrote none of the draft, neither its author nor anyone who edited it, must activate it"))
		return
	}
	// A draft kōjō proposed is activated by a person only.
	var proposal *store.Proposal
	if d.ProposalID != "" {
		p, err := s.proposalGate(r, d, pol.RequireSecondReviewer)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		proposal = p
	}
	if pol.RequireEval && s.d.Eval != nil && !s.d.Eval.HasFixtures(d.Name) {
		// A skill without eval fixtures cannot be measured that way. The
		// gate then asks for the next best proof: a test run of this very
		// draft that the goal critic accepted. (Saving a draft forgets its
		// earlier tests, so the proof is of the current content.)
		proven := false
		for _, id := range d.Tests {
			if ses, err := s.d.Store.GetSession(ctx, id); err == nil && ses.Status == store.SessionSucceeded && ses.Result != nil && ses.Result.Passed {
				proven = true
			}
		}
		if !proven {
			s.fail(w, r, bad("the activation policy needs proof first: "+d.Name+" has no eval fixtures, so run a test of the draft that the goal critic accepts"))
			return
		}
	} else if pol.RequireEval {
		if d.EvalRunID == "" {
			s.fail(w, r, bad("the activation policy needs an eval of this draft first"))
			return
		}
		run, err := s.d.Store.GetEvalRun(ctx, d.EvalRunID)
		if err != nil || run.Status != "done" {
			s.fail(w, r, bad("the draft's eval has not finished"))
			return
		}
		if run.PassRate < pol.MinEvalPassRate {
			s.fail(w, r, bad(fmt.Sprintf("the draft's eval pass rate is %.0f%%, below the required %.0f%%", run.PassRate*100, pol.MinEvalPassRate*100)))
			return
		}
	}

	source, gitRepo := snap.SkillsSource.Org, snap.SkillsSource.SkillsRepo
	if d.Scope != store.ScopeOrg {
		source, gitRepo = snap.SkillsSource.Repo, strings.TrimPrefix(d.Scope, "repo:")
	}
	target := d.Scope + "/" + d.Name
	// approved records a proposal's approval once its draft is activated.
	approved := func(detail map[string]any) {
		if proposal == nil {
			return
		}
		detail["draft"], detail["loosens"] = d.ID, proposal.Loosens
		if _, err := s.d.Engine.ProposalApproved(ctx, proposal.ID, id.Actor(), detail); err != nil {
			s.d.Log.Error("record the approval of a proposal", "proposal", proposal.ID, "err", err)
		}
	}
	if source == "git" {
		pr, err := s.openSkillPR(r, gitRepo, d, message)
		if err != nil {
			s.fail(w, r, bad("could not open the pull request: "+err.Error()))
			return
		}
		_ = s.d.Store.DeleteDraft(ctx, d.ID)
		s.audit(r, "skill.activate", target, map[string]any{"draft": d.ID, "via": "git", "pull_request": pr.HTMLURL, "proposal": d.ProposalID})
		approved(map[string]any{"via": "git", "pull_request": pr.HTMLURL})
		writeJSON(w, http.StatusOK, map[string]any{"via": "git", "pull_request": pr})
		return
	}
	rev, err := s.d.Config.Put(ctx, d.Scope, config.ObjSkillPrefix+d.Name, config.SkillFiles{Files: d.Files}, id.Actor(), message)
	if err != nil && !errors.Is(err, config.ErrUnchanged) {
		s.fail(w, r, err)
		return
	}
	_ = s.d.Store.DeleteDraft(ctx, d.ID)
	s.audit(r, "skill.activate", target, map[string]any{"draft": d.ID, "via": "dashboard", "revision": rev.ID, "proposal": d.ProposalID})
	approved(map[string]any{"via": "dashboard", "revision": rev.ID})
	writeJSON(w, http.StatusOK, map[string]any{"via": "dashboard", "revision": rev})
}

// openSkillPR proposes a draft's files as a change to .factory/skills/ in
// the repository that is the scope's source of truth.
func (s *Server) openSkillPR(r *http.Request, repoID string, d *store.SkillDraft, message string) (*forge.PullRequest, error) {
	ctx := r.Context()
	repo, err := skills.ParseRepoID(repoID)
	if err != nil {
		return nil, err
	}
	f, ok := s.d.Forges[repo.Forge]
	if !ok {
		return nil, fmt.Errorf("forge %s is not configured", repo.Forge)
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	var changes []forge.FileChange
	for name, content := range d.Files {
		changes = append(changes, forge.FileChange{Path: skills.FactoryDir + "/skills/" + d.Name + "/" + name, Content: []byte(content)})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	branch := "kojo/skill-" + d.Name + "-" + d.ID[len(d.ID)-6:]
	if err := f.CreateBranch(ctx, repo, branch, info.HeadSHA); err != nil {
		return nil, err
	}
	title := "Update the " + d.Name + " skill"
	if _, err := f.CommitFiles(ctx, repo, branch, title, changes); err != nil {
		return nil, err
	}
	body := strings.TrimSpace(message) + "\n\nProposed from the kōjō Skills studio by " + identity(r).Actor() + "."
	if d.EvalRunID != "" {
		if run, err := s.d.Store.GetEvalRun(ctx, d.EvalRunID); err == nil {
			body += fmt.Sprintf("\n\nEval: %.0f%% pass rate over %d case(s).", run.PassRate*100, len(run.Cases))
		}
	}
	return f.OpenPR(ctx, repo, forge.PRRequest{Head: branch, Base: info.DefaultBranch, Title: title, Body: strings.TrimSpace(body)})
}

// deleteSkill removes a dashboard-managed skill from a scope; resolution
// then uses the scope's git-backed skill of that name, or falls through to
// the next layer. Built-in and git-backed skills cannot be deleted.
func (s *Server) deleteSkill(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = store.ScopeOrg
	}
	name := r.PathValue("name")
	if _, ok := s.d.Config.Skills(scope)[name]; !ok {
		s.fail(w, r, bad("that skill is not managed in the dashboard for this scope (built-in and git-backed skills cannot be deleted here)"))
		return
	}
	content, _ := json.Marshal(config.SkillFiles{Deleted: true})
	rev, err := s.d.Config.PutRaw(r.Context(), scope, config.ObjSkillPrefix+name, content, identity(r).Actor(), "deleted")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "skill.delete", scope+"/"+name, map[string]string{"revision": rev.ID})
	writeJSON(w, http.StatusOK, map[string]any{"revision": rev})
}

// wroteDraft reports whether actor wrote any of the draft: its author or
// one of its editors.
func wroteDraft(d *store.SkillDraft, actor string) bool {
	return d.Author == actor || slices.Contains(d.Editors, actor)
}

// withEditor is the draft's editors with actor among them. A draft saved
// before editors were kept starts from its author.
func withEditor(d *store.SkillDraft, actor string) []string {
	editors := slices.Clone(d.Editors)
	if len(editors) == 0 && d.Author != "" {
		editors = []string{d.Author}
	}
	if !slices.Contains(editors, actor) {
		editors = append(editors, actor)
	}
	return editors
}
