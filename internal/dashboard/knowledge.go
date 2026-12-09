package dashboard

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// Team knowledge (§17.11): the flags skill runs raise about knowledge that
// is missing, wrong or outdated, and the curator's proposals to change team
// memory. Reading them is a viewer's; dismissing a flag and starting a pass
// are an operator's. Approving and rejecting a proposal are an operator's
// too, signed in to the dashboard: no API token (requirePerson), as for a
// skill proposal, since what a proposal approves reaches every later
// session's prompt.

// curationDecision is what only a person may do with a curator's proposal,
// in requirePerson's words.
const curationDecision = "approve or reject a change kōjō proposed to team memory"

// flagStatuses are the values of a flag's status.
var flagStatuses = []string{store.FlagOpen, store.FlagUsed, store.FlagDismissed, store.FlagExpired}

// curationStatuses are the values of a curator's proposal's status.
var curationStatuses = []string{store.CurationProposing, store.CurationReady, store.CurationApproved, store.CurationApplied,
	store.CurationPartlyApplied, store.CurationRejected, store.CurationNothing, store.CurationFailed, store.CurationExpired}

// claimView is an approval's claim on a proposal as the API shows it: who
// is approving it and since when. The claim's token, which tells one
// approval from another inside kōjō, is never shown.
type claimView struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// curationView is a curator's proposal as the API answers it. Its
// Approving hides the stored one, so the claim's token stays out.
type curationView struct {
	store.Curation
	Approving *claimView `json:"approving,omitempty"`
}

// viewCuration is c as the API shows it: without the claim's token, with
// the claim only while the engine counts it as holding the proposal
// (core's LiveClaim: a claim that ran out, left by an approval that died,
// stops no decision, so the page must not hide Approve and Reject behind
// it), and without the files it was written against unless files is set
// (a listing leaves them out; the proposal's page has them).
func (s *Server) viewCuration(c store.Curation, files bool) curationView {
	v := curationView{Curation: c}
	v.Curation.Approving = nil
	if s.d.Engine != nil {
		if cl := s.d.Engine.LiveClaim(&c); cl != nil {
			v.Approving = &claimView{By: cl.By, At: cl.At}
		}
	}
	if !files {
		v.BaseFiles = nil
	}
	return v
}

// failKnowledge answers an error of the knowledge routes as fail does,
// except a conflict the engine explains (another approval holds the
// proposal, it was decided in the meantime, a note's server has a live
// note): that is 409 with the engine's words, not the generic "reload".
func (s *Server) failKnowledge(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrConflict) && strings.HasPrefix(err.Error(), store.ErrConflict.Error()+": ") {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	s.fail(w, r, err)
}

// listFlags lists flags, newest first.
//
// Query: scope (org or repo:<id>: whose flag, by what it names), repo (the
// repository of the session that raised it), skill, status, about, before
// (a flag ID: the flags older than it) and limit (default 100, at most
// 500).
func (s *Server) listFlags(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.FlagFilter{Scope: q.Get("scope"), Repo: q.Get("repo"), Skill: q.Get("skill"), Status: q.Get("status"),
		About: q.Get("about"), Before: q.Get("before"), Limit: min(intParam(r, "limit", 100), 500)}
	switch {
	case f.Scope != "" && !validScope(f.Scope):
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>"))
		return
	case f.Status != "" && !slices.Contains(flagStatuses, f.Status):
		s.fail(w, r, bad("status must be "+strings.Join(flagStatuses, ", ")))
		return
	case f.About != "" && !slices.Contains(store.FlagAbouts, f.About):
		s.fail(w, r, bad("about must be "+strings.Join(store.FlagAbouts, ", ")))
		return
	}
	list, err := s.d.Store.ListFlags(r.Context(), f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if list == nil {
		list = []store.Flag{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"flags": list})
}

// dismissFlag dismisses an open flag, with the reason the person gives.
func (s *Server) dismissFlag(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	f, err := s.d.Engine.DismissFlag(r.Context(), r.PathValue("id"), identity(r).Actor(), in.Reason)
	if err != nil {
		s.failKnowledge(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}

// listCurations lists the curator's proposals, newest first, without the
// files a git-mode proposal was written against.
//
// Query: scope, status, open=true (only those not final) and limit
// (default 100, at most 500).
func (s *Server) listCurations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.CurationFilter{Scope: q.Get("scope"), Status: q.Get("status"), Open: q.Get("open") == "true",
		Limit: min(intParam(r, "limit", 100), 500)}
	switch {
	case f.Scope != "" && !validScope(f.Scope):
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>"))
		return
	case f.Status != "" && !slices.Contains(curationStatuses, f.Status):
		s.fail(w, r, bad("status must be "+strings.Join(curationStatuses, ", ")))
		return
	}
	list, err := s.d.Store.ListCurations(r.Context(), f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]curationView, len(list))
	for i, c := range list {
		out[i] = s.viewCuration(c, false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposals": out})
}

// getCuration returns a proposal with every memory and flag its operations
// and its evidence name, by ID, retired memories and decided flags
// included: what a person needs to decide on it. A personal memory is never
// among them, whoever asks: the curator never proposes one, so an ID that
// names one was not written by it. An ID that names nothing is left out.
func (s *Server) getCuration(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.d.Store.GetCuration(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var memoryIDs, flagIDs []string
	for _, op := range c.Operations {
		memoryIDs = append(memoryIDs, op.IDs...)
		memoryIDs = append(memoryIDs, op.New...)
		if op.Flag != "" {
			flagIDs = append(flagIDs, op.Flag)
		}
	}
	for _, ev := range c.Evidence {
		if ev.MemoryID != "" {
			memoryIDs = append(memoryIDs, ev.MemoryID)
		}
		if ev.FlagID != "" {
			flagIDs = append(flagIDs, ev.FlagID)
		}
	}
	memories := map[string]store.Memory{}
	for _, id := range memoryIDs {
		if _, ok := memories[id]; ok {
			continue
		}
		m, err := s.d.Store.GetMemory(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			s.fail(w, r, err)
			return
		case m.Person != "":
			continue
		}
		memories[id] = *m
	}
	flags := map[string]store.Flag{}
	for _, id := range flagIDs {
		if _, ok := flags[id]; ok {
			continue
		}
		f, err := s.d.Store.GetFlag(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			s.fail(w, r, err)
			return
		}
		flags[id] = *f
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposal": s.viewCuration(*c, true), "memories": memories, "flags": flags})
}

// approveCuration approves a ready proposal: every operation (all), or
// those operations names, each with the person's edit where they gave one.
// A body with both all and operations is refused: the engine would let all
// win and never read operations, so the person would not get what one of
// the two said.
// It answers 200 with the proposal once applied, and 202 when the approval
// opened a pull request (git mode), which applies it once merged.
func (s *Server) approveCuration(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	if err := requirePerson(id, curationDecision); err != nil {
		s.fail(w, r, err)
		return
	}
	var sel core.CurationSelection
	if r.ContentLength != 0 {
		if err := decode(r, &sel); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if sel.All && len(sel.Operations) > 0 {
		s.fail(w, r, bad("all approves every operation, operations names some: give one or the other"))
		return
	}
	c, err := s.d.Engine.ApproveCuration(r.Context(), r.PathValue("id"), id.Actor(), sel)
	if err != nil {
		s.failKnowledge(w, r, err)
		return
	}
	status := http.StatusOK
	if c.Status == store.CurationApproved {
		status = http.StatusAccepted
	}
	writeJSON(w, status, s.viewCuration(*c, true))
}

// rejectCuration rejects a ready proposal, with the person's reason, which
// is kept with it for people: later passes are shown its operations as
// turned down, not the reason.
func (s *Server) rejectCuration(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	if err := requirePerson(id, curationDecision); err != nil {
		s.fail(w, r, err)
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	c, err := s.d.Engine.RejectCuration(r.Context(), r.PathValue("id"), id.Actor(), in.Reason)
	if err != nil {
		s.failKnowledge(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.viewCuration(*c, true))
}

// startCuration starts a curator's pass over a scope's team memory now. It
// is refused when the curator is off for the scope, its repository is not
// enabled, or it has an open proposal.
func (s *Server) startCuration(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Scope string `json:"scope"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if in.Scope == "" {
		in.Scope = store.ScopeOrg
	}
	if !validScope(in.Scope) {
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>"))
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
	c, ses, err := s.d.Engine.StartCuration(r.Context(), in.Scope, surface, store.Actor{ID: id.Actor(), Email: id.Email})
	if err != nil {
		s.failKnowledge(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"proposal": s.viewCuration(*c, true), "session": ses})
}
