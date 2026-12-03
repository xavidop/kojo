package gitlab

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// example reads one of GitLab's documented payloads from testdata. They are
// the examples of doc/user/project/integrations/webhook_events.md ("Comment
// on a merge request" and the complete merge request payload), and can be
// changed before delivery.
func example(t *testing.T, name string) obj {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	var p obj
	require.NoError(t, json.Unmarshal(raw, &p))
	return p
}

func sub(p obj, key string) obj { return p[key].(map[string]any) }

func parse(t *testing.T, hook string, p obj) (*forge.Event, error) {
	t.Helper()
	_, f := newFake(t)
	r, body := delivery(hook, p)
	return f.ParseWebhook(r, body)
}

// GitLab has no review body: what a reviewer writes arrives as notes on the
// merge request, on a line of the diff or on the merge request as a whole.
func TestParseWebhook_NotesOnAMergeRequest(t *testing.T) {
	t.Parallel()
	gitlabTest := forge.Repo{Forge: Name, Path: "gitlab-org/gitlab-test"}

	t.Run("a comment on the merge request", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "Note Hook", example(t, "note_merge_request.json"))
		require.NoError(t, err)
		assert.Equal(t, &forge.Event{
			Kind: forge.EventPRComment, Repo: gitlabTest, Actor: "root", Number: 1, IsPR: true,
			Title: "Tempora et eos debitis quae laborum et.", Text: "This MR needs work.", CommentID: "1244",
			Ref: "master", SHA: "562e173be03b8ff2efb05345d12df18815438a4b",
			HTMLURL: "http://example.com/gitlab-org/gitlab-test/merge_requests/1#note_1244", DeliveryID: "event-uuid-1",
		}, got)
	})

	// A comment on the diff is a DiffNote. Its position is the note's own
	// attribute (lib/gitlab/hook_data/note_builder.rb passes it through);
	// the payload has no diff hunk.
	t.Run("a comment on a line of the diff", func(t *testing.T) {
		t.Parallel()
		p := example(t, "note_merge_request.json")
		attr := sub(p, "object_attributes")
		attr["type"] = "DiffNote"
		attr["note"] = "Wrap this error."
		attr["position"] = obj{
			"base_sha": "aaa", "start_sha": "bbb", "head_sha": "ccc", "position_type": "text",
			"old_path": "lib/store.rb", "new_path": "lib/store.rb", "old_line": nil, "new_line": 18,
		}
		got, err := parse(t, "Note Hook", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRReviewComment, got.Kind)
		assert.Equal(t, "lib/store.rb", got.Path)
		assert.Equal(t, 18, got.Line)
		assert.Empty(t, got.DiffHunk)
		assert.Equal(t, "Wrap this error.", got.Text)
	})

	t.Run("a comment on a removed line", func(t *testing.T) {
		t.Parallel()
		p := example(t, "note_merge_request.json")
		sub(p, "object_attributes")["position"] = obj{"old_path": "lib/old.rb", "new_path": "", "old_line": 4, "new_line": nil}
		got, err := parse(t, "Note Hook", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRReviewComment, got.Kind)
		assert.Equal(t, "lib/old.rb", got.Path)
		assert.Equal(t, 4, got.Line)
	})

	t.Run("a position of an unknown shape is no position", func(t *testing.T) {
		t.Parallel()
		p := example(t, "note_merge_request.json")
		sub(p, "object_attributes")["position"] = "--- !ruby/object:Gitlab::Diff::Position"
		got, err := parse(t, "Note Hook", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRComment, got.Kind)
	})

	t.Run("a note that mentions the bot is still a request", func(t *testing.T) {
		t.Parallel()
		p := example(t, "note_merge_request.json")
		sub(p, "object_attributes")["note"] = "@" + testBot + " please fix this"
		got, err := parse(t, "Note Hook", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventMention, got.Kind)
	})

	t.Run("an edited note", func(t *testing.T) {
		t.Parallel()
		p := example(t, "note_merge_request.json")
		sub(p, "object_attributes")["action"] = "update"
		_, err := parse(t, "Note Hook", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})

	t.Run("a system note", func(t *testing.T) {
		t.Parallel()
		p := example(t, "note_merge_request.json")
		sub(p, "object_attributes")["system"] = true
		_, err := parse(t, "Note Hook", p)
		require.ErrorIs(t, err, forge.ErrIgnored)
	})
}

// What became of a merge request, on GitLab's complete payload example.
func TestParseWebhook_MergeRequestFate(t *testing.T) {
	t.Parallel()
	for action, merged := range map[string]bool{"merge": true, "close": false} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			p := example(t, "merge_request.json")
			sub(p, "object_attributes")["action"] = action
			got, err := parse(t, "Merge Request Hook", p)
			require.NoError(t, err)
			assert.Equal(t, forge.EventPRClosed, got.Kind)
			assert.Equal(t, merged, got.Merged)
			assert.Equal(t, forge.Repo{Forge: Name, Path: "flightjs/flight-management"}, got.Repo)
			assert.Equal(t, 16, got.Number)
			assert.True(t, got.IsPR)
			assert.Equal(t, "feature/booking-validation", got.Ref)
			assert.Equal(t, "agarcia", got.Actor)
		})
	}

	// The example as documented is an "open": unchanged behaviour.
	t.Run("open", func(t *testing.T) {
		t.Parallel()
		got, err := parse(t, "Merge Request Hook", example(t, "merge_request.json"))
		require.NoError(t, err)
		assert.Equal(t, forge.EventPROpened, got.Kind)
	})

	t.Run("commits pushed by a person", func(t *testing.T) {
		t.Parallel()
		p := example(t, "merge_request.json")
		sub(p, "object_attributes")["action"] = "update"
		sub(p, "object_attributes")["oldrev"] = "e59094b8de0f2f91abbe4760a52d9137260252d8"
		got, err := parse(t, "Merge Request Hook", p)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRUpdated, got.Kind)
		assert.Equal(t, "agarcia", got.Actor)
	})

	// An approval carries no text: there is nothing to learn from it.
	for _, action := range []string{"approval", "approved", "unapproval", "unapproved"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			p := example(t, "merge_request.json")
			sub(p, "object_attributes")["action"] = action
			_, err := parse(t, "Merge Request Hook", p)
			require.ErrorIs(t, err, forge.ErrIgnored)
		})
	}
}
