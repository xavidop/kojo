//go:build e2e

package e2e_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// person is the Forgejo account that opens the pull request kōjō commits to.
// The maintainer acts as it through the Sudo header.
const person = "kojo-e2e-ana"

// personMarker picks the orchestrator's recording in
// testdata/recordings/dev/foreign.yaml.
const personMarker = "kojo-e2e-person"

// ensurePerson creates the person's account, once per stack, and gives it
// write access to the demo repository.
func (s stack) ensurePerson(t *testing.T) {
	t.Helper()
	code, raw := call(t, http.MethodGet, s.forgejoURL+"/api/v1/users/"+person, "token "+s.forgejoToken, nil, nil)
	if code == http.StatusNotFound {
		s.forgejo(t, http.MethodPost, "/admin/users", map[string]any{
			"username": person, "email": person + "@example.test", "password": randomHex(t, 16) + "Aa1!",
			"must_change_password": false,
		}, nil)
	} else {
		require.Equal(t, http.StatusOK, code, "forgejo GET /users/%s: %s", person, raw)
	}
	s.forgejo(t, http.MethodPut, s.repoPath()+"/collaborators/"+person, map[string]any{"permission": "write"}, nil)
}

// labelID returns the ID of the repository's label, creating it.
func (s stack) labelID(t *testing.T, name string) int64 {
	t.Helper()
	var labels []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	s.forgejo(t, http.MethodGet, s.repoPath()+"/labels?limit=50", nil, &labels)
	for _, l := range labels {
		if strings.EqualFold(l.Name, name) {
			return l.ID
		}
	}
	var created struct {
		ID int64 `json:"id"`
	}
	s.forgejo(t, http.MethodPost, s.repoPath()+"/labels", map[string]any{"name": name, "color": "#e4572e"}, &created)
	require.Positive(t, created.ID)
	return created.ID
}

// TestCommitsToAPersonsPullRequest: someone with write access opens a pull
// request, a maintainer puts the kojo:commit label on it and mentions kōjō
// there. The maintainer is not the author, so the label decides: kōjō reads
// who added it from Forgejo's timeline, finds the maintainer, and commits
// to the person's branch on top of their commit, pinned to the head it
// started from, instead of opening a second pull request.
func TestCommitsToAPersonsPullRequest(t *testing.T) {
	s := theStack(t, false)
	s.enableRepo(t)
	s.ensurePerson(t)

	// The person's branch, with a commit of theirs, and their pull request.
	branch := "ana-notes-" + randomHex(t, 4)
	notes := "notes-" + randomHex(t, 4) + ".md"
	var put struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	s.forgejoAs(t, person, http.MethodPost, s.repoPath()+"/contents/"+notes, map[string]any{
		"branch": "main", "new_branch": branch, "message": "Notes on the mean",
		"content": base64.StdEncoding.EncodeToString([]byte("What the mean prints for no numbers is still open.\n")),
	}, &put)
	require.NotEmpty(t, put.Commit.SHA)
	theirs := put.Commit.SHA
	t.Cleanup(func() {
		s.forgejo(t, http.MethodDelete, s.repoPath()+"/branches/"+url.PathEscape(branch), nil, nil)
	})

	var opened struct {
		Number int `json:"number"`
	}
	s.forgejoAs(t, person, http.MethodPost, s.repoPath()+"/pulls", map[string]any{
		"head": branch, "base": "main", "title": "Notes on the mean",
		"body": "Some notes; the empty input still needs a fix.",
	}, &opened)
	require.Positive(t, opened.Number)
	prPath := fmt.Sprintf("%s/pulls/%d", s.repoPath(), opened.Number)
	t.Cleanup(func() { s.forgejo(t, http.MethodPatch, prPath, map[string]any{"state": "closed"}, nil) })
	t.Logf("%s's pull request #%d from %s at %s", person, opened.Number, branch, theirs[:12])

	// The maintainer labels it and asks kōjō there.
	s.forgejo(t, http.MethodPost, fmt.Sprintf("%s/issues/%d/labels", s.repoPath(), opened.Number),
		map[string]any{"labels": []int64{s.labelID(t, "kojo:commit")}}, nil)
	s.forgejo(t, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", s.repoPath(), opened.Number),
		map[string]any{"body": "@" + s.bot + " please make the mean print 0 for no numbers on this branch (" + personMarker + ")"}, nil)

	ses := s.waitSession(t, fmt.Sprintf("the session of pull request #%d", opened.Number), func(x session) bool {
		return x.Repo == s.repo && x.Surface == "forgejo" && x.Request.Number == opened.Number
	})
	t.Logf("session %s: %s, outcome %s", ses.ID, ses.Status, ses.Result.Outcome)
	require.Equal(t, "succeeded", ses.Status, "session %s failed: %s", ses.ID, ses.Error)
	assert.True(t, ses.Request.Actor.Trusted)
	require.Equal(t, "pushed", ses.Result.Outcome, "the label from a maintainer lets kōjō commit to the person's branch: %+v", ses.Result)
	assert.Equal(t, branch, ses.Result.Branch, "the person's branch, not a kojo/* one")
	assert.Equal(t, opened.Number, ses.Result.PRNumber)
	assert.Equal(t, 1, ses.Result.Round)
	require.NotEmpty(t, ses.Result.Commit)
	assert.True(t, ses.Result.Passed)

	// The forge: the pull request is still the person's and still open, its
	// head is kōjō's commit, and that commit's parent is the person's.
	var pr struct {
		State string `json:"state"`
		Draft bool   `json:"draft"`
		User  struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
	}
	eventually(t, 30*time.Second, "the pull request's head to be kōjō's commit", func() bool {
		s.forgejo(t, http.MethodGet, prPath, nil, &pr)
		return pr.Head.SHA == ses.Result.Commit
	}, func() string { return fmt.Sprintf("head %s, kōjō's commit %s", pr.Head.SHA, ses.Result.Commit) })
	assert.Equal(t, "open", pr.State, "kōjō does not close or merge a person's pull request")
	assert.False(t, pr.Draft, "its draft state is the person's")
	assert.Equal(t, person, pr.User.Login)
	assert.Equal(t, branch, pr.Head.Ref)

	var commit struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	s.forgejo(t, http.MethodGet, s.repoPath()+"/git/commits/"+ses.Result.Commit, nil, &commit)
	require.Len(t, commit.Parents, 1)
	assert.Equal(t, theirs, commit.Parents[0].SHA, "kōjō's commit builds on the person's head")

	// Forgejo moves the pull request's own ref, which its files come from,
	// in the background after a push: wait for it.
	var changed []string
	eventually(t, 30*time.Second, "the pull request's files to show kōjō's change", func() bool {
		var files []struct {
			Filename string `json:"filename"`
		}
		s.forgejo(t, http.MethodGet, prPath+"/files", nil, &files)
		changed = changed[:0]
		for _, f := range files {
			changed = append(changed, f.Filename)
		}
		return len(changed) > 1
	}, func() string { return fmt.Sprint(changed) })
	assert.Contains(t, changed, notes, "the person's work is kept")
	assert.Contains(t, changed, "lib/mean.sh")
	if !live {
		assert.ElementsMatch(t, []string{notes, "lib/mean.sh", "tests/mean_test.sh"}, changed)
	}

	// No pull request of kōjō's: the work went to the person's.
	var open []pullRequest
	s.forgejo(t, http.MethodGet, s.repoPath()+"/pulls?state=open&limit=50", nil, &open)
	for _, o := range open {
		if o.User.Login == s.bot {
			assert.NotEqual(t, branch, o.Base.Ref, "kōjō stacked pull request #%d on the person's branch", o.Number)
		}
	}

	// The answer on the pull request.
	var comments []struct {
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	s.forgejo(t, http.MethodGet, fmt.Sprintf("%s/issues/%d/comments", s.repoPath(), opened.Number), nil, &comments)
	pushed := false
	for _, c := range comments {
		if c.User.Login == s.bot && strings.Contains(c.Body, "Pushed `"+ses.Result.Commit[:12]+"` to this pull request: follow-up round 1 of") {
			pushed = true
		}
	}
	assert.True(t, pushed, "the bot says what it pushed: %+v", comments)

	// The route: the label decided, and Forgejo's timeline named the
	// maintainer as the one who added it.
	var routes struct {
		Entries []struct {
			Detail struct {
				Number  int    `json:"number"`
				AskedBy string `json:"asked_by"`
				Labeler string `json:"labeler"`
			} `json:"detail"`
		} `json:"entries"`
	}
	s.kojo(t, http.MethodGet, "/audit?limit=50&action=follow_up.route", nil, &routes)
	routed := false
	for _, e := range routes.Entries {
		if e.Detail.Number == opened.Number {
			routed = true
			assert.Equal(t, "label", e.Detail.AskedBy)
			assert.Equal(t, s.owner, e.Detail.Labeler)
		}
	}
	assert.True(t, routed, "no follow_up.route entry for #%d: %+v", opened.Number, routes.Entries)

	var actions []string
	require.Eventually(t, func() bool {
		actions = s.auditActions(t, ses.ID)
		return len(actions) > 0 && actions[len(actions)-1] == "session.end"
	}, 30*time.Second, 500*time.Millisecond, "the audit log of %s never got its session.end entry: %v", ses.ID, actions)
	assert.Contains(t, actions, "follow_up.start")
	assert.Contains(t, actions, "pr.push")
	assert.NotContains(t, actions, "pr.open")
}
