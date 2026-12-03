package gitlab

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestVerifyToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		secret string
		header string
		ok     bool
	}{
		{"match", "s3cret", "s3cret", true},
		{"wrong", "s3cret", "s3creT", false},
		{"prefix of the secret", "s3cret", "s3c", false},
		{"secret is a prefix", "s3cret", "s3cret-and-more", false},
		{"missing header", "s3cret", "", false},
		{"empty secret never verifies", "", "", false},
		{"empty secret, some header", "", "anything", false},
	}
	for _, tt := range tests {
		err := verifyToken([]byte(tt.secret), tt.header)
		if tt.ok {
			require.NoError(t, err, tt.name)
			continue
		}
		require.ErrorIs(t, err, forge.ErrBadSignature, tt.name)
	}
}

func TestParseWebhook_VerifiesBeforeDecoding(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	for _, token := range []string{"", "wrong"} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/gitlab", nil)
		r.Header.Set(eventHeader, "Note Hook")
		if token != "" {
			r.Header.Set(tokenHeader, token)
		}
		_, err := f.ParseWebhook(r, []byte("not json"))
		require.ErrorIs(t, err, forge.ErrBadSignature)
	}
	assert.Empty(t, api.seen(), "nothing is looked up for an unauthenticated delivery")

	f.secret = nil
	r, body := delivery("Push Hook", obj{})
	_, err := f.ParseWebhook(r, body)
	require.ErrorIs(t, err, forge.ErrBadSignature, "no secret configured: fail closed")
}

var (
	hookProject = obj{"path_with_namespace": "acme/tools/widgets", "web_url": "https://gitlab.com/acme/tools/widgets"}
	alice       = obj{"username": "alice"}
	bot         = obj{"username": testBot}
)

func TestParseWebhook_Events(t *testing.T) {
	t.Parallel()
	const mention = "@" + testBot
	note := func(body, noteable string, extra obj) obj {
		p := obj{
			"object_kind": "note", "user": alice, "project": hookProject,
			"object_attributes": obj{
				"id": 1244, "note": body, "noteable_type": noteable, "action": "create",
				"url": "https://gitlab.com/acme/tools/widgets/-/issues/12#note_1244",
			},
		}
		for k, v := range extra {
			p[k] = v
		}
		return p
	}
	hookIssue := obj{"iid": 12, "title": "Crash on start"}
	hookMR := obj{"iid": 7, "title": "Fix crash", "source_branch": "fix-crash", "last_commit": obj{"id": "abc123"}}
	issue := func(action, description string, user obj) obj {
		return obj{
			"object_kind": "issue", "user": user, "project": hookProject,
			"object_attributes": obj{
				"iid": 12, "title": "Crash on start", "description": description, "action": action,
				"url": "https://gitlab.com/acme/tools/widgets/-/issues/12",
			},
		}
	}
	mr := func(action string, attrs, changes obj, user obj) obj {
		a := obj{
			"iid": 7, "title": "Fix crash", "description": "Fixes #12", "action": action,
			"source_branch": "fix-crash", "last_commit": obj{"id": "abc123"},
			"url": "https://gitlab.com/acme/tools/widgets/-/merge_requests/7",
		}
		for k, v := range attrs {
			a[k] = v
		}
		return obj{"object_kind": "merge_request", "user": user, "project": hookProject, "object_attributes": a, "changes": changes}
	}
	mrEvent := func(kind forge.EventKind, text string) *forge.Event {
		return &forge.Event{
			Kind: kind, Number: 7, IsPR: true, Title: "Fix crash", Text: text, Ref: "fix-crash", SHA: "abc123",
			HTMLURL: "https://gitlab.com/acme/tools/widgets/-/merge_requests/7",
		}
	}
	pipeline := func(status string, extra obj) obj {
		p := obj{
			"object_kind": "pipeline", "user": bot, "project": hookProject,
			"object_attributes": obj{
				"id": 31, "iid": 3, "ref": "kojo/fix-12", "sha": "abc123", "status": status, "tag": false,
				"url": "https://gitlab.com/acme/tools/widgets/-/pipelines/31",
			},
		}
		for k, v := range extra {
			p[k] = v
		}
		return p
	}
	push := func(ref string, extra obj) obj {
		p := obj{
			"object_kind": "push", "ref": ref, "after": "def456", "user_username": "alice", "project": hookProject,
			"total_commits_count": 2,
			"commits": []obj{
				{"added": []string{"b.go"}, "modified": []string{".factory/skills/fix.md"}, "removed": []string{}},
				{"added": []string{}, "modified": []string{"b.go"}, "removed": []string{"a.go"}},
			},
		}
		for k, v := range extra {
			p[k] = v
		}
		return p
	}
	pushed := []string{".factory/skills/fix.md", "a.go", "b.go"}

	tests := []struct {
		name    string
		hook    string
		payload obj
		want    *forge.Event // nil: ErrIgnored
	}{
		{
			name: "mention in an issue note", hook: "Note Hook",
			payload: note(mention+" fix this", "Issue", obj{"issue": hookIssue}),
			want: &forge.Event{
				Kind: forge.EventMention, Number: 12, Title: "Crash on start", Text: mention + " fix this",
				CommentID: "1244", HTMLURL: "https://gitlab.com/acme/tools/widgets/-/issues/12#note_1244",
			},
		},
		{
			name: "mention in a confidential issue note", hook: "Confidential Note Hook",
			payload: note(mention+" fix this", "Issue", obj{"issue": hookIssue}),
			want: &forge.Event{
				Kind: forge.EventMention, Number: 12, Title: "Crash on start", Text: mention + " fix this",
				CommentID: "1244", HTMLURL: "https://gitlab.com/acme/tools/widgets/-/issues/12#note_1244", Confidential: true,
			},
		},
		{
			name: "mention in a merge request note", hook: "Note Hook",
			payload: note("please look, "+strings.ToUpper(mention)+".", "MergeRequest", obj{"merge_request": hookMR}),
			want: &forge.Event{
				Kind: forge.EventMention, Number: 7, IsPR: true, Title: "Fix crash", Ref: "fix-crash", SHA: "abc123",
				Text: "please look, " + strings.ToUpper(mention) + ".", CommentID: "1244",
				HTMLURL: "https://gitlab.com/acme/tools/widgets/-/issues/12#note_1244",
			},
		},
		{name: "note on an issue without a mention", hook: "Note Hook", payload: note("thanks", "Issue", obj{"issue": hookIssue})},
		{
			name: "note on a merge request without a mention", hook: "Note Hook",
			payload: note("We never mock the database here.", "MergeRequest", obj{"merge_request": hookMR}),
			want: &forge.Event{
				Kind: forge.EventPRComment, Number: 7, IsPR: true, Title: "Fix crash", Ref: "fix-crash", SHA: "abc123",
				Text: "We never mock the database here.", CommentID: "1244",
				HTMLURL: "https://gitlab.com/acme/tools/widgets/-/issues/12#note_1244",
			},
		},
		{
			name: "the bot's own note on a merge request", hook: "Note Hook",
			payload: func() obj {
				p := note("Done.", "MergeRequest", obj{"merge_request": hookMR})
				p["user"] = bot
				return p
			}(),
		},
		{name: "mention of a longer username", hook: "Note Hook", payload: note(mention+".dev look", "Issue", obj{"issue": hookIssue})},
		{name: "note on a commit", hook: "Note Hook", payload: note(mention+" why?", "Commit", obj{"commit": obj{"id": "abc"}})},
		{name: "the bot's own note", hook: "Note Hook", payload: note(mention+" is on it", "Issue", obj{"issue": hookIssue, "user": bot})},
		{
			name: "edited note", hook: "Note Hook",
			payload: obj{"user": alice, "project": hookProject, "issue": hookIssue, "object_attributes": obj{"id": 1, "note": mention, "noteable_type": "Issue", "action": "update"}},
		},
		{
			name: "system note", hook: "Note Hook",
			payload: obj{"user": alice, "project": hookProject, "issue": hookIssue, "object_attributes": obj{"id": 1, "note": "mentioned " + mention, "noteable_type": "Issue", "system": true}},
		},
		{
			name: "issue opened", hook: "Issue Hook", payload: issue("open", "It crashes.", alice),
			want: &forge.Event{
				Kind: forge.EventIssueOpened, Number: 12, Title: "Crash on start", Text: "It crashes.",
				HTMLURL: "https://gitlab.com/acme/tools/widgets/-/issues/12",
			},
		},
		{
			name: "issue opened with a mention in its description", hook: "Issue Hook", payload: issue("open", mention+" can you fix it?", alice),
			want: &forge.Event{
				Kind: forge.EventMention, Number: 12, Title: "Crash on start", Text: mention + " can you fix it?",
				HTMLURL: "https://gitlab.com/acme/tools/widgets/-/issues/12",
			},
		},
		{
			name: "confidential issue opened", hook: "Confidential Issue Hook", payload: issue("open", "Secret crash.", alice),
			want: &forge.Event{
				Kind: forge.EventIssueOpened, Number: 12, Title: "Crash on start", Text: "Secret crash.",
				HTMLURL: "https://gitlab.com/acme/tools/widgets/-/issues/12", Confidential: true,
			},
		},
		{name: "issue updated", hook: "Issue Hook", payload: issue("update", "It crashes.", alice)},
		{name: "issue closed", hook: "Issue Hook", payload: issue("close", "It crashes.", alice)},
		{name: "issue opened by the bot", hook: "Issue Hook", payload: issue("open", "It crashes.", bot)},
		{
			name: "merge request opened", hook: "Merge Request Hook", payload: mr("open", nil, nil, alice),
			want: mrEvent(forge.EventPROpened, "Fixes #12"),
		},
		{
			name: "merge request opened with a mention", hook: "Merge Request Hook",
			payload: mr("open", obj{"description": mention + " review"}, nil, alice),
			want:    mrEvent(forge.EventMention, mention+" review"),
		},
		{
			name: "merge request reopened", hook: "Merge Request Hook",
			payload: mr("reopen", obj{"description": mention + " review"}, nil, alice),
			want:    mrEvent(forge.EventPROpened, mention+" review"),
		},
		{
			name: "merge request updated with commits", hook: "Merge Request Hook",
			payload: mr("update", obj{"oldrev": "000aaa"}, nil, alice),
			want:    mrEvent(forge.EventPRUpdated, "Fixes #12"),
		},
		{
			name: "merge request marked ready", hook: "Merge Request Hook",
			payload: mr("update", nil, obj{"draft": obj{"previous": true, "current": false}, "title": obj{"previous": "Draft: Fix crash", "current": "Fix crash"}}, alice),
			want:    mrEvent(forge.EventPROpened, "Fixes #12"),
		},
		{
			name: "merge request marked ready, old field name", hook: "Merge Request Hook",
			payload: mr("update", nil, obj{"work_in_progress": obj{"previous": true, "current": false}}, alice),
			want:    mrEvent(forge.EventPROpened, "Fixes #12"),
		},
		{
			name: "merge request marked draft", hook: "Merge Request Hook",
			payload: mr("update", nil, obj{"draft": obj{"previous": false, "current": true}}, alice),
		},
		{
			name: "merge request relabelled", hook: "Merge Request Hook",
			payload: mr("update", nil, obj{"labels": obj{"previous": []obj{}, "current": []obj{{"title": "bug"}}}}, alice),
		},
		{
			name: "merge request merged", hook: "Merge Request Hook", payload: mr("merge", nil, nil, alice),
			want: func() *forge.Event { e := mrEvent(forge.EventPRClosed, "Fixes #12"); e.Merged = true; return e }(),
		},
		{
			name: "merge request closed", hook: "Merge Request Hook", payload: mr("close", nil, nil, alice),
			want: mrEvent(forge.EventPRClosed, "Fixes #12"),
		},
		{
			name: "merge request merged by the bot", hook: "Merge Request Hook", payload: mr("merge", nil, nil, bot),
			want: func() *forge.Event {
				e := mrEvent(forge.EventPRClosed, "Fixes #12")
				e.Merged, e.Actor = true, testBot
				return e
			}(),
		},
		{name: "merge request approved", hook: "Merge Request Hook", payload: mr("approved", nil, nil, alice)},
		{name: "the bot's own merge request", hook: "Merge Request Hook", payload: mr("open", nil, nil, bot)},
		{name: "the bot's own push to its merge request", hook: "Merge Request Hook", payload: mr("update", obj{"oldrev": "000aaa"}, nil, bot)},
		{
			name: "pipeline failed, on the bot's own commit", hook: "Pipeline Hook", payload: pipeline("failed", nil),
			want: &forge.Event{
				Kind: forge.EventCheckFailed, Actor: testBot, Title: "pipeline #31", Ref: "kojo/fix-12", SHA: "abc123",
				HTMLURL: "https://gitlab.com/acme/tools/widgets/-/pipelines/31",
			},
		},
		{
			name: "merge request pipeline failed", hook: "Pipeline Hook",
			payload: pipeline("failed", obj{
				"user":              alice,
				"merge_request":     obj{"iid": 7, "title": "Fix crash", "source_branch": "kojo/fix-12"},
				"object_attributes": obj{"id": 32, "ref": "refs/merge-requests/7/head", "sha": "abc123", "status": "failed"},
			}),
			want: &forge.Event{
				Kind: forge.EventCheckFailed, Number: 7, IsPR: true, Title: "pipeline #32", Ref: "kojo/fix-12", SHA: "abc123",
			},
		},
		{name: "pipeline succeeded", hook: "Pipeline Hook", payload: pipeline("success", nil)},
		{name: "pipeline running", hook: "Pipeline Hook", payload: pipeline("running", nil)},
		{name: "pipeline canceled", hook: "Pipeline Hook", payload: pipeline("canceled", nil)},
		{
			name: "tag pipeline failed", hook: "Pipeline Hook",
			payload: pipeline("failed", obj{"object_attributes": obj{"id": 33, "ref": "v1.0.0", "tag": true, "status": "failed"}}),
		},
		{
			name: "push to a branch", hook: "Push Hook", payload: push("refs/heads/main", nil),
			want: &forge.Event{Kind: forge.EventPush, Ref: "main", SHA: "def456", ChangedPaths: pushed},
		},
		{
			name: "push with more commits than the payload carries", hook: "Push Hook",
			payload: push("refs/heads/main", obj{"total_commits_count": 45}),
			want:    &forge.Event{Kind: forge.EventPush, Ref: "main", SHA: "def456"},
		},
		{
			name: "push by the bot to the default branch (a merge)", hook: "Push Hook",
			payload: push("refs/heads/main", obj{"user_username": testBot}),
			want:    &forge.Event{Kind: forge.EventPush, Actor: testBot, Ref: "main", SHA: "def456", ChangedPaths: pushed},
		},
		{name: "push by the bot to its own branch", hook: "Push Hook", payload: push("refs/heads/kojo/fix-12", obj{"user_username": testBot})},
		{name: "branch deleted", hook: "Push Hook", payload: push("refs/heads/old", obj{"after": strings.Repeat("0", 40)})},
		{name: "tag pushed on the push hook", hook: "Push Hook", payload: push("refs/tags/v1", nil)},
		{name: "tag push hook", hook: "Tag Push Hook", payload: push("refs/tags/v1", nil)},
		{name: "job hook", hook: "Job Hook", payload: obj{"object_kind": "build", "project": hookProject}},
		{name: "no event header", hook: "", payload: issue("open", "x", alice)},
		{name: "no project", hook: "Issue Hook", payload: obj{"user": alice, "object_attributes": obj{"action": "open"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, f := newFake(t)
			r, body := delivery(tt.hook, tt.payload)
			got, err := f.ParseWebhook(r, body)
			if tt.want == nil {
				require.ErrorIs(t, err, forge.ErrIgnored)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			want := *tt.want
			want.Repo = testRepo
			want.DeliveryID = "event-uuid-1"
			if want.Actor == "" {
				want.Actor = "alice"
			}
			assert.Equal(t, &want, got)
		})
	}
}

func TestParseWebhook_DeliveryIDPrefersTheIdempotencyKey(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	r, body := delivery("Push Hook", obj{"ref": "refs/heads/main", "after": "def456", "project": hookProject, "user_username": "alice"})
	r.Header.Set(idempotencyHeader, "idem-1")
	ev, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	assert.Equal(t, "idem-1", ev.DeliveryID)
}

func TestParseWebhook_BadPayloadAndBotLookup(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/gitlab", nil)
	r.Header.Set(eventHeader, "Issue Hook")
	r.Header.Set(tokenHeader, testSecret)
	_, err := f.ParseWebhook(r, []byte(`{"object_kind":`))
	require.Error(t, err)
	assert.NotErrorIs(t, err, forge.ErrIgnored)
	assert.NotErrorIs(t, err, forge.ErrBadSignature)

	// The bot's username is needed to tell a mention and is asked once.
	for range 3 {
		r, body := delivery("Issue Hook", obj{"user": alice, "project": hookProject, "object_attributes": obj{"iid": 1, "action": "open"}})
		_, err := f.ParseWebhook(r, body)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, api.count("GET /user"))

	// When it cannot be asked, the delivery fails so that GitLab retries.
	api2, f2 := newFake(t)
	api2.json("GET /user", 500, obj{"message": "boom"})
	r, body := delivery("Issue Hook", obj{"user": alice, "project": hookProject, "object_attributes": obj{"iid": 1, "action": "open"}})
	_, err = f2.ParseWebhook(r, body)
	require.ErrorContains(t, err, "resolving the bot login")
	assert.NotErrorIs(t, err, forge.ErrIgnored)
}

func TestMentions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		text string
		want bool
	}{
		{"@kojo fix this", true},
		{"hey @KOJO!", true},
		{"ask @kojo.", true},
		{"ask @kojo. Then wait", true},
		{"(@kojo)", true},
		{"@kojo.dev fix this", false},
		{"@kojo-dev fix this", false},
		{"@kojo_2 fix this", false},
		{"@kojobot fix this", false},
		{"mail dev@kojo.io", false},
		{"kojo fix this", false},
		{"@kojo.dev and @kojo", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, mentions(tt.text, "kojo"), "%q", tt.text)
	}
	assert.False(t, mentions("@ hello", ""))
}
