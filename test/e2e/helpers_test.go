//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// stack is where the running dev stack is.
type stack struct {
	kojoURL, kojoToken       string
	repo, owner, name        string // forgejo/<owner>/<name>, and its two parts
	forgejoURL, forgejoToken string
	bot                      string
	slackmockURL             string
}

// env returns the variable, or skips the test naming it.
func env(t *testing.T, name string) string {
	t.Helper()
	v := strings.TrimRight(os.Getenv(name), "/")
	if v == "" {
		t.Skipf("%s is not set: the dev stack is not up (make dev-sbx, then make e2e); this scenario did not run", name)
	}
	return v
}

// theStack reads the stack from the environment. slack says whether the
// test needs the Slack mock too.
func theStack(t *testing.T, slack bool) stack {
	t.Helper()
	s := stack{
		kojoURL: env(t, "KOJO_E2E_URL"), kojoToken: env(t, "KOJO_E2E_TOKEN"), repo: env(t, "KOJO_E2E_REPO"),
		forgejoURL: env(t, "KOJO_E2E_FORGEJO_URL"), forgejoToken: env(t, "KOJO_E2E_FORGEJO_TOKEN"), bot: env(t, "KOJO_E2E_BOT"),
	}
	parts := strings.Split(s.repo, "/")
	require.Len(t, parts, 3, "KOJO_E2E_REPO must be forgejo/<owner>/<name>, got %q", s.repo)
	require.Equal(t, "forgejo", parts[0], "KOJO_E2E_REPO must name a Forgejo repository")
	s.owner, s.name = parts[1], parts[2]
	if slack {
		s.slackmockURL = env(t, "KOJO_E2E_SLACKMOCK_URL")
	}
	return s
}

var httpClient = &http.Client{Timeout: 30 * time.Second}

// call sends a JSON request and decodes the JSON answer into out (when out
// is not nil). It returns the status code and the raw body.
func call(t *testing.T, method, url, auth string, in, out any) (int, []byte) {
	t.Helper()
	return callWith(t, method, url, auth, nil, in, out)
}

// callWith is call with more request headers.
func callWith(t *testing.T, method, url, auth string, headers map[string]string, in, out any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		require.NoError(t, err)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, body)
	require.NoError(t, err)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	require.NoError(t, err, "%s %s", method, url)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if out != nil && resp.StatusCode < 300 {
		require.NoError(t, json.Unmarshal(raw, out), "%s %s answered %s", method, url, raw)
	}
	return resp.StatusCode, raw
}

// kojo calls kōjō's API and requires a 2xx answer.
func (s stack) kojo(t *testing.T, method, path string, in, out any) {
	t.Helper()
	code, raw := call(t, method, s.kojoURL+"/api/v1"+path, "Bearer "+s.kojoToken, in, out)
	require.Less(t, code, 300, "%s %s: HTTP %d: %s", method, path, code, raw)
}

// forgejo calls Forgejo's API as the maintainer and requires a 2xx answer.
func (s stack) forgejo(t *testing.T, method, path string, in, out any) {
	t.Helper()
	code, raw := call(t, method, s.forgejoURL+"/api/v1"+path, "token "+s.forgejoToken, in, out)
	require.Less(t, code, 300, "forgejo %s %s: HTTP %d: %s", method, path, code, raw)
}

// forgejoAs calls Forgejo's API as another user, through the Sudo header
// the maintainer's site-admin token may send, and requires a 2xx answer.
func (s stack) forgejoAs(t *testing.T, user, method, path string, in, out any) {
	t.Helper()
	code, raw := callWith(t, method, s.forgejoURL+"/api/v1"+path, "token "+s.forgejoToken, map[string]string{"Sudo": user}, in, out)
	require.Less(t, code, 300, "forgejo as %s: %s %s: HTTP %d: %s", user, method, path, code, raw)
}

// repoPath is the repository's path in Forgejo's API.
func (s stack) repoPath() string { return "/repos/" + s.owner + "/" + s.name }

// session is what the tests read of a session.
type session struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Repo    string `json:"repo"`
	Surface string `json:"surface"`
	Trigger string `json:"trigger"`
	Error   string `json:"error"`
	Request struct {
		Number int    `json:"number"`
		Text   string `json:"text"`
		Actor  struct {
			ID      string `json:"id"`
			Trusted bool   `json:"trusted"`
		} `json:"actor"`
		Thread *struct {
			Channel  string `json:"channel"`
			ThreadID string `json:"thread_id"`
		} `json:"thread"`
		Campaign string `json:"campaign"`
		Alert    *struct {
			Source   string `json:"source"`
			IssueID  string `json:"issue_id"`
			ShortID  string `json:"short_id"`
			URL      string `json:"url"`
			Project  string `json:"project"`
			Count    int    `json:"count"`
			Delivery string `json:"delivery"`
		} `json:"alert"`
	} `json:"request"`
	Revisions map[string]string `json:"revisions"`
	Result    struct {
		Outcome  string            `json:"outcome"`
		Summary  string            `json:"summary"`
		Report   string            `json:"report"`
		Branch   string            `json:"branch"`
		PRNumber int               `json:"pr_number"`
		PRURL    string            `json:"pr_url"`
		Round    int               `json:"round"`
		Commit   string            `json:"commit"`
		Passed   bool              `json:"passed"`
		Outputs  map[string]string `json:"outputs"`
	} `json:"result"`
}

func (s session) done() bool {
	switch s.Status {
	case "succeeded", "failed", "cancelled", "canceled":
		return true
	}
	return false
}

// waitSession polls the newest sessions until one that match accepts has
// ended, and returns it. On a timeout it fails with what it saw last.
func (s stack) waitSession(t *testing.T, what string, match func(session) bool) session {
	t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	last := "no session matched"
	for time.Now().Before(deadline) {
		var list struct {
			Sessions []session `json:"sessions"`
		}
		s.kojo(t, http.MethodGet, "/sessions?limit=50", nil, &list)
		for _, ses := range list.Sessions {
			if !match(ses) {
				continue
			}
			if ses.done() {
				return ses
			}
			last = fmt.Sprintf("session %s is %s", ses.ID, ses.Status)
		}
		time.Sleep(time.Second)
	}
	require.FailNow(t, "timed out waiting for "+what, last)
	return session{}
}

// step is one step of a session's replay.
type step struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

func (s stack) steps(t *testing.T, id string) []step {
	t.Helper()
	var out struct {
		Steps []step `json:"steps"`
	}
	s.kojo(t, http.MethodGet, "/sessions/"+id+"/steps", nil, &out)
	return out.Steps
}

// hasStep reports whether the steps hold one of that kind and name.
func hasStep(steps []step, kind, name string) bool {
	for _, st := range steps {
		if st.Kind == kind && st.Name == name {
			return true
		}
	}
	return false
}

// auditActions returns the actions recorded for a session, oldest first.
func (s stack) auditActions(t *testing.T, sessionID string) []string {
	t.Helper()
	var out struct {
		Entries []struct {
			Action string `json:"action"`
		} `json:"entries"`
	}
	s.kojo(t, http.MethodGet, "/audit?limit=200&session="+sessionID, nil, &out)
	actions := make([]string, 0, len(out.Entries))
	for i := len(out.Entries) - 1; i >= 0; i-- {
		actions = append(actions, out.Entries[i].Action)
	}
	return actions
}

// enableRepo makes sure the demo repository is enabled in kōjō, which is a
// day-2 setting. It keeps the other repositories as they are.
func (s stack) enableRepo(t *testing.T) {
	t.Helper()
	s.enableRepos(t, s.repo)
}

// enableRepos makes sure each repository is enabled in kōjō, keeping the
// rest of the repos object as it is.
func (s stack) enableRepos(t *testing.T, ids ...string) {
	t.Helper()
	s.editRepos(t, "e2e: enable "+strings.Join(ids, ", "), func(repos map[string]map[string]any) {
		for _, id := range ids {
			if repos[id] == nil {
				repos[id] = map[string]any{}
			}
			repos[id]["enabled"] = true
		}
	})
}

// editRepos changes the org's repos object with edit and saves it when that
// changed anything. Nothing else of the object changes.
func (s stack) editRepos(t *testing.T, message string, edit func(map[string]map[string]any)) {
	t.Helper()
	var repos map[string]map[string]any
	if _, content, ok := s.object(t, "org", "repos"); ok {
		raw, err := json.Marshal(content["repos"])
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &repos))
	}
	if repos == nil {
		repos = map[string]map[string]any{}
	}
	before, err := json.Marshal(repos)
	require.NoError(t, err)
	edit(repos)
	after, err := json.Marshal(repos)
	require.NoError(t, err)
	if !bytes.Equal(before, after) {
		s.putObject(t, "org", "repos", map[string]any{"repos": repos}, message)
	}
}

// objectPath is the API path of one day-2 object.
func objectPath(scope, object string) string {
	return "/config/object?scope=" + url.QueryEscape(scope) + "&object=" + url.QueryEscape(object)
}

// object reads the active revision of a day-2 object: its ID and content.
// ok is false when the scope has none.
func (s stack) object(t *testing.T, scope, object string) (id string, content map[string]any, ok bool) {
	t.Helper()
	var out struct {
		Revision struct {
			ID      string         `json:"id"`
			Content map[string]any `json:"content"`
		} `json:"revision"`
	}
	code, raw := call(t, http.MethodGet, s.kojoURL+"/api/v1"+objectPath(scope, object), "Bearer "+s.kojoToken, nil, &out)
	if code == http.StatusNotFound {
		return "", nil, false
	}
	require.Equal(t, http.StatusOK, code, "GET %s %s: %s", scope, object, raw)
	return out.Revision.ID, out.Revision.Content, true
}

// putObject saves a day-2 object, which makes it active at once, and
// returns the ID of the active revision.
func (s stack) putObject(t *testing.T, scope, object string, content any, message string) string {
	t.Helper()
	var out struct {
		Revision struct {
			ID string `json:"id"`
		} `json:"revision"`
	}
	s.kojo(t, http.MethodPut, objectPath(scope, object), map[string]any{"content": content, "message": message}, &out)
	return out.Revision.ID
}

// keepObject restores a day-2 object at the end of the test: the revision
// that is active now becomes active again, or, when the scope has none,
// reset is saved (the content that means "nothing here").
func (s stack) keepObject(t *testing.T, scope, object string, reset any) {
	t.Helper()
	id, _, ok := s.object(t, scope, object)
	t.Cleanup(func() {
		if ok {
			s.kojo(t, http.MethodPost, "/revisions/"+id+"/activate", nil, nil)
			return
		}
		s.putObject(t, scope, object, reset, "e2e: put back what the test changed")
	})
}

// eventually calls check every half second until it returns true or the
// time is up, and then fails with what describe says about the last state.
func eventually(t *testing.T, within time.Duration, what string, check func() bool, describe func() string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if check() {
			return
		}
		if time.Now().After(deadline) {
			require.FailNow(t, "timed out waiting for "+what, describe())
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// forgejoRepo makes sure the maintainer has a repository called name with a
// copy of the demo repository's program, its tests and AGENTS.md on main,
// administered by the bot, as scripts/dev-seed-forgejo.sh sets up the demo
// one. It returns the repository's ID in kōjō (forgejo/<owner>/<name>).
func (s stack) forgejoRepo(t *testing.T, name string) string {
	t.Helper()
	path := "/repos/" + s.owner + "/" + name
	code, raw := call(t, http.MethodGet, s.forgejoURL+"/api/v1"+path, "token "+s.forgejoToken, nil, nil)
	if code == http.StatusNotFound {
		s.forgejo(t, http.MethodPost, "/user/repos", map[string]any{
			"name": name, "auto_init": true, "default_branch": "main", "private": false,
			"description": "A copy of the demo program, for the campaign scenario of test/e2e.",
		}, nil)
		var files []map[string]string
		for _, f := range []string{"lib/mean.sh", "tests/mean_test.sh", "AGENTS.md"} {
			var got struct {
				Content string `json:"content"`
			}
			s.forgejo(t, http.MethodGet, s.repoPath()+"/contents/"+f+"?ref=main", nil, &got)
			require.NotEmpty(t, got.Content, "the demo repository has no %s", f)
			files = append(files, map[string]string{"operation": "create", "path": f, "content": strings.ReplaceAll(got.Content, "\n", "")})
		}
		s.forgejo(t, http.MethodPost, path+"/contents", map[string]any{"branch": "main", "message": "Add mean", "files": files}, nil)
	} else {
		require.Equal(t, http.StatusOK, code, "forgejo GET %s: %s", path, raw)
	}
	s.forgejo(t, http.MethodPut, path+"/collaborators/"+s.bot, map[string]any{"permission": "admin"}, nil)
	return "forgejo/" + s.owner + "/" + name
}

// pullRequest is what the tests read of a Forgejo pull request.
type pullRequest struct {
	Number int    `json:"number"`
	Draft  bool   `json:"draft"`
	State  string `json:"state"`
	Merged bool   `json:"merged"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// closePullRequest closes a pull request kōjō opened in repo (owner/name)
// and deletes its branch, so the forge is left as it was.
func (s stack) closePullRequest(t *testing.T, repo string, number int, branch string) {
	t.Helper()
	s.forgejo(t, http.MethodPatch, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), map[string]any{"state": "closed"}, nil)
	if branch != "" {
		s.forgejo(t, http.MethodDelete, "/repos/"+repo+"/branches/"+url.PathEscape(branch), nil, nil)
	}
}

// sessionByID reads one session.
func (s stack) sessionByID(t *testing.T, id string) session {
	t.Helper()
	var out session
	s.kojo(t, http.MethodGet, "/sessions/"+id, nil, &out)
	return out
}
