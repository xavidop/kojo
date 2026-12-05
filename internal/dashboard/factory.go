package dashboard

import (
	"encoding/json"
	"net/http"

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

// factoryFields adds git_managed and pending to the answer of GET
// /config/object for a repository's merge policy or schedules. A forge that
// does not answer leaves them out.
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
	if st.Pending != nil {
		out["pending"] = st.Pending
	}
}
