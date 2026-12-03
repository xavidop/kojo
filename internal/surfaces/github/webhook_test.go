package github

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// The secret, payload and signature GitHub publishes for testing an
// implementation:
// https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries
const (
	docsSecret    = "It's a Secret to Everybody"
	docsPayload   = "Hello, World!"
	docsSignature = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
)

func TestVerifySignature(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		secret string
		header string
		ok     bool
	}{
		{"GitHub's documented example", docsSecret, docsSignature, true},
		{"surrounding space", docsSecret, " " + docsSignature + " ", true},
		{"wrong secret", "another secret", docsSignature, false},
		{"one digit off", docsSecret, docsSignature[:len(docsSignature)-1] + "0", false},
		{"missing header", docsSecret, "", false},
		{"sha1 header", docsSecret, "sha1=757107ea0eb2509fc211221cce984b8a37570b6d", false},
		{"not hex", docsSecret, "sha256=zzzz", false},
		{"no prefix", docsSecret, strings.TrimPrefix(docsSignature, "sha256="), false},
		{"empty secret never verifies", "", sign("", []byte(docsPayload)), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := verifySignature([]byte(tt.secret), tt.header, []byte(docsPayload))
			if tt.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, forge.ErrBadSignature)
		})
	}
}

func TestParseWebhook_VerifiesBeforeDecoding(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	f.secret = []byte(docsSecret)

	r := httptest.NewRequest(http.MethodPost, WebhookPath, nil)
	r.Header.Set(eventHeader, "ping")
	r.Header.Set(signatureHeader, docsSignature)
	_, err := f.ParseWebhook(r, []byte(docsPayload))
	require.ErrorIs(t, err, forge.ErrIgnored, "a signed ping is ignored, not rejected")

	// A body that is not even JSON is rejected for its signature, whatever
	// the event.
	for _, event := range []string{"ping", "issue_comment", "push", ""} {
		r := httptest.NewRequest(http.MethodPost, WebhookPath, nil)
		r.Header.Set(eventHeader, event)
		r.Header.Set(signatureHeader, sign("wrong", []byte(docsPayload)))
		_, err := f.ParseWebhook(r, []byte(docsPayload))
		require.ErrorIs(t, err, forge.ErrBadSignature, event)

		r.Header.Del(signatureHeader)
		_, err = f.ParseWebhook(r, []byte(docsPayload))
		require.ErrorIs(t, err, forge.ErrBadSignature, event)
	}
}

// obj is a JSON object literal.
type obj = map[string]any

var (
	hookRepo = obj{"full_name": "acme/widgets"}
	alice    = obj{"login": "alice"}
	bot      = obj{"login": "kojo[bot]"}
)

func TestParseWebhook_Events(t *testing.T) {
	t.Parallel()
	issue := obj{"number": 12, "title": "Crash on start", "body": "It crashes.", "html_url": "https://github.com/acme/widgets/issues/12"}
	prIssue := obj{"number": 15, "title": "Fix crash", "pull_request": obj{"url": "x"}}
	comment := func(body string, user obj) obj {
		return obj{"id": 9001, "body": body, "user": user, "html_url": "https://github.com/acme/widgets/issues/12#issuecomment-9001"}
	}
	pull := func(body string) obj {
		return obj{
			"number": 15, "title": "Fix crash", "body": body, "html_url": "https://github.com/acme/widgets/pull/15",
			"head": obj{"ref": "fix-crash", "sha": "abc123"},
		}
	}
	checkRun := func(conclusion, app string) obj {
		return obj{
			"name": "unit tests", "head_sha": "abc123", "conclusion": conclusion,
			"html_url":      "https://github.com/acme/widgets/runs/1",
			"output":        obj{"title": "2 tests failed", "summary": "TestA, TestB"},
			"check_suite":   obj{"head_branch": "kojo/fix-12"},
			"app":           obj{"slug": app},
			"pull_requests": []obj{{"number": 15}},
		}
	}
	push := func(ref string, extra obj) obj {
		p := obj{
			"ref": ref, "after": "def456", "compare": "https://github.com/acme/widgets/compare/a...b",
			"repository": hookRepo, "sender": alice, "pusher": obj{"name": "alice"},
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

	tests := []struct {
		name    string
		event   string
		payload obj
		want    *forge.Event // nil: ErrIgnored
	}{
		{
			name: "mention in an issue comment", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment("@kojo fix this", alice), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventMention, Number: 12, Title: "Crash on start", Text: "@kojo fix this",
				CommentID: "9001", HTMLURL: "https://github.com/acme/widgets/issues/12#issuecomment-9001",
			},
		},
		{
			name: "mention in a pull request conversation", event: "issue_comment",
			payload: obj{"action": "created", "issue": prIssue, "comment": comment("please review, @Kojo", alice), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventMention, Number: 15, IsPR: true, Title: "Fix crash", Text: "please review, @Kojo",
				CommentID: "9001", HTMLURL: "https://github.com/acme/widgets/issues/12#issuecomment-9001",
			},
		},
		{
			name: "comment on an issue without a mention", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment("thanks", alice), "repository": hookRepo, "sender": alice},
		},
		{
			name: "mention of a longer login", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment("@kojo-dev look", alice), "repository": hookRepo, "sender": alice},
		},
		{
			name: "edited comment", event: "issue_comment",
			payload: obj{"action": "edited", "issue": issue, "comment": comment("@kojo fix this", alice), "repository": hookRepo, "sender": alice},
		},
		{
			name: "the bot's own comment", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment("@kojo is on it", bot), "repository": hookRepo, "sender": bot},
		},
		{
			name: "mention in a review comment", event: "pull_request_review_comment",
			payload: obj{"action": "created", "pull_request": pull(""), "comment": comment("@kojo rename this", alice), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventMention, Number: 15, IsPR: true, Title: "Fix crash", Text: "@kojo rename this",
				CommentID: "9001", Ref: "fix-crash", SHA: "abc123",
				HTMLURL: "https://github.com/acme/widgets/issues/12#issuecomment-9001",
			},
		},
		{
			name: "issue opened", event: "issues",
			payload: obj{"action": "opened", "issue": issue, "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventIssueOpened, Number: 12, Title: "Crash on start", Text: "It crashes.",
				HTMLURL: "https://github.com/acme/widgets/issues/12",
			},
		},
		{
			name: "issue opened with a mention in its body", event: "issues",
			payload: obj{"action": "opened", "issue": obj{"number": 13, "title": "Bug", "body": "@kojo can you fix it?"}, "repository": hookRepo, "sender": alice},
			want:    &forge.Event{Kind: forge.EventMention, Number: 13, Title: "Bug", Text: "@kojo can you fix it?"},
		},
		{
			name: "issue closed", event: "issues",
			payload: obj{"action": "closed", "issue": issue, "repository": hookRepo, "sender": alice},
		},
		{
			name: "issue opened by the bot", event: "issues",
			payload: obj{"action": "opened", "issue": issue, "repository": hookRepo, "sender": bot},
		},
		{
			name: "pull request opened", event: "pull_request",
			payload: obj{"action": "opened", "pull_request": pull("Fixes #12"), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventPROpened, Number: 15, IsPR: true, Title: "Fix crash", Text: "Fixes #12",
				Ref: "fix-crash", SHA: "abc123", HTMLURL: "https://github.com/acme/widgets/pull/15",
			},
		},
		{
			name: "pull request opened with a mention in its body", event: "pull_request",
			payload: obj{"action": "opened", "pull_request": pull("@kojo review please"), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventMention, Number: 15, IsPR: true, Title: "Fix crash", Text: "@kojo review please",
				Ref: "fix-crash", SHA: "abc123", HTMLURL: "https://github.com/acme/widgets/pull/15",
			},
		},
		{
			name: "pull request reopened", event: "pull_request",
			payload: obj{"action": "reopened", "pull_request": pull("@kojo review please"), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventPROpened, Number: 15, IsPR: true, Title: "Fix crash", Text: "@kojo review please",
				Ref: "fix-crash", SHA: "abc123", HTMLURL: "https://github.com/acme/widgets/pull/15",
			},
		},
		{
			name: "pull request ready for review", event: "pull_request",
			payload: obj{"action": "ready_for_review", "pull_request": pull(""), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventPROpened, Number: 15, IsPR: true, Title: "Fix crash",
				Ref: "fix-crash", SHA: "abc123", HTMLURL: "https://github.com/acme/widgets/pull/15",
			},
		},
		{
			name: "pull request synchronize", event: "pull_request",
			payload: obj{"action": "synchronize", "pull_request": pull(""), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventPRUpdated, Number: 15, IsPR: true, Title: "Fix crash",
				Ref: "fix-crash", SHA: "abc123", HTMLURL: "https://github.com/acme/widgets/pull/15",
			},
		},
		{
			name: "pull request closed", event: "pull_request",
			payload: obj{"action": "closed", "pull_request": pull(""), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventPRClosed, Number: 15, IsPR: true, Title: "Fix crash",
				Ref: "fix-crash", SHA: "abc123", HTMLURL: "https://github.com/acme/widgets/pull/15",
			},
		},
		{
			name: "pull request labeled", event: "pull_request",
			payload: obj{"action": "labeled", "pull_request": pull(""), "repository": hookRepo, "sender": alice},
		},
		{
			name: "the bot's own pull request", event: "pull_request",
			payload: obj{"action": "opened", "pull_request": pull(""), "repository": hookRepo, "sender": bot},
		},
		{
			name: "the bot's own push to its pull request", event: "pull_request",
			payload: obj{"action": "synchronize", "pull_request": pull(""), "repository": hookRepo, "sender": bot},
		},
		{
			name: "check run failed, on the bot's own commit", event: "check_run",
			payload: obj{"action": "completed", "check_run": checkRun("failure", "github-actions"), "repository": hookRepo, "sender": bot},
			want: &forge.Event{
				Kind: forge.EventCheckFailed, Actor: "kojo[bot]", Number: 15, IsPR: true, Title: "unit tests",
				Text: "2 tests failed\n\nTestA, TestB", Ref: "kojo/fix-12", SHA: "abc123",
				HTMLURL: "https://github.com/acme/widgets/runs/1",
			},
		},
		{
			name: "check run timed out", event: "check_run",
			payload: obj{"action": "completed", "check_run": checkRun("timed_out", "github-actions"), "repository": hookRepo, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventCheckFailed, Number: 15, IsPR: true, Title: "unit tests",
				Text: "2 tests failed\n\nTestA, TestB", Ref: "kojo/fix-12", SHA: "abc123",
				HTMLURL: "https://github.com/acme/widgets/runs/1",
			},
		},
		{
			name: "check run succeeded", event: "check_run",
			payload: obj{"action": "completed", "check_run": checkRun("success", "github-actions"), "repository": hookRepo, "sender": alice},
		},
		{
			name: "check run cancelled", event: "check_run",
			payload: obj{"action": "completed", "check_run": checkRun("cancelled", "github-actions"), "repository": hookRepo, "sender": alice},
		},
		{
			name: "check run still running", event: "check_run",
			payload: obj{"action": "created", "check_run": checkRun("", "github-actions"), "repository": hookRepo, "sender": alice},
		},
		{
			name: "check run created by the bot's own App", event: "check_run",
			payload: obj{"action": "completed", "check_run": checkRun("failure", "kojo"), "repository": hookRepo, "sender": alice},
		},
		{
			name: "check suite failed", event: "check_suite",
			payload: obj{"action": "completed", "check_suite": obj{
				"head_branch": "main", "head_sha": "abc123", "conclusion": "failure",
				"app": obj{"slug": "github-actions", "name": "GitHub Actions"}, "pull_requests": []obj{},
			}, "repository": hookRepo, "sender": alice},
			want: &forge.Event{Kind: forge.EventCheckFailed, Title: "GitHub Actions", Ref: "main", SHA: "abc123"},
		},
		{
			name: "check suite succeeded", event: "check_suite",
			payload: obj{"action": "completed", "check_suite": obj{"head_branch": "main", "head_sha": "abc123", "conclusion": "success"}, "repository": hookRepo, "sender": alice},
		},
		{
			name: "push to a branch", event: "push",
			payload: push("refs/heads/main", nil),
			want: &forge.Event{
				Kind: forge.EventPush, Ref: "main", SHA: "def456",
				ChangedPaths: []string{".factory/skills/fix.md", "a.go", "b.go"},
				HTMLURL:      "https://github.com/acme/widgets/compare/a...b",
			},
		},
		{
			name: "push by the bot to the default branch (a merge)", event: "push",
			payload: push("refs/heads/main", obj{"sender": bot}),
			want: &forge.Event{
				Kind: forge.EventPush, Actor: "kojo[bot]", Ref: "main", SHA: "def456",
				ChangedPaths: []string{".factory/skills/fix.md", "a.go", "b.go"},
				HTMLURL:      "https://github.com/acme/widgets/compare/a...b",
			},
		},
		{
			name: "push by the bot to its own branch", event: "push",
			payload: push("refs/heads/kojo/fix-12", obj{"sender": bot}),
		},
		{
			name: "push of a tag", event: "push",
			payload: push("refs/tags/v1.0.0", nil),
		},
		{
			name: "branch deleted", event: "push",
			payload: push("refs/heads/old", obj{"deleted": true, "after": strings.Repeat("0", 40)}),
		},
		{name: "ping", event: "ping", payload: obj{"zen": "Keep it logically awesome.", "repository": hookRepo}},
		{name: "unhandled event", event: "star", payload: obj{"action": "created", "repository": hookRepo, "sender": alice}},
		{name: "no repository", event: "issues", payload: obj{"action": "opened", "issue": issue, "sender": alice}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, f := newFake(t)
			r, body := delivery(tt.event, tt.payload)
			got, err := f.ParseWebhook(r, body)
			if tt.want == nil {
				require.ErrorIs(t, err, forge.ErrIgnored)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			want := *tt.want
			want.Repo = testRepo
			want.DeliveryID = "delivery-1"
			if want.Actor == "" {
				want.Actor = "alice"
			}
			assert.Equal(t, &want, got)
		})
	}
}

func TestParseWebhook_FormEncoded(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	payload := `{"action":"opened","issue":{"number":3,"title":"T","body":"B"},"repository":{"full_name":"acme/widgets"},"sender":{"login":"alice"}}`
	body := []byte(url.Values{"payload": {payload}}.Encode())
	r := httptest.NewRequest(http.MethodPost, WebhookPath, nil)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set(eventHeader, "issues")
	r.Header.Set(signatureHeader, sign(testSecret, body))

	ev, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	assert.Equal(t, forge.EventIssueOpened, ev.Kind)
	assert.Equal(t, 3, ev.Number)
}

func TestParseWebhook_BadPayloadIsAnError(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	body := []byte(`{"action":`)
	r := httptest.NewRequest(http.MethodPost, WebhookPath, nil)
	r.Header.Set(eventHeader, "issues")
	r.Header.Set(signatureHeader, sign(testSecret, body))
	_, err := f.ParseWebhook(r, body)
	require.Error(t, err)
	assert.NotErrorIs(t, err, forge.ErrIgnored)
	assert.NotErrorIs(t, err, forge.ErrBadSignature)
}

func TestParseWebhook_PushAtTheCommitLimitHasUnknownPaths(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	commits := make([]obj, maxPushCommits)
	for i := range commits {
		commits[i] = obj{"modified": []string{"a.go"}}
	}
	r, body := delivery("push", obj{"ref": "refs/heads/main", "after": "def456", "repository": hookRepo, "sender": alice, "commits": commits})
	ev, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	assert.Nil(t, ev.ChangedPaths)
}

func TestParseWebhook_SlugLookedUpOnceAndOptional(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	for range 3 {
		r, body := delivery("issues", obj{"action": "opened", "issue": obj{"number": 1}, "repository": hookRepo, "sender": alice})
		_, err := f.ParseWebhook(r, body)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, api.count("GET /app"))

	login, err := f.BotLogin(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "kojo[bot]", login)
	assert.Equal(t, 1, api.count("GET /app"))
}

func TestMentions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		text string
		want bool
	}{
		{"@kojo fix this", true},
		{"hey @kojo", true},
		{"hey @KOJO!", true},
		{"(@kojo)", true},
		{"cc @kojo, @alice", true},
		{"@kojo[bot] please", true},
		{"line one\n@kojo line two", true},
		{"ask @kojo.", true},
		{"@kojo-dev fix this", false},
		{"@kojobot fix this", false},
		{"@kojo_2 fix this", false},
		{"mail me at dev@kojo.io", false},
		{"kojo fix this", false},
		{"@ kojo", false},
		{"", false},
		{"@kojo-dev and then @kojo", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, mentions(tt.text, "kojo"), "%q", tt.text)
	}
	assert.False(t, mentions("@ hello", ""), "an unknown login is never mentioned")
}
