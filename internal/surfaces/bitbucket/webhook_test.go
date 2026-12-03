package bitbucket

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Atlassian's test values for webhook signatures: this secret and this
// payload give this X-Hub-Signature.
func TestSignatureMatchesAtlassiansExample(t *testing.T) {
	t.Parallel()
	const want = "sha256=a4771c39fbe90f317c7824e83ddef3caae9cb3d976c214ace1f2937e133263c9"
	assert.Equal(t, want, sign("It's a Secret to Everybody", []byte("Hello World!")))
	require.NoError(t, verifySignature([]byte("It's a Secret to Everybody"), want, []byte("Hello World!")))
	require.NoError(t, verifySignature([]byte("It's a Secret to Everybody"), "SHA256=a4771c39fbe90f317c7824e83ddef3caae9cb3d976c214ace1f2937e133263c9", []byte("Hello World!")))
}

func TestWebhookSignature(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	body := payload(t, "pullrequest_comment_created.json")

	cases := map[string]func(r *testing.T) error{
		"missing": func(*testing.T) error {
			r := delivery("pullrequest:comment_created", body)
			r.Header.Del("X-Hub-Signature")
			_, err := f.ParseWebhook(r, body)
			return err
		},
		"wrong secret": func(*testing.T) error {
			r := delivery("pullrequest:comment_created", body)
			r.Header.Set("X-Hub-Signature", sign("another secret", body))
			_, err := f.ParseWebhook(r, body)
			return err
		},
		"another body": func(*testing.T) error {
			r := delivery("pullrequest:comment_created", body)
			_, err := f.ParseWebhook(r, append([]byte(" "), body...))
			return err
		},
		"another hash": func(*testing.T) error {
			r := delivery("pullrequest:comment_created", body)
			r.Header.Set("X-Hub-Signature", "sha1="+sign(testSecret, body)[len("sha256="):])
			_, err := f.ParseWebhook(r, body)
			return err
		},
		"no method": func(*testing.T) error {
			r := delivery("pullrequest:comment_created", body)
			r.Header.Set("X-Hub-Signature", sign(testSecret, body)[len("sha256="):])
			_, err := f.ParseWebhook(r, body)
			return err
		},
		"not hex": func(*testing.T) error {
			r := delivery("pullrequest:comment_created", body)
			r.Header.Set("X-Hub-Signature", "sha256=zz")
			_, err := f.ParseWebhook(r, body)
			return err
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, run(t), forge.ErrBadSignature)
		})
	}
	assert.Empty(t, api.seen(), "nothing is decoded or looked up before the signature verifies")

	t.Run("no secret configured", func(t *testing.T) {
		g, err := New(config.Bitbucket{Workspace: testWorkspace, Token: testToken}, WithAPIURL(api.url("")), WithHTTPClient(api.srv.Client()))
		require.NoError(t, err)
		_, err = g.ParseWebhook(delivery("pullrequest:comment_created", body), body)
		require.ErrorIs(t, err, forge.ErrBadSignature)
	})
}

func TestWebhookMention(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	body := payload(t, "pullrequest_comment_created.json")
	ev, err := f.ParseWebhook(delivery("pullrequest:comment_created", body), body)
	require.NoError(t, err)
	assert.Equal(t, &forge.Event{
		Kind: forge.EventMention, Repo: testRepo, Actor: "557058:ba8948b2-49da-43a9-9e8b-e7249b8e324a",
		Number: 12, IsPR: true, Title: "Fix the flaky widget test",
		Text:      "@{557058:c0b72ad0-1cb5-4018-9cdc-0cde8492c443} please make the test deterministic",
		CommentID: "498765123", Ref: "fix-flaky-widget",
		DeliveryID: "afe9d1a8-8a7b-4f4a-8a1d-1b2c3d4e5f60",
		HTMLURL:    "https://bitbucket.org/acme/widgets/pull-requests/12/_/diff#comment-498765123",
	}, ev)

	t.Run("a comment without the mention is feedback", func(t *testing.T) {
		plain := edit(t, body, func(m map[string]any) {
			m["comment"].(map[string]any)["content"] = map[string]any{"raw": "Nice, thanks."}
		})
		ev, err := f.ParseWebhook(delivery("pullrequest:comment_created", plain), plain)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRComment, ev.Kind)
		assert.Equal(t, "Nice, thanks.", ev.Text)
	})

	t.Run("a bare @name is not a mention", func(t *testing.T) {
		bare := edit(t, body, func(m map[string]any) {
			m["comment"].(map[string]any)["content"] = map[string]any{"raw": "@kojo please look"}
		})
		ev, err := f.ParseWebhook(delivery("pullrequest:comment_created", bare), bare)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRComment, ev.Kind)
	})

	t.Run("another account's mention is not the bot's", func(t *testing.T) {
		other := edit(t, body, func(m map[string]any) {
			m["comment"].(map[string]any)["content"] = map[string]any{"raw": "@{557058:c0b72ad0-1cb5-4018-9cdc-0cde8492c444} please look"}
		})
		ev, err := f.ParseWebhook(delivery("pullrequest:comment_created", other), other)
		require.NoError(t, err)
		assert.Equal(t, forge.EventPRComment, ev.Kind)
	})

	for name, change := range map[string]func(m map[string]any){
		"the bot's own comment": func(m map[string]any) {
			bot := map[string]any{"type": "user", "account_id": testBot, "uuid": testBotUUID}
			m["actor"], m["comment"].(map[string]any)["user"] = bot, bot
		},
		"the bot's own comment, by UUID": func(m map[string]any) {
			m["actor"] = map[string]any{"type": "user", "uuid": testBotUUID}
		},
		"a deleted comment":      func(m map[string]any) { m["comment"].(map[string]any)["deleted"] = true },
		"an unpublished comment": func(m map[string]any) { m["comment"].(map[string]any)["pending"] = true },
		"no repository":          func(m map[string]any) { delete(m, "repository") },
	} {
		t.Run(name, func(t *testing.T) {
			b := edit(t, body, change)
			_, err := f.ParseWebhook(delivery("pullrequest:comment_created", b), b)
			require.ErrorIs(t, err, forge.ErrIgnored)
		})
	}
}

func TestWebhookInlineComment(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	body := payload(t, "pullrequest_comment_created.inline.json")
	ev, err := f.ParseWebhook(delivery("pullrequest:comment_created", body), body)
	require.NoError(t, err)
	assert.Equal(t, forge.EventPRReviewComment, ev.Kind)
	assert.True(t, ev.Kind.IsFeedback())
	assert.Equal(t, "widget/widget.go", ev.Path)
	assert.Equal(t, 42, ev.Line)
	assert.Equal(t, "This loop never ends when the list is empty.", ev.Text)
	assert.Equal(t, "498765124", ev.CommentID)
	assert.Empty(t, ev.DiffHunk, "Bitbucket sends no hunk")

	t.Run("a comment on a removed line", func(t *testing.T) {
		removed := edit(t, body, func(m map[string]any) {
			m["comment"].(map[string]any)["inline"] = map[string]any{"path": "widget/old.go", "from": 7, "to": nil}
		})
		ev, err := f.ParseWebhook(delivery("pullrequest:comment_created", removed), removed)
		require.NoError(t, err)
		assert.Equal(t, "widget/old.go", ev.Path)
		assert.Equal(t, 7, ev.Line)
	})

	t.Run("an inline mention is a request", func(t *testing.T) {
		mention := edit(t, body, func(m map[string]any) {
			m["comment"].(map[string]any)["content"] = map[string]any{"raw": "@{" + testBot + "} fix this loop"}
		})
		ev, err := f.ParseWebhook(delivery("pullrequest:comment_created", mention), mention)
		require.NoError(t, err)
		assert.Equal(t, forge.EventMention, ev.Kind)
	})
}

func TestWebhookPullRequests(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)

	body := payload(t, "pullrequest_created.json")
	ev, err := f.ParseWebhook(delivery("pullrequest:created", body), body)
	require.NoError(t, err)
	assert.Equal(t, forge.EventPROpened, ev.Kind)
	assert.Equal(t, 12, ev.Number)
	assert.True(t, ev.IsPR)
	assert.Equal(t, "The widget test fails one run in ten.", ev.Text)
	assert.Equal(t, "fix-flaky-widget", ev.Ref)
	assert.Empty(t, ev.SHA, "a pull request's commits come abbreviated")
	assert.Equal(t, "https://bitbucket.org/acme/widgets/pull-requests/12", ev.HTMLURL)

	asked := edit(t, body, func(m map[string]any) {
		m["pullrequest"].(map[string]any)["description"] = "@{" + testBot + "} please review"
	})
	ev, err = f.ParseWebhook(delivery("pullrequest:created", asked), asked)
	require.NoError(t, err)
	assert.Equal(t, forge.EventMention, ev.Kind)

	pushed := payload(t, "pullrequest_push.json")
	ev, err = f.ParseWebhook(delivery("pullrequest:push", pushed), pushed)
	require.NoError(t, err)
	assert.Equal(t, forge.EventPRUpdated, ev.Kind)
	assert.Equal(t, 12, ev.Number)
	assert.Equal(t, "557058:ba8948b2-49da-43a9-9e8b-e7249b8e324a", ev.Actor)

	for _, kind := range []string{"pullrequest:created", "pullrequest:push"} {
		byBot := edit(t, body, func(m map[string]any) { m["actor"] = map[string]any{"type": "user", "account_id": testBot} })
		_, err := f.ParseWebhook(delivery(kind, byBot), byBot)
		require.ErrorIs(t, err, forge.ErrIgnored, kind)
	}

	merged := payload(t, "pullrequest_fulfilled.json")
	ev, err = f.ParseWebhook(delivery("pullrequest:fulfilled", merged), merged)
	require.NoError(t, err)
	assert.Equal(t, forge.EventPRClosed, ev.Kind)
	assert.True(t, ev.Merged)
	assert.Equal(t, 12, ev.Number)

	declined := payload(t, "pullrequest_rejected.json")
	ev, err = f.ParseWebhook(delivery("pullrequest:rejected", declined), declined)
	require.NoError(t, err)
	assert.Equal(t, forge.EventPRClosed, ev.Kind)
	assert.False(t, ev.Merged)

	byBot := edit(t, merged, func(m map[string]any) { m["actor"] = map[string]any{"type": "user", "account_id": testBot} })
	ev, err = f.ParseWebhook(delivery("pullrequest:fulfilled", byBot), byBot)
	require.NoError(t, err, "a merge is reported whoever merged")
	assert.Equal(t, testBot, ev.Actor)
}

func TestWebhookPush(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	body := payload(t, "repo_push.json")
	ev, err := f.ParseWebhook(delivery("repo:push", body), body)
	require.NoError(t, err)
	assert.Equal(t, forge.EventPush, ev.Kind)
	assert.Equal(t, "main", ev.Ref)
	assert.Equal(t, "709d658dc5b6d6afcd46049c2f332ee3f515a67d", ev.SHA)
	assert.Nil(t, ev.ChangedPaths, "the payload names no files: unknown")
	assert.Equal(t, "https://bitbucket.org/acme/widgets/branches/compare/709d658dc5b6d6afcd46049c2f332ee3f515a67d..1e65c05c1d5171631d92438a13901ca7dae9618c", ev.HTMLURL)

	byBot := func(branch string) []byte {
		return edit(t, body, func(m map[string]any) {
			m["actor"] = map[string]any{"type": "user", "account_id": testBot}
			m["push"].(map[string]any)["changes"].([]any)[0].(map[string]any)["new"].(map[string]any)["name"] = branch
		})
	}
	b := byBot("kojo/fix-12")
	_, err = f.ParseWebhook(delivery("repo:push", b), b)
	require.ErrorIs(t, err, forge.ErrIgnored, "the bot's own push to its branch")
	b = byBot("main")
	ev, err = f.ParseWebhook(delivery("repo:push", b), b)
	require.NoError(t, err, "a push to the main branch counts whoever made it")
	assert.Equal(t, "main", ev.Ref)

	deleted := edit(t, body, func(m map[string]any) {
		m["push"].(map[string]any)["changes"].([]any)[0].(map[string]any)["new"] = nil
	})
	_, err = f.ParseWebhook(delivery("repo:push", deleted), deleted)
	require.ErrorIs(t, err, forge.ErrIgnored, "a deleted branch")
	tag := edit(t, body, func(m map[string]any) {
		m["push"].(map[string]any)["changes"].([]any)[0].(map[string]any)["new"].(map[string]any)["type"] = "tag"
	})
	_, err = f.ParseWebhook(delivery("repo:push", tag), tag)
	require.ErrorIs(t, err, forge.ErrIgnored, "a tag")

	t.Run("several branches: the main one", func(t *testing.T) {
		api.json("GET "+repoBase, 200, obj{"full_name": "acme/widgets", "mainbranch": obj{"name": "main"}})
		two := edit(t, body, func(m map[string]any) {
			changes := m["push"].(map[string]any)["changes"].([]any)
			feature := map[string]any{"new": map[string]any{"type": "branch", "name": "feature/x",
				"target": map[string]any{"hash": "1111111111111111111111111111111111111111"}}}
			m["push"].(map[string]any)["changes"] = []any{feature, changes[0]}
		})
		ev, err := f.ParseWebhook(delivery("repo:push", two), two)
		require.NoError(t, err)
		assert.Equal(t, "main", ev.Ref)
		assert.Equal(t, "709d658dc5b6d6afcd46049c2f332ee3f515a67d", ev.SHA)
	})
}

func TestWebhookFailedBuild(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	body := payload(t, "repo_commit_status_created.failed.json")
	for _, kind := range []string{"repo:commit_status_created", "repo:commit_status_updated"} {
		ev, err := f.ParseWebhook(delivery(kind, body), body)
		require.NoError(t, err, kind)
		assert.Equal(t, forge.EventCheckFailed, ev.Kind)
		assert.Equal(t, "9fec847784abb10b2fa567ee63b85bd238955d0e", ev.SHA, "from the status's commit link")
		assert.Equal(t, "kojo/fix-12", ev.Ref)
		assert.Equal(t, "Unit Tests (Python)", ev.Title)
		assert.Equal(t, "3 of 120 tests failed", ev.Text)
		assert.Equal(t, "https://my-build-tool.com/builds/MY-PROJECT/BUILD-792", ev.HTMLURL)
	}

	// The documented example: a status that passed.
	passed := payload(t, "repo_commit_status_updated.json")
	_, err := f.ParseWebhook(delivery("repo:commit_status_updated", passed), passed)
	require.ErrorIs(t, err, forge.ErrIgnored)
	for _, state := range []string{"INPROGRESS", "STOPPED"} {
		b := edit(t, body, func(m map[string]any) { m["commit_status"].(map[string]any)["state"] = state })
		_, err := f.ParseWebhook(delivery("repo:commit_status_updated", b), b)
		require.ErrorIs(t, err, forge.ErrIgnored, state)
	}

	withCommit := edit(t, body, func(m map[string]any) {
		cs := m["commit_status"].(map[string]any)
		cs["commit"] = map[string]any{"hash": "0123456789abcdef0123456789abcdef01234567"}
	})
	ev, err := f.ParseWebhook(delivery("repo:commit_status_created", withCommit), withCommit)
	require.NoError(t, err)
	assert.Equal(t, "0123456789abcdef0123456789abcdef01234567", ev.SHA, "a commit field wins over the link")
}

func TestWebhookIgnoredEvents(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	body := payload(t, "pullrequest_created.json")
	for _, kind := range []string{
		"pullrequest:updated", "pullrequest:approved", "pullrequest:unapproved",
		"pullrequest:changes_request_created", "pullrequest:comment_updated", "pullrequest:comment_deleted",
		"issue:created", "issue:comment_created", "repo:fork", "repo:updated", "", "made:up",
	} {
		_, err := f.ParseWebhook(delivery(kind, body), body)
		require.ErrorIs(t, err, forge.ErrIgnored, kind)
	}
	_, err := f.ParseWebhook(delivery("pullrequest:created", []byte("{")), []byte("{"))
	require.Error(t, err)
	assert.False(t, errors.Is(err, forge.ErrIgnored), "a payload that does not decode is an error")
}
