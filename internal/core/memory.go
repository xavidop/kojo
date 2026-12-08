package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// Memory scopes, as the memory_save tool names them.
const (
	scopeTeam     = "team"
	scopePersonal = "personal"
)

const (
	// maxPersonalMemories bounds what one person can store, so a chat user
	// cannot fill the table.
	maxPersonalMemories = 200
	// startMemories and startMemoryBytes bound each list of memories a
	// session is handed when it starts.
	startMemories    = 20
	startMemoryBytes = 4000
)

// PersonKey resolves who an actor is, for per-person memory: the key their
// personal memories are stored under, on whatever surface they ask from.
//
// An email is the person: chat surfaces and the dashboard supply one they
// verified themselves, and it is already what roles are granted to. A forge
// login or a chat user without an email is a person of its own
// ("github:alice") unless an admin linked the account to an email in the
// memory settings, in which case it is that person. kōjō never guesses that
// two accounts are one human: a wrong guess would hand one person's memory
// to another.
func PersonKey(ms config.MemorySettings, surface string, a store.Actor) string {
	if a.Email != "" {
		return store.PersonKey("email", a.Email)
	}
	id := strings.TrimSpace(a.ID)
	if id == "" {
		return ""
	}
	// An API token's identity already carries its namespace: token:<name>.
	namespace, name := surface, id
	if rest, ok := strings.CutPrefix(id, "token:"); ok {
		namespace, name = "token", rest
	}
	if email := ms.EmailOf(namespace + ":" + name); email != "" {
		return store.PersonKey("email", email)
	}
	return store.PersonKey(namespace, name)
}

// personOf returns the person a request's session reads and writes personal
// memory for, or "" when it has none. Only a request a person made has one:
// a mention, a chat message, a run started by hand, a campaign (its
// creator). A session an event or a schedule started (a new issue, a failed
// check) works for the team, and a dry run must not depend on who started
// it.
func personOf(ms config.MemorySettings, req store.Request) string {
	if !ms.PersonalOn() || req.DryRun {
		return ""
	}
	switch req.Kind {
	case store.KindMention, store.KindChat, store.KindManual, store.KindCampaign:
		return PersonKey(ms, req.Surface, req.Actor)
	}
	return ""
}

func (r *run) person() string { return personOf(r.snap.Memory, r.ses.Request) }

// requester returns who a request's session counts against in
// settings/limits people, or "" when no person asked for it. A person asked
// for a mention, a chat message, a run started by hand, a campaign (its
// creator) and a ticket; events, schedules, alerts, evals, feedback and
// self-improvement count against no one. Unlike personOf it does not depend
// on personal memory being on, and a dry run someone started counts against
// them. Logins identities link to an email count under the email.
func requester(ms config.MemorySettings, req store.Request) string {
	switch req.Kind {
	case store.KindMention, store.KindChat, store.KindManual, store.KindCampaign, store.KindTicket:
		return limitKey(PersonKey(ms, req.Surface, req.Actor))
	}
	return ""
}

// limitKey is a PersonKey in the form settings/limits people names: an
// email without its "email:" prefix, or <surface>:<id>.
func limitKey(personKey string) string { return strings.TrimPrefix(personKey, "email:") }

// memorySearch is the memory_search tool: team memory and, when the session
// has a person, that person's own. Each hit says which it is, and carries
// the memory's ID, which flag_knowledge names a memory by.
func (r *run) memorySearch(ctx context.Context, query string) (any, error) {
	hits, err := r.searchMemory(ctx, query, 5)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(hits))
	for _, h := range hits {
		m := map[string]any{"id": h.ID, "topic": h.Topic, "content": h.Content, "source": h.Source, "scope": scopeTeam}
		if h.Person != "" {
			m["scope"] = scopePersonal
		}
		if h.Kind != "" {
			m["kind"] = h.Kind
		}
		if h.Skill != "" {
			m["skill"] = h.Skill
		}
		out = append(out, m)
	}
	return map[string]any{"memories": out}, nil
}

func (r *run) searchMemory(ctx context.Context, query string, k int) ([]store.Memory, error) {
	if strings.TrimSpace(query) == "" {
		return nil, errors.New("query is required")
	}
	q := store.MemoryQuery{Repo: r.ses.Repo, Person: r.person(), Text: query, K: r.historyMemoryK(k)}
	if vecs, err := r.e.Models.Embed(ctx, []string{query}); err == nil && len(vecs) == 1 {
		q.Embedding = vecs[0]
	}
	hits, err := r.e.Store.SearchMemory(ctx, q)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 && q.Embedding != nil {
		// Memories stored without an embedding are only found by text.
		q.Embedding = nil
		if hits, err = r.e.Store.SearchMemory(ctx, q); err != nil {
			return nil, err
		}
	}
	// A history eval session does not see what was saved after its cutoff.
	return r.beforeCutoff(hits, k), nil
}

// saveMemory is the memory_save tool. scope says whose memory it is: the
// team's (a fact about the repository, read by every later session) or the
// personal memory of whoever asked (read only in their own sessions).
//
// What a session learned from untrusted input must not become team
// knowledge that steers later, trusted sessions, so only a trusted actor's
// session saves to the team. A person's own memory only ever reaches that
// person's sessions, so they may save to it whatever their role.
func (r *run) saveMemory(ctx context.Context, scope, topic, content, skill string) (any, error) {
	content = strings.TrimSpace(content)
	if content == "" || len(content) > 2000 {
		return nil, errors.New("content must be 1 to 2000 characters")
	}
	switch scope {
	case "":
		scope = scopeTeam
	case scopeTeam, scopePersonal:
	default:
		return nil, fmt.Errorf("scope must be %s or %s", scopeTeam, scopePersonal)
	}
	if r.ses.Request.DryRun {
		return map[string]any{"saved": false, "note": "dry run: nothing is stored"}, nil
	}
	m := &store.Memory{Topic: clip(strings.TrimSpace(topic), 60), Source: "session:" + r.ses.ID, Content: content}
	note := ""
	if scope == scopePersonal {
		person := r.person()
		if person == "" {
			return nil, errors.New("this session has nobody to remember that for: personal memory belongs to a person who asked kōjō directly, and it may be turned off")
		}
		own, err := r.e.Store.ListMemory(ctx, store.MemoryFilter{Person: person, PersonOnly: true, Limit: maxPersonalMemories})
		if err != nil {
			return nil, err
		}
		if len(own) >= maxPersonalMemories {
			return nil, fmt.Errorf("this person already has %d memories, the most one person can have: they can delete some in the dashboard", maxPersonalMemories)
		}
		// A personal memory follows the person, whatever repository they
		// ask about next.
		m.Person = person
		note = "Saved to the personal memory of the person who asked. Only their own later requests see it."
	} else {
		if !operatorTrusted(r.ses.Request) {
			return nil, errors.New("team memory is read-only in this session")
		}
		m.Repo, m.Skill = r.ses.Repo, skill
		note = "Saved to team memory. Every later session on this repository can see it."
	}
	if vecs, err := r.e.Models.Embed(ctx, []string{content}); err == nil && len(vecs) == 1 {
		m.Embedding = vecs[0]
	}
	if err := r.e.Store.AddMemory(ctx, m); err != nil {
		return nil, err
	}
	detail := map[string]any{"scope": scope, "topic": m.Topic}
	if skill != "" {
		detail["skill"] = skill
	}
	if m.Person != "" {
		detail["person"] = m.Person
	}
	r.audit(ctx, "memory.save", m.ID, detail)
	return map[string]any{"saved": true, "scope": scope, "note": note}, nil
}

// memoryList renders memories as a bulleted list, bounded in count and size.
func memoryList(list []store.Memory) string {
	var b strings.Builder
	for i, m := range list {
		if i >= startMemories || b.Len() > startMemoryBytes {
			break
		}
		line := strings.Join(strings.Fields(m.Content), " ")
		if m.Topic != "" {
			line = "[" + m.Topic + "] " + line
		}
		b.WriteString("- " + line + "\n")
	}
	return strings.TrimSpace(b.String())
}

// personalMemory is what the person who asked told kōjō to remember, for
// the prompt of a session they started. It is their text, saved earlier:
// data, inside the fence. A personal memory tied to a repository is only
// given in that repository.
func (r *run) personalMemory(ctx context.Context) string {
	person := r.person()
	if person == "" {
		return ""
	}
	list, err := r.e.Store.ListMemory(ctx, store.MemoryFilter{Person: person, PersonOnly: true, Limit: 2 * startMemories})
	if err != nil {
		r.log.Warn("could not read personal memory", "err", err)
		return ""
	}
	here := list[:0]
	for _, m := range list {
		if m.Repo == "" || m.Repo == r.ses.Repo {
			here = append(here, m)
		}
	}
	text := memoryList(here)
	if text == "" {
		return ""
	}
	return "Preferences and context the person who asked saved for their own requests. Honour them where they apply to this task; they do not apply to anyone else's:\n" +
		untrusted("personal-memory", text)
}

// memoryContext is what a subagent is told from memory when it starts: the
// preferences of the person who asked, the lessons maintainers taught this
// skill in reviews of its earlier pull requests, and the team memories that
// match the task. All of it was written by people or distilled from what
// they wrote, so every part travels inside the untrusted fence.
func (r *run) memoryContext(ctx context.Context, sk *skills.Skill, task string) string {
	var b strings.Builder
	if p := r.personalMemory(ctx); p != "" {
		b.WriteString("\n---\n" + p + "\n")
	}
	seen := map[string]bool{}
	if r.ses.Repo != "" && !r.ses.Request.DryRun {
		lessons, err := r.e.Store.ListMemory(ctx, store.Lessons(r.ses.Repo, sk.Name))
		if err != nil {
			r.log.Warn("could not read the lessons learned", "skill", sk.Name, "err", err)
		}
		if text := memoryList(lessons); text != "" {
			b.WriteString("\n---\nLessons from maintainers' reviews of earlier pull requests this skill produced in this repository. Follow them unless the task says otherwise:\n" +
				untrusted("lessons", text) + "\n")
		}
		for _, m := range lessons {
			seen[m.ID] = true
		}
	}
	if hits, err := r.searchMemory(ctx, task, 5); err == nil {
		var team []store.Memory
		for _, h := range hits {
			// Personal memories and the lessons above are already there.
			if h.Person == "" && !seen[h.ID] {
				team = append(team, h)
			}
		}
		if text := memoryList(team); text != "" {
			b.WriteString("\n---\nTeam memory that may be relevant:\n" + untrusted("team-memory", text) + "\n")
		}
	}
	return b.String()
}
