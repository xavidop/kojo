package dashboard

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
)

// A repository's merge policy and schedules that the repository keeps in
// .factory/ are edited through pull requests (§17.9): every writer of the
// API asks the core first, and writes a revision only when the object is
// not git-managed.

// proposeToGit sends an edit of a repository's settings/merge_policy or
// schedules to the core. It reports true when it answered: 202 with the
// pull request, 200 when the file already makes the object, or an error.
// false means the object is not kept in .factory/ and the caller writes a
// revision as before.
func (s *Server) proposeToGit(w http.ResponseWriter, r *http.Request, scope, object string, content json.RawMessage, message string) bool {
	repo, ok := core.FactoryObject(scope, object)
	if !ok || s.d.Engine == nil {
		return false
	}
	res, err := s.d.Engine.ProposeFactoryChange(r.Context(), core.FactoryProposal{
		Repo: repo, Object: object, Content: content, Actor: identity(r).Actor(), Message: message,
	})
	switch {
	case err != nil:
		s.fail(w, r, err)
	case !res.GitManaged:
		return false
	case res.Unchanged:
		writeJSON(w, http.StatusOK, map[string]any{"changed": false, "git_managed": true})
	default:
		writeJSON(w, http.StatusAccepted, factoryAnswer(res))
	}
	return true
}

// factoryAnswer is the answer to an edit that opened or updated a pull
// request.
func factoryAnswer(res *core.FactoryResult) map[string]any {
	out := map[string]any{"updated": res.Updated}
	if res.PullRequest != nil {
		out["pull_request"] = map[string]any{"number": res.PullRequest.Number, "url": res.PullRequest.HTMLURL}
	}
	if len(res.Notes) > 0 {
		out["notes"] = res.Notes
	}
	return out
}

// factoryFields adds git_managed, file (the object the default branch's
// file makes) and pending to the answer of GET /config/object for a
// repository's merge policy or schedules. A forge that does not answer
// leaves them out.
func (s *Server) factoryFields(r *http.Request, scope, object string, out map[string]any) {
	repo, ok := core.FactoryObject(scope, object)
	if !ok || s.d.Engine == nil {
		return
	}
	st, err := s.d.Engine.FactoryState(r.Context(), repo, object)
	if err != nil {
		s.d.Log.Warn("factory state", "repo", repo, "object", object, "err", err)
		return
	}
	out["git_managed"] = st.GitManaged
	if st.File != nil {
		out["file"] = st.File
	}
	if st.Pending != nil {
		out["pending"] = st.Pending
	}
}

// proposal is an object of an applied export that a repository keeps in
// .factory/, with what its dry run found.
type proposal struct {
	scope, object, repo string
	content             json.RawMessage
	dry                 *core.FactoryResult
}

// proposalRow is one pull request in the answer of POST /config/apply.
// Action is opened, updated or unchanged; with dry_run open, update or
// unchanged. Number and URL are the pull request's, or the pending one's.
type proposalRow struct {
	Scope  string   `json:"scope"`
	Object string   `json:"object"`
	Action string   `json:"action"`
	Number int      `json:"number,omitempty"`
	URL    string   `json:"url,omitempty"`
	Notes  []string `json:"notes,omitempty"`
}

// takeProposals takes the git-managed objects out of an export, after a dry
// run of each: an error answers before anything is written.
func (s *Server) takeProposals(r *http.Request, e *config.Export) ([]proposal, error) {
	if s.d.Engine == nil {
		return nil, nil
	}
	var out []proposal
	kept := e.Objects[:0:0]
	for _, o := range e.Objects {
		repo, ok := core.FactoryObject(o.Scope, o.Object)
		if !ok {
			kept = append(kept, o)
			continue
		}
		content, err := json.Marshal(o.Content)
		if err != nil {
			return nil, bad(err.Error())
		}
		// An object as its live revision has it (an export applied again)
		// is unchanged, as for any other object: proposing it would revert
		// what kōjō's open pull request changes.
		if cur, ok := s.d.Config.Active(o.Scope, o.Object); ok && sameJSON(cur.Content, content) {
			kept = append(kept, o)
			continue
		}
		res, err := s.d.Engine.ProposeFactoryChange(r.Context(), core.FactoryProposal{
			Repo: repo, Object: o.Object, Content: content, Actor: identity(r).Actor(), Message: "kojo config apply", DryRun: true,
		})
		if err != nil {
			return nil, err
		}
		if !res.GitManaged {
			kept = append(kept, o)
			continue
		}
		out = append(out, proposal{scope: o.Scope, object: o.Object, repo: repo, content: content, dry: res})
	}
	e.Objects = kept
	return out, nil
}

// applyProposals opens or updates the pull requests of an apply, or with
// dry says what it would do. The revisions an apply wrote before an error
// here stay; applying again is idempotent.
func (s *Server) applyProposals(r *http.Request, proposals []proposal, dry bool) ([]proposalRow, error) {
	rows := []proposalRow{}
	for _, p := range proposals {
		res := p.dry
		if !dry {
			var err error
			res, err = s.d.Engine.ProposeFactoryChange(r.Context(), core.FactoryProposal{
				Repo: p.repo, Object: p.object, Content: p.content, Actor: identity(r).Actor(), Message: "kojo config apply",
			})
			if err != nil {
				return nil, err
			}
		}
		row := proposalRow{Scope: p.scope, Object: p.object, Notes: res.Notes}
		switch {
		case res.Unchanged:
			row.Action = "unchanged"
		case res.Updated && dry:
			row.Action = "update"
		case res.Updated:
			row.Action = "updated"
		case dry:
			row.Action = "open"
		default:
			row.Action = "opened"
		}
		if res.PullRequest != nil {
			row.Number, row.URL = res.PullRequest.Number, res.PullRequest.HTMLURL
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// moveToFactory is POST /repos/<forge/owner/name>/factory: one pull request
// that moves the repository's merge policy and schedules into .factory/.
// The ID may come with plain or escaped slashes.
func (s *Server) moveToFactory(w http.ResponseWriter, r *http.Request) {
	repo, ok := strings.CutSuffix(r.PathValue("path"), "/factory")
	if !ok || repo == "" {
		writeError(w, http.StatusNotFound, "no such API endpoint")
		return
	}
	if s.d.Engine == nil {
		writeError(w, http.StatusServiceUnavailable, "the engine is not running")
		return
	}
	mv, err := s.d.Engine.MoveFactory(r.Context(), repo, identity(r).Actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"pull_request": map[string]any{"number": mv.PullRequest.Number, "url": mv.PullRequest.HTMLURL},
		"created":      nonNil(mv.Created),
		"left_alone":   nonNil(mv.LeftAlone),
	})
}

// sameJSON compares two JSON documents as config.Manager does when it
// decides that applied content is unchanged.
func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ca, _ := json.Marshal(x)
	cb, _ := json.Marshal(y)
	return bytes.Equal(ca, cb)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// factoryReads bounds the repositories GET /repos?factory=1 reads at once.
const factoryReads = 8

// readFactoryFiles reads .factory/ of each configured repository, at most
// factoryReads at once: the state, or the error's text.
func (s *Server) readFactoryFiles(r *http.Request, ids []string) (map[string]*core.FactoryFiles, map[string]string) {
	states, problems := map[string]*core.FactoryFiles{}, map[string]string{}
	if s.d.Engine == nil {
		return states, problems
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, factoryReads)
	for _, id := range ids {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			f, err := s.d.Engine.FactoryFiles(r.Context(), id)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				problems[id] = err.Error()
				return
			}
			states[id] = f
		})
	}
	wg.Wait()
	return states, problems
}
