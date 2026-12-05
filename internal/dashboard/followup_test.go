package dashboard_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// A session's page shows the follow-up rounds of the pull request it opened
// or continued.
func TestSessionShowsFollowUpRounds(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	const repo = "forgejo/acme/api"

	opener, err := e.store.Enqueue(ctx, store.Request{Surface: "forgejo", Kind: store.KindMention, Repo: repo, Number: 1, Text: "fix it",
		Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	opener.Status = store.SessionSucceeded
	opener.Result = &store.SessionResult{Outcome: "draft_pr_opened", PRNumber: 2, Branch: "kojo/fix-1", Passed: true,
		PullRequests: []store.PullRequestLink{{Repo: repo, Number: 2, Branch: "kojo/fix-1", URL: "https://forgejo.test/acme/api/pulls/2"}}}
	require.NoError(t, e.store.UpdateSession(ctx, opener))
	require.NoError(t, e.store.RecordPullRequest(ctx, store.PullRequest{Repo: repo, Number: 2, SessionID: opener.ID, Branch: "kojo/fix-1",
		URL: "https://forgejo.test/acme/api/pulls/2", State: store.PROpen, OpenedAt: time.Now()}))

	round, err := e.store.Enqueue(ctx, store.Request{Surface: "forgejo", Kind: store.KindMention, Repo: repo, Number: 2, IsPR: true,
		Text: "address the review", Actor: store.Actor{ID: "bob", Trusted: true},
		FollowUp: &store.FollowUp{Session: opener.ID, Branch: "kojo/fix-1", Trigger: store.FollowUpMention}})
	require.NoError(t, err)
	round.Status = store.SessionSucceeded
	round.Result = &store.SessionResult{Outcome: "pushed", Commit: "0123456789abcdef0123456789abcdef01234567", Round: 1, PRNumber: 2, Passed: true}
	require.NoError(t, e.store.UpdateSession(ctx, round))

	type view struct {
		ID        string `json:"id"`
		FollowUps []struct {
			Repo      string `json:"repo"`
			Number    int    `json:"number"`
			OpenedBy  string `json:"opened_by"`
			MaxRounds int    `json:"max_rounds"`
			Rounds    []struct {
				Round     int    `json:"round"`
				SessionID string `json:"session_id"`
				Trigger   string `json:"trigger"`
				Actor     string `json:"actor"`
				Outcome   string `json:"outcome"`
				Commit    string `json:"commit"`
			} `json:"rounds"`
		} `json:"follow_ups"`
	}
	for _, id := range []string{opener.ID, round.ID} {
		var got view
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions/"+id, nil, &got))
		assert.Equal(t, id, got.ID, "the session itself is still there")
		require.Len(t, got.FollowUps, 1, id)
		pr := got.FollowUps[0]
		assert.Equal(t, repo, pr.Repo)
		assert.Equal(t, 2, pr.Number)
		assert.Equal(t, opener.ID, pr.OpenedBy)
		assert.Equal(t, 3, pr.MaxRounds)
		require.Len(t, pr.Rounds, 1)
		assert.Equal(t, 1, pr.Rounds[0].Round)
		assert.Equal(t, round.ID, pr.Rounds[0].SessionID)
		assert.Equal(t, "mention", pr.Rounds[0].Trigger)
		assert.Equal(t, "bob", pr.Rounds[0].Actor)
		assert.Equal(t, "pushed", pr.Rounds[0].Outcome)
		assert.Equal(t, "0123456789abcdef0123456789abcdef01234567", pr.Rounds[0].Commit)
	}

	other, err := e.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Text: "x", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	var raw map[string]any
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions/"+other.ID, nil, &raw))
	assert.NotContains(t, raw, "follow_ups", "a session without pull requests has none")
}

// A round on a person's pull request shows on its session's page: kōjō did
// not open that pull request, so there is no record of it and no opener.
func TestSessionViewShowsForeignRounds(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	const repo = "forgejo/acme/api"

	round, err := e.store.Enqueue(ctx, store.Request{Surface: "forgejo", Kind: store.KindMention, Repo: repo, Number: 7, IsPR: true,
		Text: "fix the test", Actor: store.Actor{ID: "ana", Trusted: true},
		FollowUp: &store.FollowUp{Branch: "feature", Trigger: store.FollowUpMention, Foreign: true}})
	require.NoError(t, err)
	round.Status = store.SessionSucceeded
	round.Result = &store.SessionResult{Outcome: "pushed", Commit: "0123456789abcdef0123456789abcdef01234567", Round: 1, PRNumber: 7,
		PRURL: "https://forgejo.test/acme/api/pulls/7", Branch: "feature", Passed: true}
	require.NoError(t, e.store.UpdateSession(ctx, round))

	var got struct {
		FollowUps []struct {
			Number   int    `json:"number"`
			URL      string `json:"url"`
			Branch   string `json:"branch"`
			OpenedBy string `json:"opened_by"`
			Foreign  bool   `json:"foreign"`
			Rounds   []struct {
				SessionID string `json:"session_id"`
				Outcome   string `json:"outcome"`
			} `json:"rounds"`
		} `json:"follow_ups"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions/"+round.ID, nil, &got))
	require.Len(t, got.FollowUps, 1)
	pr := got.FollowUps[0]
	assert.True(t, pr.Foreign)
	assert.Equal(t, 7, pr.Number)
	assert.Equal(t, "feature", pr.Branch)
	assert.Equal(t, "https://forgejo.test/acme/api/pulls/7", pr.URL)
	assert.Empty(t, pr.OpenedBy)
	require.Len(t, pr.Rounds, 1)
	assert.Equal(t, round.ID, pr.Rounds[0].SessionID)
	assert.Equal(t, "pushed", pr.Rounds[0].Outcome)
}
