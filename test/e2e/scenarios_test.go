//go:build e2e

package e2e_test

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issueTitle is the title of the demo repository's bug report. The replay
// recordings of testdata/recordings/dev are picked by it.
const issueTitle = "mean crashes when it gets no numbers"

// live says the stack runs on real models (KOJO_LIVE_MODELS=1, the nightly
// run). The scenarios then assert on what happened, and leave out what only
// the recordings fix: the exact wording and the exact files.
var live = os.Getenv("KOJO_LIVE_MODELS") == "1"

// TestIssueToDraftPullRequest is the main flow: a maintainer asks kōjō, in a
// comment on an issue, to fix a bug. The orchestrator delegates to fix-bug,
// the subagent changes the code in a sandbox, the goal critic runs the tests
// there, and the work arrives as a draft pull request with the critic's
// report, plus a comment on the issue.
func TestIssueToDraftPullRequest(t *testing.T) {
	s := theStack(t, false)
	s.enableRepo(t)

	// A new issue per run, so the test can run again on the same stack.
	var issue struct {
		Number int `json:"number"`
	}
	s.forgejo(t, http.MethodPost, s.repoPath()+"/issues", map[string]any{
		"title": issueTitle,
		"body":  "`sh lib/mean.sh` with no arguments fails with a division by zero instead of printing a number.\n\nExpected: `0`.",
	}, &issue)
	require.Positive(t, issue.Number)
	t.Logf("issue #%d", issue.Number)

	// The maintainer mentions the bot. Forgejo delivers the comment to
	// kōjō's webhook, signed.
	s.forgejo(t, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", s.repoPath(), issue.Number),
		map[string]any{"body": "@" + s.bot + " fix this"}, nil)

	ses := s.waitSession(t, fmt.Sprintf("the session of issue #%d", issue.Number), func(x session) bool {
		return x.Repo == s.repo && x.Surface == "forgejo" && x.Request.Number == issue.Number
	})
	t.Logf("session %s: %s, outcome %s", ses.ID, ses.Status, ses.Result.Outcome)

	// The session, as kōjō's API reports it.
	require.Equal(t, "succeeded", ses.Status, "session %s failed: %s", ses.ID, ses.Error)
	assert.Equal(t, "mention", ses.Trigger)
	assert.True(t, ses.Request.Actor.Trusted, "the maintainer owns the repository: the request may change code")
	assert.Equal(t, "draft_pr_opened", ses.Result.Outcome)
	assert.True(t, ses.Result.Passed, "the goal critic accepted the work")
	assert.NotEmpty(t, ses.Result.Outputs["TEST_CMD"], "the subagent recorded how to run the tests")
	if !live {
		assert.Equal(t, "sh tests/mean_test.sh", ses.Result.Outputs["TEST_CMD"])
	}
	assert.Contains(t, ses.Result.Report, "fix-bug")
	assert.Contains(t, ses.Result.Report, "check `package tests pass`: passed", "the critic ran TEST_CMD in the sandbox")
	require.True(t, strings.HasPrefix(ses.Result.Branch, "kojo/"), "kōjō only pushes to kojo/* branches, got %q", ses.Result.Branch)
	require.Positive(t, ses.Result.PRNumber)
	assert.NotEmpty(t, ses.Revisions["org/repos"], "the session records the config revisions it ran with")

	// The forge: the branch, and a draft pull request from it by the bot.
	var branch struct {
		Name string `json:"name"`
	}
	s.forgejo(t, http.MethodGet, s.repoPath()+"/branches/"+url.PathEscape(ses.Result.Branch), nil, &branch)
	assert.Equal(t, ses.Result.Branch, branch.Name)

	var pr struct {
		Draft bool   `json:"draft"`
		State string `json:"state"`
		Body  string `json:"body"`
		User  struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	prPath := fmt.Sprintf("%s/pulls/%d", s.repoPath(), ses.Result.PRNumber)
	s.forgejo(t, http.MethodGet, prPath, nil, &pr)
	t.Cleanup(func() {
		// Leave the forge as it was: no open pull request, no branch, no issue.
		s.forgejo(t, http.MethodPatch, prPath, map[string]any{"state": "closed"}, nil)
		s.forgejo(t, http.MethodDelete, s.repoPath()+"/branches/"+url.PathEscape(ses.Result.Branch), nil, nil)
		s.forgejo(t, http.MethodPatch, fmt.Sprintf("%s/issues/%d", s.repoPath(), issue.Number), map[string]any{"state": "closed"}, nil)
	})
	assert.True(t, pr.Draft, "the merge policy is draft_only: the pull request must be a draft")
	assert.Equal(t, "open", pr.State)
	assert.Equal(t, s.bot, pr.User.Login)
	assert.Equal(t, ses.Result.Branch, pr.Head.Ref)
	assert.Equal(t, "main", pr.Base.Ref)
	assert.Contains(t, pr.Body, "Goal critic", "the pull request carries the goal critic's report")
	assert.Contains(t, pr.Body, "check `package tests pass`: passed")
	assert.Contains(t, pr.Body, fmt.Sprintf("#%d", issue.Number), "the pull request refers to its issue")
	assert.Contains(t, pr.Body, ses.ID)

	var files []struct {
		Filename string `json:"filename"`
	}
	s.forgejo(t, http.MethodGet, prPath+"/files", nil, &files)
	var changed []string
	for _, f := range files {
		changed = append(changed, f.Filename)
	}
	assert.Contains(t, changed, "lib/mean.sh", "the fix is where the bug is")
	if !live {
		assert.ElementsMatch(t, []string{"lib/mean.sh", "tests/mean_test.sh"}, changed, "the fix and its test case, nothing else")
	}

	// The answer on the issue, from the bot.
	var comments []struct {
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	s.forgejo(t, http.MethodGet, fmt.Sprintf("%s/issues/%d/comments", s.repoPath(), issue.Number), nil, &comments)
	answered := false
	for _, c := range comments {
		if c.User.Login == s.bot && (live || strings.Contains(c.Body, "division by zero")) {
			answered = true
		}
	}
	assert.True(t, answered, "the bot comments on the issue with what it did: %+v", comments)

	// The replay: every step ran, in a sandbox, and none failed.
	steps := s.steps(t, ses.ID)
	want := [][2]string{
		{"orchestrator", "orchestrator"},
		{"subagent", "fix-bug"},
		{"sandbox", "create sandbox"},
		{"sandbox", "prepare workspace"},
		{"model", "subagent:fix-bug"},
		{"tool", "set_output"},
		{"critic", "goal critic"},
		{"exec", "check: package tests pass"},
		{"model", "judge:fix-bug"},
		{"merge", "merge policy"},
		{"surface", "open pull request"},
		{"surface", "comment"},
	}
	if !live {
		// The recorded subagent reads, edits and runs the tests itself.
		want = append(want, [2]string{"tool", "read_file"}, [2]string{"tool", "edit_file"}, [2]string{"exec", "exec"})
	}
	for _, w := range want {
		assert.True(t, hasStep(steps, w[0], w[1]), "the session has no %s step named %q", w[0], w[1])
	}
	if !live {
		// A live model may take a wrong turn and recover; a recorded one may not.
		for _, st := range steps {
			assert.Equal(t, "ok", st.Status, "step %s %q: %s", st.Kind, st.Name, st.Error)
		}
	}

	// The audit log: what kōjō did, in order. The session's status changes
	// just before its last entries are written (the sandbox is destroyed,
	// then session.end), so wait for the log to be complete.
	var actions []string
	require.Eventually(t, func() bool {
		actions = s.auditActions(t, ses.ID)
		return len(actions) > 0 && actions[len(actions)-1] == "session.end"
	}, 30*time.Second, 500*time.Millisecond, "the audit log of %s never got its session.end entry: %v", ses.ID, actions)
	next := 0
	for _, want := range []string{"session.start", "sandbox.create", "skill.run", "merge.decide", "pr.open", "comment.post", "session.end"} {
		found := false
		for ; next < len(actions); next++ {
			if actions[next] == want {
				found, next = true, next+1
				break
			}
		}
		require.True(t, found, "the audit log of %s lacks %q after the entries before it: %v", ses.ID, want, actions)
	}
	assert.Contains(t, actions, "sandbox.destroy", "the sandbox is removed when the session ends")
}

// TestSlackMentionGetsThreadedReply: someone mentions kōjō in a Slack
// channel. The mock delivers the event to kōjō, signed like Slack's; kōjō
// answers in the message's thread, which the mock records.
func TestSlackMentionGetsThreadedReply(t *testing.T) {
	s := theStack(t, true)
	s.enableRepo(t)

	channel := fmt.Sprintf("C%d", time.Now().UnixNano())
	var sent struct {
		EventID string `json:"event_id"`
		TS      string `json:"ts"`
	}
	code, raw := call(t, http.MethodPost, s.slackmockURL+"/mock/mention", "",
		map[string]any{"channel": channel, "user": "U1", "text": "what can you do here?"}, &sent)
	require.Equal(t, http.StatusOK, code, "the mock could not deliver the mention to kōjō: %s", raw)
	require.NotEmpty(t, sent.TS)

	ses := s.waitSession(t, "the session of the Slack mention", func(x session) bool {
		return x.Surface == "slack" && x.Request.Thread != nil && x.Request.Thread.Channel == channel
	})
	require.Equal(t, "succeeded", ses.Status, "session %s failed: %s", ses.ID, ses.Error)
	assert.Equal(t, "chat", ses.Trigger)
	assert.Equal(t, "answered", ses.Result.Outcome)
	assert.Equal(t, sent.TS, ses.Request.Thread.ThreadID, "the session is tied to the message's thread")
	assert.False(t, ses.Request.Actor.Trusted, "an unknown Slack user gets read-only answers")

	// What kōjō posted, as the mock recorded it.
	type message struct {
		Channel  string `json:"channel"`
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
		Text     string `json:"text"`
	}
	var replies []message
	deadline := time.Now().Add(30 * time.Second)
	for len(replies) == 0 && time.Now().Before(deadline) {
		var out struct {
			Messages []message `json:"messages"`
		}
		code, raw := call(t, http.MethodGet, s.slackmockURL+"/mock/messages?channel="+channel+"&thread_ts="+sent.TS, "", nil, &out)
		require.Equal(t, http.StatusOK, code, "%s", raw)
		for _, m := range out.Messages {
			if m.ThreadTS == sent.TS {
				replies = append(replies, m)
			}
		}
		if len(replies) == 0 {
			time.Sleep(time.Second)
		}
	}
	require.Len(t, replies, 1, "kōjō answers once, in the thread of the mention")
	assert.Equal(t, channel, replies[0].Channel)
	if !live {
		assert.Contains(t, replies[0].Text, "software factory")
	}
	assert.Contains(t, replies[0].Text, ses.ID, "the reply links to its session")
}

// modelSettings is the day-2 object settings/models.
type modelSettings struct {
	Tiers   map[string]any `json:"tiers"`
	Budgets struct {
		PerSessionUSD float64 `json:"per_session_usd"`
		PerDayUSD     float64 `json:"per_day_usd"`
	} `json:"budgets"`
}

type revision struct {
	ID      string        `json:"id"`
	Active  bool          `json:"active"`
	Author  string        `json:"author"`
	Content modelSettings `json:"content"`
}

// TestDayTwoChangeAppliesLiveAndRollsBack: an operator changes the daily
// budget through the API, as the dashboard does. The change is a new active
// revision at once, the next session runs with it, and activating the
// earlier revision brings the old budget back. kōjō is never restarted.
func TestDayTwoChangeAppliesLiveAndRollsBack(t *testing.T) {
	s := theStack(t, true)
	s.enableRepo(t)
	const object = "/config/object?scope=org&object=settings/models"

	active := func() revision {
		var out struct {
			Revision revision `json:"revision"`
		}
		s.kojo(t, http.MethodGet, object, nil, &out)
		require.True(t, out.Revision.Active)
		return out.Revision
	}
	before := active()
	require.NotEmpty(t, before.ID)

	// Whatever happens below, the stack gets its settings back.
	restored := false
	t.Cleanup(func() {
		if !restored {
			s.kojo(t, http.MethodPost, "/revisions/"+before.ID+"/activate", nil, nil)
		}
	})

	// The change.
	next := before.Content
	next.Budgets.PerDayUSD = before.Content.Budgets.PerDayUSD + 7
	var put struct {
		Changed  bool     `json:"changed"`
		Revision revision `json:"revision"`
	}
	s.kojo(t, http.MethodPut, object, map[string]any{"content": next, "message": "e2e: raise the daily budget"}, &put)
	require.True(t, put.Changed)
	require.NotEqual(t, before.ID, put.Revision.ID, "a change is a new revision")

	// Live: it is the active revision now, without a restart.
	now := active()
	assert.Equal(t, put.Revision.ID, now.ID)
	assert.InDelta(t, next.Budgets.PerDayUSD, now.Content.Budgets.PerDayUSD, 0.001)
	assert.InDelta(t, before.Content.Budgets.PerSessionUSD, now.Content.Budgets.PerSessionUSD, 0.001, "nothing else changed")

	// And in use: a session that starts now records the new revision.
	channel := fmt.Sprintf("C%d", time.Now().UnixNano())
	code, raw := call(t, http.MethodPost, s.slackmockURL+"/mock/mention", "",
		map[string]any{"channel": channel, "user": "U1", "text": "what can you do here?"}, nil)
	require.Equal(t, http.StatusOK, code, "%s", raw)
	ses := s.waitSession(t, "a session after the change", func(x session) bool {
		return x.Surface == "slack" && x.Request.Thread != nil && x.Request.Thread.Channel == channel
	})
	require.Equal(t, "succeeded", ses.Status, "session %s failed: %s", ses.ID, ses.Error)
	assert.Equal(t, put.Revision.ID, ses.Revisions["org/settings/models"], "the session ran with the revision that was just activated")

	// The history holds both revisions.
	var history struct {
		Revisions []revision `json:"revisions"`
	}
	s.kojo(t, http.MethodGet, "/revisions?scope=org&object=settings/models&limit=200", nil, &history)
	ids := map[string]bool{}
	for _, r := range history.Revisions {
		ids[r.ID] = true
	}
	assert.True(t, ids[before.ID] && ids[put.Revision.ID], "the revision history keeps the old and the new revision")

	// Rollback: activate the earlier revision.
	s.kojo(t, http.MethodPost, "/revisions/"+before.ID+"/activate", nil, nil)
	restored = true
	after := active()
	assert.InDelta(t, before.Content.Budgets.PerDayUSD, after.Content.Budgets.PerDayUSD, 0.001, "the old daily budget is back")
	assert.Equal(t, before.ID, after.ID, "rollback makes the earlier revision the active one again")

	// Both the change and the rollback are in the audit log, by the token's name.
	var audit struct {
		Entries []struct {
			Actor  string `json:"actor"`
			Action string `json:"action"`
			Target string `json:"target"`
			Detail struct {
				Revision string `json:"revision"`
			} `json:"detail"`
		} `json:"entries"`
	}
	s.kojo(t, http.MethodGet, "/audit?limit=100", nil, &audit)
	audited := map[string]bool{}
	for _, e := range audit.Entries {
		if e.Target == "org/settings/models" && strings.HasPrefix(e.Actor, "token:") {
			audited[e.Action+" "+e.Detail.Revision] = true
		}
	}
	assert.True(t, audited["config.activate "+put.Revision.ID], "the change is audited: %+v", audit.Entries)
	assert.True(t, audited["config.rollback "+before.ID], "the rollback is audited: %+v", audit.Entries)
}
