//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	} `json:"request"`
	Revisions map[string]string `json:"revisions"`
	Result    struct {
		Outcome  string            `json:"outcome"`
		Summary  string            `json:"summary"`
		Report   string            `json:"report"`
		Branch   string            `json:"branch"`
		PRNumber int               `json:"pr_number"`
		PRURL    string            `json:"pr_url"`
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
	var cur struct {
		Revision struct {
			Content struct {
				Repos map[string]map[string]any `json:"repos"`
			} `json:"content"`
		} `json:"revision"`
	}
	s.kojo(t, http.MethodGet, "/config/object?scope=org&object=repos", nil, &cur)
	repos := cur.Revision.Content.Repos
	if repos == nil {
		repos = map[string]map[string]any{}
	}
	if enabled, _ := repos[s.repo]["enabled"].(bool); enabled {
		return
	}
	if repos[s.repo] == nil {
		repos[s.repo] = map[string]any{}
	}
	repos[s.repo]["enabled"] = true
	s.kojo(t, http.MethodPut, "/config/object?scope=org&object=repos",
		map[string]any{"content": map[string]any{"repos": repos}, "message": "e2e: enable the demo repository"}, nil)
}
