package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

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

// memoryKinds are the kinds a memory may have; memories saved before kinds
// existed have none.
var memoryKinds = []string{store.MemoryFact, store.MemoryProcedure, store.MemoryLesson, store.MemorySource}

// maxSourceNote bounds a note on a source, in bytes, as the curator's
// notes are bounded.
const maxSourceNote = 2000

// listMemory lists or searches memory.
//
// Query: q (search text), repo, limit, scope (team by default, mine, all),
// person (a person's key: your own, or anyone's for an admin), skill,
// source (source matches exactly, or as a prefix when it ends with ":":
// "review:" lists the lessons learned from reviews), kind (fact,
// procedure, lesson or source: notes on sources are listed only with
// kind=source; a memory saved without a kind is listed only when kind is
// left out), server (the MCP server a note is about: it implies
// kind=source, and another kind with it is refused) and retired (true
// lists retired memories only). A search never returns a retired memory or
// a note, so q is refused with retired=true, kind=source or server.
//
// Notes of a repository (kind=source, or server, with repo) come with
// files: the notes that are files of the repository's .factory/memory,
// by server, when it keeps its knowledge in git; files_error says the
// forge could not be read for them.
func (s *Server) listMemory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	person, personOnly, err := s.memoryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	kind, server, retired := q.Get("kind"), q.Get("server"), ""
	switch q.Get("retired") {
	case "", "false":
	case "true":
		retired = store.RetiredOnly
	default:
		s.fail(w, r, bad("retired must be true or false"))
		return
	}
	if kind != "" && !slices.Contains(memoryKinds, kind) {
		s.fail(w, r, bad("kind must be "+strings.Join(memoryKinds, ", ")))
		return
	}
	if server != "" {
		// Only a note on a source has a server: asking for a server is
		// asking for notes, which are listed only with their kind.
		if kind != "" && kind != store.MemorySource {
			s.fail(w, r, bad("server lists the notes on one MCP server, whose kind is source: leave kind out or set it to source"))
			return
		}
		kind = store.MemorySource
	}
	var list []store.Memory
	skill, source := q.Get("skill"), q.Get("source")
	if text := q.Get("q"); text != "" {
		if retired != "" || kind == store.MemorySource {
			s.fail(w, r, bad("a search leaves out retired memories and notes on sources: list them without q"))
			return
		}
		mq := store.MemoryQuery{Repo: q.Get("repo"), Person: person, PersonOnly: personOnly, Text: text, K: 20}
		if skill != "" || source != "" || kind != "" || server != "" {
			mq.K = 100 // the filters below are applied to what the search returns
		}
		if vecs, eerr := s.d.Models.Embed(r.Context(), []string{text}); eerr == nil && len(vecs) == 1 {
			mq.Embedding = vecs[0]
		}
		hits, serr := s.d.Store.SearchMemory(r.Context(), mq)
		err = serr
		for _, m := range hits {
			if (skill == "" || m.Skill == skill) && store.MatchSource(source, m.Source) && (kind == "" || m.Kind == kind) &&
				(server == "" || m.Server == server) {
				list = append(list, m)
			}
		}
	} else {
		list, err = s.d.Store.ListMemory(r.Context(), store.MemoryFilter{Repo: q.Get("repo"), Person: person, PersonOnly: personOnly,
			Skill: skill, Source: source, Kind: kind, Server: server, Retired: retired, Limit: min(intParam(r, "limit", 100), 500)})
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if list == nil {
		list = []store.Memory{}
	}
	out := map[string]any{"memories": list, "person": s.person(r)}
	if repo := q.Get("repo"); kind == store.MemorySource && repo != "" && s.d.Engine != nil {
		// A repository that keeps its knowledge in git has its notes as
		// files too: a file is the note on its server, in place of a row.
		files, err := s.d.Engine.SourceNoteFiles(r.Context(), repo)
		switch {
		case err != nil:
			// The engine logged the forge's error (Engine.unavailable).
			out["files_error"] = "the repository's .factory files could not be read on its forge"
		case files != nil:
			out["files"] = files
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// memoryInput is the body of POST /memory.
type memoryInput struct {
	Repo, Topic, Content, Scope, Skill, Kind, Server string
}

// addMemory saves a memory by hand: to the team (operators) or, with scope
// "personal", to the caller's own memory (anyone who is signed in). kind is
// fact, procedure or source, or left out; a lesson is refused, since
// lessons come from reviews. A note on a source (kind source) is the
// team's, names a server of the scope's settings/mcp, holds at most 2,000
// bytes, and replaces the scope's live note on that server (addSourceNote).
func (s *Server) addMemory(w http.ResponseWriter, r *http.Request) {
	var in memoryInput
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Content) == "" || len(in.Content) > 4000 {
		s.fail(w, r, bad("content is required, at most 4000 characters"))
		return
	}
	switch in.Kind {
	case "", store.MemoryFact, store.MemoryProcedure:
		if in.Server != "" {
			s.fail(w, r, bad("server names the MCP server of a note on a source: kind source"))
			return
		}
	case store.MemorySource:
		s.addSourceNote(w, r, in)
		return
	case store.MemoryLesson:
		s.fail(w, r, bad("a lesson cannot be added by hand: lessons come from reviews. kind is fact, procedure or source"))
		return
	default:
		s.fail(w, r, bad("kind must be fact, procedure or source"))
		return
	}
	id := identity(r)
	m := &store.Memory{Repo: in.Repo, Topic: in.Topic, Content: strings.TrimSpace(in.Content), Source: "user:" + id.Actor(), Kind: in.Kind}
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
	if m.Kind != "" {
		detail["kind"] = m.Kind
	}
	s.audit(r, "memory.save", m.ID, detail)
	writeJSON(w, http.StatusCreated, m)
}

// addSourceNote saves an operator's note on an MCP server for the
// organization, or for repo. The scope holds one live note per server: the
// live one is retired, superseded by the new one, before the new one is
// added (the store refuses a second live note), and given back when the add
// fails. A repository that keeps its knowledge in git and has a file for
// the server's note is refused (409) with the file's name: the file is the
// note, and a row would never reach a skill.
func (s *Server) addSourceNote(w http.ResponseWriter, r *http.Request, in memoryInput) {
	id := identity(r)
	ctx := r.Context()
	repo, server, content := in.Repo, in.Server, strings.TrimSpace(in.Content)
	switch {
	case in.Scope != "" && in.Scope != memoryTeam:
		s.fail(w, r, bad("a note on a source is team memory: scope must be team"))
		return
	case !id.Can(config.RoleOperator):
		s.fail(w, r, fmt.Errorf("%w: adding to team memory needs the %s role", errForbidden, config.RoleOperator))
		return
	case server == "":
		s.fail(w, r, bad("a note on a source names its server"))
		return
	case in.Skill != "":
		s.fail(w, r, bad("a note on a source is about a server, not a skill: leave skill out"))
		return
	case len(content) > maxSourceNote:
		s.fail(w, r, bad(fmt.Sprintf("a note on a source holds at most %d bytes", maxSourceNote)))
		return
	}
	if _, ok := s.d.Config.Snapshot(repo).MCP.Servers[server]; !ok {
		where := "the organization's"
		if repo != "" {
			where = repo + "'s"
		}
		s.fail(w, r, bad(fmt.Sprintf("%s is not a server of %s settings/mcp", server, where)))
		return
	}
	if repo != "" && s.d.Engine != nil {
		file, ok, err := s.d.Engine.SourceNoteFile(ctx, repo, server)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if ok {
			writeError(w, http.StatusConflict, fmt.Sprintf("%s keeps its knowledge in git, and its note on %s is the file %s: change that file with a pull request",
				repo, server, file))
			return
		}
	}
	live, err := s.d.Store.ListMemory(ctx, store.MemoryFilter{Repo: repo, Exact: true, Kind: store.MemorySource, Server: server, Limit: 1})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	m := &store.Memory{ID: store.NewID("mem"), Repo: repo, Topic: in.Topic, Content: content, Source: "user:" + id.Actor(),
		Kind: store.MemorySource, Server: server}
	if len(live) > 0 {
		if err := s.d.Store.RetireMemory(ctx, live[0].ID, m.ID); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if err := s.d.Store.AddMemory(ctx, m); err != nil {
		if len(live) > 0 {
			// Only the retirement this request made is given back; a
			// conflict means the note changed since (another restore, or
			// a note now live beside it), and it is left as it is.
			rerr := s.d.Store.RestoreMemory(context.WithoutCancel(ctx), live[0].ID, time.Time{}, m.ID)
			switch {
			case errors.Is(rerr, store.ErrConflict):
				s.d.Log.Info("a note whose replacement was not saved changed since, and was not given back", "memory", live[0].ID)
			case rerr != nil:
				s.d.Log.Error("give back a note whose replacement was not saved", "memory", live[0].ID, "err", rerr)
			}
		}
		s.fail(w, r, err)
		return
	}
	detail := map[string]string{"repo": m.Repo, "topic": m.Topic, "scope": memoryTeam, "kind": m.Kind, "server": server}
	if len(live) > 0 {
		detail["replaces"] = live[0].ID
	}
	s.audit(r, "memory.save", m.ID, detail)
	writeJSON(w, http.StatusCreated, m)
}

// restoreMemory makes a retired team memory live again. Whose memory it is
// decides as for deleteMemory: another person's personal memory does not
// exist for the caller unless they are an admin; the engine then refuses a
// personal memory, since only team memory is retired.
func (s *Server) restoreMemory(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	m, err := s.d.Store.GetMemory(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if m.Person != "" && m.Person != s.person(r) && !id.Can(config.RoleAdmin) {
		s.fail(w, r, store.ErrNotFound)
		return
	}
	out, err := s.d.Engine.RestoreMemory(r.Context(), m.ID, id.Actor())
	if err != nil {
		s.failKnowledge(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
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
