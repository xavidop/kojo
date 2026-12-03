package dashboard

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// Memory scopes of the API: which memories a request is about.
const (
	memoryTeam     = "team"
	memoryMine     = "mine"
	memoryAll      = "all"
	memoryPersonal = "personal"
	// maxPersonalMemories bounds what one person can store.
	maxPersonalMemories = 200
)

// person is the key the caller's personal memories are stored under: their
// email, or the email an admin linked their API token to, or the token.
func (s *Server) person(r *http.Request) string {
	id := identity(r)
	return core.PersonKey(s.d.Config.Snapshot("").Memory, "dashboard", store.Actor{ID: id.Actor(), Email: id.Email})
}

// memoryView resolves whose memories a listing is about. Team memory is
// everyone's to read. A person's memories are theirs: the caller sees their
// own, and an admin may look at someone else's (a data request, a
// clean-up), which is audited.
func (s *Server) memoryView(r *http.Request) (person string, personOnly bool, err error) {
	q := r.URL.Query()
	me := s.person(r)
	if other := strings.ToLower(strings.TrimSpace(q.Get("person"))); other != "" {
		if other != me {
			if !identity(r).Can(config.RoleAdmin) {
				return "", false, fmt.Errorf("%w: another person's memory needs the admin role", errForbidden)
			}
			s.audit(r, "memory.read", other, map[string]string{"reason": "an admin listed another person's memories"})
		}
		return other, true, nil
	}
	switch q.Get("scope") {
	case "", memoryTeam:
		return "", false, nil
	case memoryMine:
		return me, true, nil
	case memoryAll:
		return me, false, nil
	}
	return "", false, bad("scope must be team, mine or all")
}

// listMemory lists or searches memory.
//
// Query: q (search text), repo, limit, scope (team by default, mine, all),
// person (a person's key: your own, or anyone's for an admin), skill and
// source (source matches exactly, or as a prefix when it ends with ":":
// "review:" lists the lessons learned from reviews).
func (s *Server) listMemory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	person, personOnly, err := s.memoryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var list []store.Memory
	skill, source := q.Get("skill"), q.Get("source")
	if text := q.Get("q"); text != "" {
		mq := store.MemoryQuery{Repo: q.Get("repo"), Person: person, PersonOnly: personOnly, Text: text, K: 20}
		if skill != "" || source != "" {
			mq.K = 100 // the filters below are applied to what the search returns
		}
		if vecs, eerr := s.d.Models.Embed(r.Context(), []string{text}); eerr == nil && len(vecs) == 1 {
			mq.Embedding = vecs[0]
		}
		hits, serr := s.d.Store.SearchMemory(r.Context(), mq)
		err = serr
		for _, m := range hits {
			if (skill == "" || m.Skill == skill) && store.MatchSource(source, m.Source) {
				list = append(list, m)
			}
		}
	} else {
		list, err = s.d.Store.ListMemory(r.Context(), store.MemoryFilter{Repo: q.Get("repo"), Person: person, PersonOnly: personOnly,
			Skill: skill, Source: source, Limit: min(intParam(r, "limit", 100), 500)})
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if list == nil {
		list = []store.Memory{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"memories": list, "person": s.person(r)})
}

// addMemory saves a memory by hand: to the team (operators) or, with scope
// "personal", to the caller's own memory (anyone who is signed in).
func (s *Server) addMemory(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Repo, Topic, Content, Scope, Skill string
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Content) == "" || len(in.Content) > 4000 {
		s.fail(w, r, bad("content is required, at most 4000 characters"))
		return
	}
	id := identity(r)
	m := &store.Memory{Repo: in.Repo, Topic: in.Topic, Content: strings.TrimSpace(in.Content), Source: "user:" + id.Actor()}
	switch in.Scope {
	case "", memoryTeam:
		if !id.Can(config.RoleOperator) {
			s.fail(w, r, fmt.Errorf("%w: adding to team memory needs the %s role", errForbidden, config.RoleOperator))
			return
		}
		m.Skill = in.Skill
	case memoryPersonal:
		m.Person = s.person(r)
		if m.Person == "" {
			s.fail(w, r, bad("this identity has no personal memory"))
			return
		}
		own, err := s.d.Store.ListMemory(r.Context(), store.MemoryFilter{Person: m.Person, PersonOnly: true, Limit: maxPersonalMemories})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if len(own) >= maxPersonalMemories {
			s.fail(w, r, bad(fmt.Sprintf("you already have %d personal memories, the most one person can have: delete some first", maxPersonalMemories)))
			return
		}
	default:
		s.fail(w, r, bad("scope must be team or personal"))
		return
	}
	if vecs, err := s.d.Models.Embed(r.Context(), []string{m.Content}); err == nil && len(vecs) == 1 {
		m.Embedding = vecs[0]
	}
	if err := s.d.Store.AddMemory(r.Context(), m); err != nil {
		s.fail(w, r, err)
		return
	}
	detail := map[string]string{"repo": m.Repo, "topic": m.Topic, "scope": memoryTeam}
	if m.Person != "" {
		detail["scope"], detail["person"] = memoryPersonal, m.Person
	}
	s.audit(r, "memory.save", m.ID, detail)
	writeJSON(w, http.StatusCreated, m)
}

// deleteMemory deletes one memory. A team memory needs the operator role. A
// personal one is deleted by its owner, or by an admin: someone has to be
// able to remove what a person may not want kept, and the audit entry says
// it was not the owner. To anyone else it does not exist.
func (s *Server) deleteMemory(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	m, err := s.d.Store.GetMemory(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	detail := map[string]any{"scope": memoryTeam, "repo": m.Repo, "topic": m.Topic, "source": m.Source}
	switch {
	case m.Person == "":
		if !id.Can(config.RoleOperator) {
			s.fail(w, r, fmt.Errorf("%w: deleting a team memory needs the %s role", errForbidden, config.RoleOperator))
			return
		}
	case m.Person == s.person(r):
		detail["scope"], detail["person"] = memoryPersonal, m.Person
	case id.Can(config.RoleAdmin):
		detail["scope"], detail["person"], detail["by_admin"] = memoryPersonal, m.Person, true
	default:
		s.fail(w, r, store.ErrNotFound)
		return
	}
	if err := s.d.Store.DeleteMemory(r.Context(), m.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "memory.delete", m.ID, detail)
	w.WriteHeader(http.StatusNoContent)
}

// eraseMemory deletes every memory of one person: their own, or anyone's
// for an admin (a request to be forgotten).
func (s *Server) eraseMemory(w http.ResponseWriter, r *http.Request) {
	person := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("person")))
	if person == "" {
		s.fail(w, r, bad("person is required: the key of the person whose memories to delete"))
		return
	}
	byAdmin := person != s.person(r)
	if byAdmin && !identity(r).Can(config.RoleAdmin) {
		s.fail(w, r, fmt.Errorf("%w: deleting another person's memory needs the admin role", errForbidden))
		return
	}
	deleted := 0
	for {
		list, err := s.d.Store.ListMemory(r.Context(), store.MemoryFilter{Person: person, PersonOnly: true, Limit: 500})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if len(list) == 0 {
			break
		}
		for _, m := range list {
			if err := s.d.Store.DeleteMemory(r.Context(), m.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				s.fail(w, r, err)
				return
			}
			deleted++
		}
	}
	s.audit(r, "memory.erase", person, map[string]any{"deleted": deleted, "by_admin": byAdmin})
	writeJSON(w, http.StatusOK, map[string]any{"person": person, "deleted": deleted})
}
