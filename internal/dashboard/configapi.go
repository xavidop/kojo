package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// objectRole is the role needed to change a config object. Operators run the
// factory day to day (models, budgets, repositories, schedules); what
// decides how far it may go on its own (merge policy, egress and credential
// allowlists, RBAC, source of truth, the activation gate, the limits that
// bind each team and repository) is the admin's.
func objectRole(object string) string {
	switch object {
	case config.ObjModels, config.ObjRepos, config.ObjSchedules:
		return config.RoleOperator
	}
	return config.RoleAdmin
}

func (s *Server) listConfig(w http.ResponseWriter, r *http.Request) {
	type row struct {
		store.Revision
		Role string `json:"role"`
	}
	out := []row{}
	scope := r.URL.Query().Get("scope")
	for _, rev := range s.d.Config.ActiveAll() {
		if scope != "" && rev.Scope != scope {
			continue
		}
		if strings.HasPrefix(rev.Object, config.ObjSkillPrefix) {
			rev.Content = nil // skills are listed by the skills endpoints
		}
		out = append(out, row{Revision: rev, Role: objectRole(rev.Object)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"objects": out})
}

func scopeObject(r *http.Request) (scope, object string, err error) {
	q := r.URL.Query()
	scope, object = q.Get("scope"), q.Get("object")
	if scope == "" {
		scope = store.ScopeOrg
	}
	if !validScope(scope) || object == "" {
		return "", "", bad("scope must be org or repo:<forge/owner/name>, and object is required")
	}
	return scope, object, nil
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	scope, object, err := scopeObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := map[string]any{"role": objectRole(object)}
	rev, ok := s.d.Config.Active(scope, object)
	if ok {
		out["revision"] = rev
	}
	s.factoryFields(r, scope, object, out)
	// A repository that keeps the object in .factory/ has a value, the
	// file's, before its first sync writes a revision.
	if gm, _ := out["git_managed"].(bool); !ok && !gm {
		s.fail(w, r, store.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// putConfig stores a new revision of an object and activates it. The change
// is live at once on every replica, for sessions that start from now on.
func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	scope, object, err := scopeObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	id := identity(r)
	if strings.HasPrefix(object, config.ObjSkillPrefix) {
		s.fail(w, r, bad("skills change through drafts: create a draft, test it, then activate it"))
		return
	}
	if !id.Can(objectRole(object)) {
		s.fail(w, r, fmt.Errorf("%w: changing %s needs the %s role", errForbidden, object, objectRole(object)))
		return
	}
	var in struct {
		Content json.RawMessage `json:"content"`
		Message string          `json:"message"`
		// BaseRevision is the revision the change was made from. When it
		// is given and another revision is active, the write is refused
		// with 409 (kojo limits set reads, changes and writes back).
		BaseRevision string `json:"base_revision"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.guard(r.Context(), id, scope, object, in.Content, nil); err != nil {
		s.fail(w, r, err)
		return
	}
	// A setting the repository keeps in .factory/ is proposed as a pull
	// request; base_revision does not apply to it (§17.9).
	if s.proposeToGit(w, r, scope, object, in.Content, in.Message) {
		return
	}
	var rev *store.Revision
	if in.BaseRevision != "" {
		rev, err = s.d.Config.PutRawIf(r.Context(), in.BaseRevision, scope, object, in.Content, id.Actor(), in.Message)
	} else {
		rev, err = s.d.Config.PutRaw(r.Context(), scope, object, in.Content, id.Actor(), in.Message)
	}
	switch {
	case errors.Is(err, config.ErrUnchanged):
		writeJSON(w, http.StatusOK, map[string]any{"revision": rev, "changed": false})
	case err != nil && strings.HasPrefix(err.Error(), "config: "):
		s.fail(w, r, bad(strings.TrimPrefix(err.Error(), "config: ")))
	case err != nil:
		s.fail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"revision": rev, "changed": true})
	}
}

// guard refuses changes that an object's role alone does not cover. mcp
// holds the settings/mcp objects, by scope, that the same change writes (a
// config document's), which a settings/knowledge source may name.
func (s *Server) guard(ctx context.Context, id *Identity, scope, object string, content []byte, mcp map[string]config.MCPSettings) error {
	switch object {
	case config.ObjRepos:
		var next config.Repos
		if json.Unmarshal(content, &next) != nil {
			return nil // PutRaw reports the decoding error
		}
		cur := s.d.Config.Snapshot("").Repos
		for repo, e := range next.Repos {
			// Operators enable repositories; only an admin opts one into
			// auto-merge.
			if e.AllowAutoMerge && !cur.Repos[repo].AllowAutoMerge && !id.Can(config.RoleAdmin) {
				return fmt.Errorf("%w: allowing auto-merge on %s needs the admin role", errForbidden, repo)
			}
			// A repository is only enabled once its default branch is
			// protected: draft pull requests are a safeguard only where
			// nothing can be pushed past them.
			if e.Enabled && !cur.Repos[repo].Enabled {
				if err := s.requireProtection(ctx, repo); err != nil {
					return err
				}
			}
		}
	case config.ObjAgents:
		// An engine's key goes to its base_url: https only outside dev
		// mode, which the object's own validation cannot see.
		var next config.AgentSettings
		if json.Unmarshal(content, &next) != nil {
			return nil
		}
		for _, name := range slices.Sorted(maps.Keys(next.Engines)) {
			if err := next.Engines[name].CheckBaseURL(s.d.Boot.Dev); err != nil {
				return bad(fmt.Sprintf("engines.%s: %v", name, err))
			}
		}
	case config.ObjRBAC:
		// An admin cannot lock everyone out, themselves included.
		var next config.RBAC
		if json.Unmarshal(content, &next) != nil {
			return nil
		}
		admins := 0
		for email := range next.Users {
			if config.RoleAtLeast(next.RolesOf(email), config.RoleAdmin) {
				admins++
			}
		}
		for _, t := range next.Teams {
			if config.RoleAtLeast(t.Roles, config.RoleAdmin) {
				admins += len(t.Members)
			}
		}
		// An admin API token is a way back in; any other token is not.
		for _, t := range s.d.Boot.Server.Auth.Tokens {
			if t.Role == config.RoleAdmin {
				admins++
			}
		}
		if admins == 0 && scope == store.ScopeOrg {
			return bad("this would leave no admin: keep at least one user with the admin role")
		}
	case config.ObjKnowledge:
		// Decoding cannot see the scope: flags are the organization's,
		// git a repository's, and a source is a url server of the
		// servers the scope's sessions see.
		var next config.KnowledgeSettings
		if json.Unmarshal(content, &next) != nil {
			return nil
		}
		var problems []string
		if err := next.ValidateFor(scope); err != nil {
			problems = append(problems, err.Error())
		}
		repo := "" // the org's servers
		if r, ok := strings.CutPrefix(scope, "repo:"); ok {
			repo = r
		}
		for _, err := range next.CheckSources(s.d.Config.MCPWith(repo, mcp)) {
			problems = append(problems, err.Error())
		}
		if len(problems) > 0 {
			// With the object's own errors, which PutRaw would report
			// next, so that one answer names them all.
			if err := next.Validate(); err != nil {
				problems = append(problems, strings.Split(err.Error(), "\n")...)
			}
			return bad(fmt.Sprintf("settings/knowledge of %s: %s", scope, strings.Join(problems, "; ")))
		}
	}
	return nil
}

// documentMCP returns the settings/mcp objects of a config document, by
// scope. One that does not decode is left out: applying the document
// refuses it.
func documentMCP(e *config.Export) map[string]config.MCPSettings {
	out := map[string]config.MCPSettings{}
	for _, o := range e.Objects {
		if o.Object != config.ObjMCP {
			continue
		}
		b, err := json.Marshal(o.Content)
		if err != nil {
			continue
		}
		var v config.MCPSettings
		if json.Unmarshal(b, &v) == nil {
			out[o.Scope] = v
		}
	}
	return out
}

// requireProtection refuses to enable a repository whose default branch is
// not protected. Development mode skips it, so a local forge works as it
// comes.
func (s *Server) requireProtection(ctx context.Context, repoID string) error {
	if s.d.Boot.Dev {
		return nil
	}
	repo, err := skills.ParseRepoID(repoID)
	if err != nil {
		return bad(err.Error())
	}
	f, ok := s.d.Forges[repo.Forge]
	if !ok {
		return bad(fmt.Sprintf("cannot enable %s: the forge %s is not configured", repoID, repo.Forge))
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return bad(fmt.Sprintf("cannot enable %s: %v", repoID, err))
	}
	prot, err := f.BranchProtection(ctx, repo, info.DefaultBranch)
	if err != nil {
		return bad(fmt.Sprintf("cannot enable %s: reading the protection of %s: %v", repoID, info.DefaultBranch, err))
	}
	if !prot.Protected {
		return bad(fmt.Sprintf("cannot enable %s: protect its default branch %s first", repoID, info.DefaultBranch))
	}
	return nil
}

func (s *Server) listRevisions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	list, err := s.d.Store.ListRevisions(r.Context(), q.Get("scope"), q.Get("object"), min(intParam(r, "limit", 50), 200))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if list == nil {
		list = []store.Revision{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"revisions": list})
}

func (s *Server) getRevision(w http.ResponseWriter, r *http.Request) {
	rev, err := s.d.Store.GetRevision(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rev)
}

// activateRevision is rollback: it makes an earlier revision the active one.
// Nothing is deleted, so a rollback can itself be rolled back.
func (s *Server) activateRevision(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := identity(r)
	rev, err := s.d.Store.GetRevision(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	role := objectRole(rev.Object)
	if strings.HasPrefix(rev.Object, config.ObjSkillPrefix) {
		role = config.RoleOperator
	}
	if !id.Can(role) {
		s.fail(w, r, fmt.Errorf("%w: rolling back %s needs the %s role", errForbidden, rev.Object, role))
		return
	}
	// An old revision is checked against today's rules before it comes back.
	if _, err := config.DecodeObject(rev.Object, rev.Content); err != nil {
		s.fail(w, r, bad("that revision no longer validates: "+err.Error()))
		return
	}
	if strings.HasPrefix(rev.Object, config.ObjSkillPrefix) {
		var f config.SkillFiles
		_ = json.Unmarshal(rev.Content, &f)
		if !f.Deleted {
			if _, errs, limitErrs := s.checkSkill(rev.Scope, f.Files); len(errs)+len(limitErrs) > 0 {
				s.fail(w, r, bad("that revision of the skill is no longer allowed: "+strings.Join(append(errs, limitErrs...), "; ")))
				return
			}
		}
	} else {
		if err := s.guard(ctx, id, rev.Scope, rev.Object, rev.Content, nil); err != nil {
			s.fail(w, r, err)
			return
		}
		if s.proposeToGit(w, r, rev.Scope, rev.Object, rev.Content, "roll back to revision "+rev.ID) {
			return
		}
	}
	out, err := s.d.Config.Rollback(ctx, rev.ID, id.Actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": out})
}

// exportConfig writes the whole day-2 state as YAML: what `kojo config
// export` prints.
func (s *Server) exportConfig(w http.ResponseWriter, r *http.Request) {
	e, err := s.d.Config.Export()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if r.URL.Query().Get("format") == "json" {
		writeJSON(w, http.StatusOK, e)
		return
	}
	b, err := yaml.Marshal(e)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(b)
}

// applyConfig loads an export (YAML or JSON). ?dry_run=1 reports what would
// change without writing.
func (s *Server) applyConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		s.fail(w, r, bad(err.Error()))
		return
	}
	var e config.Export
	if err := yaml.Unmarshal(body, &e); err != nil {
		s.fail(w, r, bad("the body is not a config export: "+err.Error()))
		return
	}
	for i := range e.Objects {
		e.Objects[i].Content = jsonable(e.Objects[i].Content)
		if !validScope(e.Objects[i].Scope) {
			s.fail(w, r, bad(fmt.Sprintf("objects[%d]: scope %q is not org or repo:<forge/owner/name>", i, e.Objects[i].Scope)))
			return
		}
	}
	mcp := documentMCP(&e)
	for i, o := range e.Objects {
		content, err := json.Marshal(o.Content)
		if err != nil {
			s.fail(w, r, bad(err.Error()))
			return
		}
		if strings.HasPrefix(o.Object, config.ObjSkillPrefix) {
			// A skill that arrives in an export is held to what a draft is
			// held to before it goes live: its files validate, it is the
			// skill the object names, and its kit stays inside the scope's
			// egress limits.
			var f config.SkillFiles
			if err := json.Unmarshal(content, &f); err != nil {
				s.fail(w, r, bad(fmt.Sprintf("objects[%d] %s: %v", i, o.Object, err)))
				return
			}
			if f.Deleted {
				continue
			}
			sk, errs, limitErrs := s.checkSkill(o.Scope, f.Files)
			if sk != nil && sk.Name != strings.TrimPrefix(o.Object, config.ObjSkillPrefix) {
				errs = append(errs, fmt.Sprintf("SKILL.md names the skill %q", sk.Name))
			}
			if problems := append(errs, limitErrs...); len(problems) > 0 {
				s.fail(w, r, bad(fmt.Sprintf("objects[%d] %s: %s", i, o.Object, strings.Join(problems, "; "))))
				return
			}
			continue
		}
		if err := s.guard(r.Context(), identity(r), o.Scope, o.Object, content, mcp); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	dry := r.URL.Query().Get("dry_run") != ""
	// A repository's object kept in .factory/ becomes a pull request, not a
	// revision. Each is checked (dry run) before anything is written.
	proposals, err := s.takeProposals(r, &e)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	res, err := s.d.Config.Apply(r.Context(), &e, identity(r).Actor(), dry)
	if err != nil {
		s.fail(w, r, bad(err.Error()))
		return
	}
	if res == nil {
		res = []config.ApplyResult{}
	}
	prs, err := s.applyProposals(r, proposals, dry)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dry_run": dry, "results": res, "pull_requests": prs})
}

// jsonable converts the map[any]any values a YAML decoder can produce into
// what encoding/json accepts.
func jsonable(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = jsonable(e)
		}
		return t
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			m[fmt.Sprint(k)] = jsonable(e)
		}
		return m
	case []any:
		for i, e := range t {
			t[i] = jsonable(e)
		}
		return t
	}
	return v
}
