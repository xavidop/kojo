//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Sentry projects the scenario maps to the demo repository. The dev
// stacks' kojo.yaml has alerts.sentry with the organization test-org and
// the fake API of test/sentrymock, whose short IDs are E2E-<issue ID>.
const (
	sentryOrg       = "test-org"
	sentryProject   = "kojo-e2e"
	sentryReporting = "kojo-e2e-report"
	sentryShortID   = "E2E-"
)

// alertDelivery is one webhook delivery of a Sentry alert rule, as Sentry
// sends it: the body and the headers.
type alertDelivery struct {
	body      []byte
	requestID string
	resource  string
}

// newAlert builds an event_alert delivery from the documented example of
// internal/surfaces/sentry/testdata, for a new issue of project: an
// ArithmeticError raised in lib/mean.sh of the demo program.
func newAlert(t *testing.T, project string) (alertDelivery, string) {
	t.Helper()
	raw, err := os.ReadFile("../../internal/surfaces/sentry/testdata/event_alert.json")
	require.NoError(t, err)
	var p map[string]any
	require.NoError(t, json.Unmarshal(raw, &p))
	ev := p["data"].(map[string]any)["event"].(map[string]any)

	issueID := strconv.FormatInt(time.Now().UnixNano()/1000, 10)
	eventID := randomHex(t, 16)
	ev["event_id"] = eventID
	ev["issue_id"] = issueID
	ev["url"] = fmt.Sprintf("https://sentry.io/api/0/projects/%s/%s/events/%s/", sentryOrg, project, eventID)
	ev["web_url"] = fmt.Sprintf("https://sentry.io/organizations/%s/issues/%s/events/%s/", sentryOrg, issueID, eventID)
	ev["title"] = "ArithmeticError: division by zero"
	ev["culprit"] = "mean in lib/mean.sh"
	ev["environment"] = "production"
	ev["exception"] = map[string]any{"values": []any{map[string]any{
		"type": "ArithmeticError", "value": "division by zero",
		"stacktrace": map[string]any{"frames": []any{
			map[string]any{"filename": "tests/mean_test.sh", "function": "check", "lineno": 4, "in_app": true,
				"context_line": `  got=$(sh lib/mean.sh "$@" 2>&1)`},
			map[string]any{"filename": "lib/mean.sh", "function": "mean", "lineno": 5, "in_app": true,
				"pre_context": []any{`for n in "$@"; do`, "  sum=$((sum + n))", "done"}, "context_line": "echo $((sum / $#))"},
		}},
	}}}
	body, err := json.Marshal(p)
	require.NoError(t, err)
	return alertDelivery{body: body, requestID: randomUUID(t), resource: "event_alert"}, issueID
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

func randomUUID(t *testing.T) string {
	h := randomHex(t, 16)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// send delivers the alert to kōjō's Sentry webhook, signed with secret as
// Sentry signs it (the hex HMAC-SHA256 of the body), and returns the status
// and the answer.
func (s stack) send(t *testing.T, d alertDelivery, secret string) (int, string) {
	t.Helper()
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(d.body)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.kojoURL+"/webhooks/sentry", bytes.NewReader(d.body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sentry-Hook-Resource", d.resource)
	req.Header.Set("Sentry-Hook-Signature", hex.EncodeToString(m.Sum(nil)))
	req.Header.Set("Sentry-Hook-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
	req.Header.Set("Request-ID", d.requestID)
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(raw)
}

// alertSessions lists the sessions an alert of that issue started.
func (s stack) alertSessions(t *testing.T, issueID string) []session {
	t.Helper()
	var list struct {
		Sessions []session `json:"sessions"`
	}
	s.kojo(t, http.MethodGet, "/sessions?limit=200", nil, &list)
	var out []session
	for _, ses := range list.Sessions {
		if ses.Request.Alert != nil && ses.Request.Alert.IssueID == issueID {
			out = append(out, ses)
		}
	}
	return out
}

// staysAt fails unless the issue has exactly n sessions for the whole of
// the time given: what a dropped delivery looks like from the outside, since
// kōjō answers a verified delivery before it acts on it.
func (s stack) staysAt(t *testing.T, issueID string, n int, d time.Duration, why string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		require.Len(t, s.alertSessions(t, issueID), n, why)
		time.Sleep(time.Second)
	}
}

// TestSentryAlert: a Sentry alert rule fires for an error of the demo
// program. kōjō verifies the delivery, reads the issue from Sentry's API
// (the fake one), and a session on the repository the project maps to fixes
// the error in a draft pull request that stays a draft, even where the merge
// policy would merge. The same delivery again starts nothing, a delivery
// with a bad signature is refused, and a project mapped in report mode gets
// a read-only session and no pull request.
func TestSentryAlert(t *testing.T) {
	s := theStack(t, false)
	secret := env(t, "KOJO_E2E_SENTRY_SECRET")
	s.enableRepo(t)

	// The mapping, and a merge policy that would merge: both put back as
	// they were when the test ends.
	t.Cleanup(func() {
		s.editRepos(t, "e2e: remove the alert mapping", func(r map[string]map[string]any) {
			delete(r[s.repo], "alerts")
			delete(r[s.repo], "allow_auto_merge")
		})
	})
	s.editRepos(t, "e2e: map Sentry projects to the demo repository", func(r map[string]map[string]any) {
		r[s.repo]["alerts"] = []any{
			map[string]any{"source": "sentry", "project": sentryProject, "skill": "fix-bug", "max_per_day": 100},
			map[string]any{"source": "sentry", "project": sentryReporting, "mode": "report", "max_per_day": 100},
		}
		r[s.repo]["allow_auto_merge"] = true
	})
	scope := "repo:" + s.repo
	s.keepObject(t, scope, "settings/merge_policy", map[string]any{"inherit": true})
	s.putObject(t, scope, "settings/merge_policy", map[string]any{"mode": "auto_merge"}, "e2e: auto_merge, which an alert's pull request must not follow")

	t.Run("fix", func(t *testing.T) { alertFix(t, s, secret) })
	t.Run("report", func(t *testing.T) { alertReport(t, s, secret) })
	t.Run("refused deliveries", func(t *testing.T) { alertRefused(t, s, secret) })
}

func alertFix(t *testing.T, s stack, secret string) {
	d, issueID := newAlert(t, sentryProject)
	code, body := s.send(t, d, secret)
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, "accepted")
	t.Logf("issue %s, delivery %s", issueID, d.requestID)

	// Delivered again at once: Sentry retries a delivery it thinks failed.
	code, body = s.send(t, d, secret)
	require.Equal(t, http.StatusOK, code, body)

	ses := s.waitSession(t, "the session of the alert", func(x session) bool {
		return x.Request.Alert != nil && x.Request.Alert.IssueID == issueID
	})
	t.Logf("session %s: %s, outcome %s", ses.ID, ses.Status, ses.Result.Outcome)
	require.Equal(t, "succeeded", ses.Status, "session %s failed: %s", ses.ID, ses.Error)
	assert.Equal(t, "alert", ses.Trigger)
	assert.Equal(t, "sentry", ses.Surface)
	assert.Equal(t, s.repo, ses.Repo)
	assert.True(t, ses.Request.Actor.Trusted, "a fix mapping lets the session change code")
	assert.Equal(t, d.requestID, ses.Request.Alert.Delivery)
	assert.Equal(t, sentryProject, ses.Request.Alert.Project)
	// Read from the issue API: the alert itself carries neither.
	assert.Equal(t, sentryShortID+issueID, ses.Request.Alert.ShortID, "kōjō read the issue from Sentry's API")
	assert.Equal(t, 3, ses.Request.Alert.Count)
	assert.Contains(t, ses.Request.Text, "lib/mean.sh", "the stack trace reaches the request")

	assert.Equal(t, "draft_pr_opened", ses.Result.Outcome, "the merge policy says auto_merge, an alert's pull request stays a draft")
	require.Positive(t, ses.Result.PRNumber)
	prPath := fmt.Sprintf("%s/pulls/%d", s.repoPath(), ses.Result.PRNumber)
	var pr pullRequest
	s.forgejo(t, http.MethodGet, prPath, nil, &pr)
	t.Cleanup(func() { s.closePullRequest(t, s.owner+"/"+s.name, pr.Number, pr.Head.Ref) })
	assert.True(t, pr.Draft, "an alert's pull request is a draft")
	assert.False(t, pr.Merged)
	assert.Equal(t, "open", pr.State)
	assert.Equal(t, s.bot, pr.User.Login)
	assert.Contains(t, pr.Body, "stays a draft for a person to review")
	assert.Contains(t, pr.Title, sentryShortID+issueID, "the title starts with the issue's short ID")
	// The description links the issue at the permalink the API gave (its
	// link text is Markdown-escaped).
	assert.Contains(t, pr.Body, "/organizations/"+sentryOrg+"/issues/"+issueID+"/)")

	var commits []struct {
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	s.forgejo(t, http.MethodGet, prPath+"/commits", nil, &commits)
	require.NotEmpty(t, commits)
	assert.Equal(t, "Fix Sentry issue "+sentryShortID+issueID, strings.SplitN(commits[len(commits)-1].Commit.Message, "\n", 2)[0])

	// Delivered again once the work is over: still the one session, and
	// the pull request is still a draft nobody merged.
	code, body = s.send(t, d, secret)
	require.Equal(t, http.StatusOK, code, body)
	s.staysAt(t, issueID, 1, 5*time.Second, "a delivery kōjō handled starts nothing the second time")
	s.forgejo(t, http.MethodGet, prPath, nil, &pr)
	assert.True(t, pr.Draft)
	assert.False(t, pr.Merged)

	var actions []string
	require.Eventually(t, func() bool {
		actions = s.auditActions(t, ses.ID)
		return len(actions) > 0 && actions[len(actions)-1] == "session.end"
	}, 30*time.Second, 500*time.Millisecond, "the audit log of %s never got its session.end entry: %v", ses.ID, actions)
	assert.Contains(t, actions, "pr.open")
	assert.NotContains(t, actions, "pr.merge")
}

func alertReport(t *testing.T, s stack, secret string) {
	d, issueID := newAlert(t, sentryReporting)
	code, body := s.send(t, d, secret)
	require.Equal(t, http.StatusOK, code, body)

	ses := s.waitSession(t, "the session of the report alert", func(x session) bool {
		return x.Request.Alert != nil && x.Request.Alert.IssueID == issueID
	})
	require.Equal(t, "succeeded", ses.Status, "session %s failed: %s", ses.ID, ses.Error)
	assert.Equal(t, "alert", ses.Trigger)
	assert.False(t, ses.Request.Actor.Trusted, "a report mapping runs a read-only session")
	assert.Zero(t, ses.Result.PRNumber, "report mode opens no pull request")
	assert.Empty(t, ses.Result.Branch)
	if !live {
		assert.Contains(t, ses.Result.Summary+ses.Result.Report, "Report only")
	}
	for _, st := range s.steps(t, ses.ID) {
		assert.False(t, st.Kind == "surface" && st.Name == "open pull request", "step %s opened a pull request", st.ID)
	}
}

func alertRefused(t *testing.T, s stack, secret string) {
	d, issueID := newAlert(t, sentryProject)

	code, body := s.send(t, d, "not-the-secret")
	assert.Equal(t, http.StatusUnauthorized, code, "a delivery signed with another secret: %s", body)
	d2 := d
	d2.body = append(bytes.Clone(d.body[:len(d.body)-1]), ' ', '}')
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(d.body)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.kojoURL+"/webhooks/sentry", bytes.NewReader(d2.body))
	require.NoError(t, err)
	req.Header.Set("Sentry-Hook-Resource", "event_alert")
	req.Header.Set("Sentry-Hook-Signature", hex.EncodeToString(m.Sum(nil)))
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "a body changed after it was signed")

	// A resource kōjō does not act on is answered and ignored.
	other := d
	other.resource = "issue"
	code, body = s.send(t, other, secret)
	assert.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, "ignored")

	s.staysAt(t, issueID, 0, 3*time.Second, "a refused or ignored delivery starts nothing")
}
