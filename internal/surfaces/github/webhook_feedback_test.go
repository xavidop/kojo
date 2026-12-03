package github

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// example reads one of GitHub's example payloads from testdata. They are the
// examples of github.com/octokit/webhooks (payload-examples/api.github.com),
// with the API link fields removed, and can be changed before delivery.
func example(t *testing.T, name string) obj {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	var p obj
	require.NoError(t, json.Unmarshal(raw, &p))
	return p
}

func sub(p obj, key string) obj { return p[key].(map[string]any) }

func parse(t *testing.T, event string, p obj) (*forge.Event, error) {
	t.Helper()
	_, f := newFake(t)
	r, body := delivery(event, p)
	return f.ParseWebhook(r, body)
}

// Reviews and review comments on a pull request, as GitHub documents them.
// The examples are about Codertocat/Hello-World's pull request #2, written
// by Codertocat.
func TestParseWebhook_ReviewFeedback(t *testing.T) {
	t.Parallel()
	hello := forge.Repo{Forge: Name, Path: "Codertocat/Hello-World"}

	t.Run("a review comment on a line of the diff", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request_review_comment", example(t, "pull_request_review_comment.created.json"))
		require.NoError(t, err)
		assert.Equal(t, &forge.Event{
			Kind: forge.EventPRReviewComment, Repo: hello, Actor: "Codertocat", Number: 2, IsPR: true,
			Title: "Update the README with new information.", Text: "Maybe you should use more emoji on this line.",
			CommentID: "284312630", Ref: "changes", SHA: "ec26c3e57ca3a959ca5aad62de7213c562f8c821",
			HTMLURL: "https://github.com/Codertocat/Hello-World/pull/2#discussion_r284312630", DeliveryID: "delivery-1",
			Path: "README.md", Line: 265, DiffHunk: "@@ -1 +1 @@\n-# Hello-World",
		}, got)
	})

	t.Run("a review comment on a line the diff no longer has", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review_comment.created.json")
		sub(p, "comment")["line"] = nil
		got, err := parse(t, "pull_request_review_comment", p)
		require.NoError(t, err)
		assert.Equal(t, 265, got.Line, "the original line stands in")
	})

	t.Run("a review comment that mentions the bot is still a request", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review_comment.created.json")
		sub(p, "comment")["body"] = "@kojo rename this"
		got, err := parse(t, "pull_request_review_comment", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventMention, got.Kind)
		assert.Empty(t, got.DiffHunk, "a mention carries no review context")
	})

	t.Run("an edited review comment", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review_comment.created.json")
		p["action"] = "edited"
		_, err := parse(t, "pull_request_review_comment", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	t.Run("the bot's own review comment", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review_comment.created.json")
		sub(sub(p, "comment"), "user")["login"] = "kojo[bot]"
		_, err := parse(t, "pull_request_review_comment", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	// GitHub's example review has no body: it is the wrapper around the
	// comment above, and says nothing by itself.
	t.Run("a review without a body", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review.submitted.json")
		require.Nil(t, sub(p, "review")["body"])
		_, err := parse(t, "pull_request_review", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	t.Run("a review with a body", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review.submitted.json")
		sub(p, "review")["body"] = "We never mock the database in this repository."
		sub(p, "review")["state"] = "changes_requested"
		got, err := parse(t, "pull_request_review", p)
		require.NoError(t, err)
		assert.Equal(t, &forge.Event{
			Kind: forge.EventPRReview, Repo: hello, Actor: "Codertocat", Number: 2, IsPR: true,
			Title: "Update the README with new information.", Text: "We never mock the database in this repository.",
			CommentID: "237895671", Ref: "changes", SHA: "ec26c3e57ca3a959ca5aad62de7213c562f8c821",
			HTMLURL: "https://github.com/Codertocat/Hello-World/pull/2#pullrequestreview-237895671", DeliveryID: "delivery-1",
			ReviewState: forge.ReviewChangesRequested,
		}, got)
	})

	t.Run("a review whose body mentions the bot is a request", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review.submitted.json")
		sub(p, "review")["body"] = "@kojo please address the comments"
		got, err := parse(t, "pull_request_review", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventMention, got.Kind)
		assert.Equal(t, 2, got.Number)
		assert.True(t, got.IsPR)
	})

	t.Run("a dismissed review", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review.dismissed.json")
		sub(p, "review")["body"] = "old"
		_, err := parse(t, "pull_request_review", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	t.Run("the bot's own review", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_review.submitted.json")
		sub(p, "review")["body"] = "Looks fine."
		sub(p, "sender")["login"] = "kojo[bot]"
		_, err := parse(t, "pull_request_review", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	// GitHub's example issue comment is on an issue: nothing to kōjō. The
	// same comment on a pull request (the issue then has a pull_request
	// member) is feedback.
	t.Run("a comment on an issue", func(t *testing.T) {
		t.Parallel()
		_, err := parse(t, "issue_comment", example(t, "issue_comment.created.json"))
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	t.Run("a comment on a pull request's conversation", func(t *testing.T) {
		t.Parallel()
		p := example(t, "issue_comment.created.json")
		sub(p, "issue")["pull_request"] = obj{"html_url": "https://github.com/Codertocat/Hello-World/pull/1"}
		got, err := parse(t, "issue_comment", p)
		require.NoError(t, err)
		assert.Equal(t, &forge.Event{
			Kind: forge.EventPRComment, Repo: hello, Actor: "Codertocat", Number: 1, IsPR: true,
			Title: "Spelling error in the README file", Text: "You are totally right! I'll get this fixed right away.",
			CommentID: "492700400", HTMLURL: "https://github.com/Codertocat/Hello-World/issues/1#issuecomment-492700400",
			DeliveryID: "delivery-1",
		}, got)
	})
}

// What became of a pull request: closed, merged, or pushed to by a person.
func TestParseWebhook_PullRequestFate(t *testing.T) {
	t.Parallel()

	t.Run("closed without merging", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request", example(t, "pull_request.closed.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRClosed, got.Kind)
		assert.False(t, got.Merged)
		assert.Equal(t, 2, got.Number)
		assert.True(t, got.IsPR)
		assert.Equal(t, "changes", got.Ref)
		assert.Equal(t, "Codertocat", got.Actor)
	})

	t.Run("merged", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request.closed.json")
		sub(p, "pull_request")["merged"] = true
		got, err := parse(t, "pull_request", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRClosed, got.Kind)
		assert.True(t, got.Merged)
	})

	t.Run("merged by the bot itself", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request.closed.json")
		sub(p, "pull_request")["merged"] = true
		sub(p, "sender")["login"] = "kojo[bot]"
		got, err := parse(t, "pull_request", p)
		require.NoError(t, err, "the fate of a pull request kōjō merged counts too")
		assert.True(t, got.Merged)
		assert.Equal(t, "kojo[bot]", got.Actor)
	})

	t.Run("commits pushed by a person", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request", example(t, "pull_request.synchronize.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRUpdated, got.Kind)
		assert.Equal(t, "Codertocat", got.Actor)
		assert.Equal(t, 2, got.Number)
	})

	t.Run("commits pushed by the bot", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request.synchronize.json")
		sub(p, "sender")["login"] = "kojo[bot]"
		_, err := parse(t, "pull_request", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})
}
