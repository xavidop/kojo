package forgejo

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// The payloads under testdata are deliveries of a Forgejo 17.0.2 server,
// byte for byte: a pull request opened by the bot kojo-bot in alice/widgets,
// commented on, reviewed, pushed to, merged, and a second one closed. Each
// file is named after the X-Forgejo-Event header it arrived with.

// captured is the repository of those deliveries.
var captured = forge.Repo{Forge: Name, Path: "alice/widgets"}

func raw(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return b
}

// example reads a captured payload as an object that can be changed before
// it is delivered again.
func example(t *testing.T, name string) obj {
	t.Helper()
	var p obj
	require.NoError(t, json.Unmarshal(raw(t, name), &p))
	return p
}

func sub(p obj, key string) obj { return p[key].(map[string]any) }

func parse(t *testing.T, event string, p any) (*forge.Event, error) {
	t.Helper()
	_, f := newFake(t)
	r, body := delivery(event, p)
	return f.ParseWebhook(r, body)
}

// The signature Forgejo computed for a delivery verifies against its body.
func TestParseWebhook_ARealDeliveryVerifies(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	f.secret = []byte("s3cret")
	body := raw(t, "pull_request_rejected.json")
	r := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", nil)
	r.Header.Set("X-Forgejo-Event", "pull_request_rejected")
	r.Header.Set("X-Forgejo-Event-Type", "pull_request_review_rejected")
	r.Header.Set("X-Forgejo-Delivery", "ebd62646-5f6a-4881-bd36-c45bc76d3809")
	r.Header.Set("X-Forgejo-Signature", "f98818282b81942fd9a5806c98d5213a0b183d780276070068285dafd60e0ef3")

	ev, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	assert.Equal(t, forge.EventPRReview, ev.Kind)
	assert.Equal(t, "ebd62646-5f6a-4881-bd36-c45bc76d3809", ev.DeliveryID)

	r.Header.Set("X-Forgejo-Signature", "ab8225ffe4ff13e3ddaf86a5b3549e39b67e9884c3bd4fc787c54dc4246bc6bb")
	_, err = f.ParseWebhook(r, body)
	require.ErrorIs(t, err, forge.ErrBadSignature, "another delivery's signature")
}

// A submitted review is a pull request payload with action "reviewed". The
// event name is the verdict: pull_request_approved, pull_request_rejected,
// or pull_request_comment for a review that only comments.
func TestParseWebhook_Reviews(t *testing.T) {
	t.Parallel()
	const (
		head = "kojo/fix-crash-0a1b2c3d"
		sha  = "16f06af7fa2f52ffa7190580605c92134666aedd"
		url  = "https://code.example.com/alice/widgets/pulls/1"
	)

	t.Run("changes requested", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request_rejected", example(t, "pull_request_rejected.json"))
		require.NoError(t, err)
		assert.Equal(t, &forge.Event{
			Kind: forge.EventPRReview, Repo: captured, Actor: "alice", Number: 1, IsPR: true, Title: "Fix crash on start",
			Text: "We never mock the database in this repository: use the test container.",
			Ref:  head, SHA: sha, HTMLURL: url, DeliveryID: "delivery-1",
			ReviewState: forge.ReviewChangesRequested,
		}, got)
		// That review also left a comment on a line of store.go. Forgejo
		// puts it in no delivery: the review's own text is all there is.
		assert.NotContains(t, string(raw(t, "pull_request_rejected.json")), "Name this after what it guards")
	})

	t.Run("approved, with text", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request_approved", example(t, "pull_request_approved.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRReview, got.Kind)
		assert.Equal(t, forge.ReviewApproved, got.ReviewState)
		assert.Equal(t, "Looks good now.", got.Text)
	})

	t.Run("a review that only comments", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request_comment", example(t, "pull_request_comment.review.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRReview, got.Kind)
		assert.Equal(t, forge.ReviewCommented, got.ReviewState)
		assert.Equal(t, "One more thing: keep the changelog updated.", got.Text)
		assert.Equal(t, 1, got.Number)
	})

	// A review made only of comments on the diff arrives with no text.
	t.Run("a review without text", func(t *testing.T) {
		t.Parallel()
		_, err := parse(t, "pull_request_comment", example(t, "pull_request_comment.review_without_text.json"))
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	t.Run("a review whose text mentions the bot is a request", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_rejected.json")
		sub(p, "review")["content"] = "@" + testBot + " please address this"
		got, err := parse(t, "pull_request_rejected", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventMention, got.Kind)
		assert.True(t, got.IsPR)
		assert.Equal(t, 1, got.Number)
	})

	t.Run("the bot's own review", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request_comment.review.json")
		sub(p, "sender")["login"] = testBot
		_, err := parse(t, "pull_request_comment", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})
}

// A comment on a pull request's conversation arrives as issue_comment (the
// event type is pull_request_comment), with is_pull set.
func TestParseWebhook_CommentOnAPullRequest(t *testing.T) {
	t.Parallel()

	t.Run("without a mention", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "issue_comment", example(t, "issue_comment.pull_request.json"))
		require.NoError(t, err)
		assert.Equal(t, &forge.Event{
			Kind: forge.EventPRComment, Repo: captured, Actor: "alice", Number: 1, IsPR: true, Title: "Fix crash on start",
			Text: "Errors are wrapped with fmt.Errorf and %w here, not returned bare.", CommentID: "2",
			HTMLURL: "https://code.example.com/alice/widgets/pulls/1#issuecomment-2", DeliveryID: "delivery-1",
		}, got)
	})

	t.Run("with a mention", func(t *testing.T) {
		t.Parallel()
		p := example(t, "issue_comment.pull_request.json")
		sub(p, "comment")["body"] = "@" + testBot + " fix the wrapping"
		got, err := parse(t, "issue_comment", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventMention, got.Kind)
	})

	t.Run("the bot's own comment", func(t *testing.T) {
		t.Parallel()
		p := example(t, "issue_comment.pull_request.json")
		sub(sub(p, "comment"), "user")["login"] = testBot
		sub(p, "sender")["login"] = testBot
		_, err := parse(t, "issue_comment", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	t.Run("edited", func(t *testing.T) {
		t.Parallel()
		p := example(t, "issue_comment.pull_request.json")
		p["action"] = "edited"
		_, err := parse(t, "issue_comment", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})
}

// What became of a pull request. A merge is a "closed" whose pull request
// says merged; a push by a person is a "synchronized".
func TestParseWebhook_PullRequestFate(t *testing.T) {
	t.Parallel()

	t.Run("merged", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request", example(t, "pull_request.closed.merged.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRClosed, got.Kind)
		assert.True(t, got.Merged)
		assert.Equal(t, captured, got.Repo)
		assert.Equal(t, 1, got.Number)
		assert.True(t, got.IsPR)
		assert.Equal(t, "alice", got.Actor)
		assert.Equal(t, "kojo/fix-crash-0a1b2c3d", got.Ref)
	})

	t.Run("closed without merging", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request", example(t, "pull_request.closed.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRClosed, got.Kind)
		assert.False(t, got.Merged)
		assert.Equal(t, 2, got.Number)
	})

	t.Run("merged by the bot itself", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request.closed.merged.json")
		sub(p, "sender")["login"] = testBot
		got, err := parse(t, "pull_request", p)
		require.NoError(t, err, "the fate of a pull request kōjō merged counts too")
		assert.True(t, got.Merged)
	})

	t.Run("commits pushed by a person", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "pull_request", example(t, "pull_request.synchronized.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRUpdated, got.Kind)
		assert.Equal(t, "alice", got.Actor)
		assert.Equal(t, 1, got.Number)
		assert.Equal(t, "8e49ea04122649367dff920558f122c811678af9", got.SHA)
	})

	t.Run("commits pushed by the bot", func(t *testing.T) {
		t.Parallel()
		p := example(t, "pull_request.synchronized.json")
		sub(p, "sender")["login"] = testBot
		_, err := parse(t, "pull_request", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})
}
