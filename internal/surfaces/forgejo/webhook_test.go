package forgejo

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Forgejo and Gitea publish no example signature. This is test case 2 of
// RFC 4231, the reference vectors for HMAC-SHA256, in the hex form both
// forges send.
const (
	rfcKey       = "Jefe"
	rfcData      = "what do ya want for nothing?"
	rfcSignature = "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
)

func TestVerifySignature(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		secret    string
		signature string
		ok        bool
	}{
		{"RFC 4231 test case 2", rfcKey, rfcSignature, true},
		{"upper case hex", rfcKey, strings.ToUpper(rfcSignature), true},
		{"wrong secret", "jefe", rfcSignature, false},
		{"one digit off", rfcKey, rfcSignature[:63] + "0", false},
		{"truncated", rfcKey, rfcSignature[:32], false},
		{"missing", rfcKey, "", false},
		{"not hex", rfcKey, "zz", false},
		{"GitHub style prefix", rfcKey, "sha256=" + rfcSignature, false},
		{"empty secret never verifies", "", sign("", []byte(rfcData)), false},
	}
	for _, tt := range tests {
		err := verifySignature([]byte(tt.secret), tt.signature, []byte(rfcData))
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
	body := []byte("not json")
	for _, sig := range []string{"", sign("wrong", body), "garbage"} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", nil)
		r.Header.Set("X-Forgejo-Event", "issue_comment")
		if sig != "" {
			r.Header.Set("X-Forgejo-Signature", sig)
		}
		_, err := f.ParseWebhook(r, body)
		require.ErrorIs(t, err, forge.ErrBadSignature)
	}
	assert.Empty(t, api.seen(), "nothing is looked up for an unverified delivery")

	// Verified but unreadable: an error, neither ignored nor a bad signature.
	r := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", nil)
	r.Header.Set("X-Forgejo-Event", "issue_comment")
	r.Header.Set("X-Forgejo-Signature", sign(testSecret, body))
	_, err := f.ParseWebhook(r, body)
	require.Error(t, err)
	assert.NotErrorIs(t, err, forge.ErrBadSignature)
	assert.NotErrorIs(t, err, forge.ErrIgnored)
}

func TestParseWebhook_GiteaHeaders(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	r, body := delivery("issues", obj{"action": "opened", "issue": obj{"number": 3, "title": "T"}, "repository": hookRepository, "sender": alice})
	for _, name := range []string{"Event", "Delivery", "Signature"} {
		r.Header.Set("X-Gitea-"+name, r.Header.Get("X-Forgejo-"+name))
		r.Header.Del("X-Forgejo-" + name)
	}
	ev, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	assert.Equal(t, forge.EventIssueOpened, ev.Kind)
	assert.Equal(t, "delivery-1", ev.DeliveryID)
}

var (
	hookRepository = obj{"full_name": "acme/widgets"}
	alice          = obj{"login": "alice"}
	bot            = obj{"login": testBot}
)

func TestParseWebhook_Events(t *testing.T) {
	t.Parallel()
	const mention = "@" + testBot
	issue := obj{"number": 12, "title": "Crash on start", "body": "It crashes.", "html_url": "https://code.example.com/acme/widgets/issues/12"}
	prIssue := obj{"number": 15, "title": "Fix crash", "pull_request": obj{"merged": false}}
	comment := func(body string, user obj) obj {
		return obj{"id": 9001, "body": body, "user": user, "html_url": "https://code.example.com/acme/widgets/issues/12#issuecomment-9001"}
	}
	commentEvent := func(number int, title, text string, isPR bool) *forge.Event {
		return &forge.Event{
			Kind: forge.EventMention, Number: number, IsPR: isPR, Title: title, Text: text, CommentID: "9001",
			HTMLURL: "https://code.example.com/acme/widgets/issues/12#issuecomment-9001",
		}
	}
	pull := func(title, body string) obj {
		return obj{
			"number": 15, "title": title, "body": body, "html_url": "https://code.example.com/acme/widgets/pulls/15",
			"head": obj{"ref": "fix-crash", "sha": "abc123"},
		}
	}
	prEvent := func(kind forge.EventKind, title, text string) *forge.Event {
		return &forge.Event{
			Kind: kind, Number: 15, IsPR: true, Title: title, Text: text, Ref: "fix-crash", SHA: "abc123",
			HTMLURL: "https://code.example.com/acme/widgets/pulls/15",
		}
	}
	push := func(ref string, extra obj) obj {
		p := obj{
			"ref": ref, "after": "def456", "compare_url": "https://code.example.com/acme/widgets/compare/a...b",
			"repository": hookRepository, "sender": alice, "pusher": alice, "total_commits": 2,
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
	const compare = "https://code.example.com/acme/widgets/compare/a...b"

	tests := []struct {
		name    string
		event   string
		payload obj
		want    *forge.Event // nil: ErrIgnored
	}{
		{
			name: "mention in an issue comment", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment(mention+" fix this", alice), "repository": hookRepository, "sender": alice},
			want:    commentEvent(12, "Crash on start", mention+" fix this", false),
		},
		{
			name: "mention in a pull request comment (is_pull)", event: "issue_comment",
			payload: obj{"action": "created", "issue": obj{"number": 15, "title": "Fix crash"}, "is_pull": true, "comment": comment("look, "+strings.ToUpper(mention), alice), "repository": hookRepository, "sender": alice},
			want:    commentEvent(15, "Fix crash", "look, "+strings.ToUpper(mention), true),
		},
		{
			name: "mention in a pull request comment (issue.pull_request)", event: "issue_comment",
			payload: obj{"action": "created", "issue": prIssue, "comment": comment(mention, alice), "repository": hookRepository, "sender": alice},
			want:    commentEvent(15, "Fix crash", mention, true),
		},
		{
			name: "mention in a pull request comment (event name)", event: "pull_request_comment",
			payload: obj{"action": "created", "issue": obj{"number": 15, "title": "Fix crash"}, "comment": comment(mention, alice), "repository": hookRepository, "sender": alice},
			want:    commentEvent(15, "Fix crash", mention, true),
		},
		{
			name: "comment without a mention", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment("thanks", alice), "repository": hookRepository, "sender": alice},
		},
		{
			name: "mention of a longer login", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment(mention+".2 look", alice), "repository": hookRepository, "sender": alice},
		},
		{
			name: "edited comment", event: "issue_comment",
			payload: obj{"action": "edited", "issue": issue, "comment": comment(mention, alice), "repository": hookRepository, "sender": alice, "changes": obj{"body": obj{"from": "x"}}},
		},
		{
			name: "the bot's own comment", event: "issue_comment",
			payload: obj{"action": "created", "issue": issue, "comment": comment(mention+" is on it", bot), "repository": hookRepository, "sender": bot},
		},
		{
			name: "issue opened", event: "issues",
			payload: obj{"action": "opened", "number": 12, "issue": issue, "repository": hookRepository, "sender": alice},
			want: &forge.Event{
				Kind: forge.EventIssueOpened, Number: 12, Title: "Crash on start", Text: "It crashes.",
				HTMLURL: "https://code.example.com/acme/widgets/issues/12",
			},
		},
		{
			name: "issue opened with a mention in its body", event: "issues",
			payload: obj{"action": "opened", "issue": obj{"number": 13, "title": "Bug", "body": mention + " can you fix it?"}, "repository": hookRepository, "sender": alice},
			want:    &forge.Event{Kind: forge.EventMention, Number: 13, Title: "Bug", Text: mention + " can you fix it?"},
		},
		{
			name: "issue closed", event: "issues",
			payload: obj{"action": "closed", "issue": issue, "repository": hookRepository, "sender": alice},
		},
		{
			name: "issue opened by the bot", event: "issues",
			payload: obj{"action": "opened", "issue": issue, "repository": hookRepository, "sender": bot},
		},
		{
			name: "pull request opened", event: "pull_request",
			payload: obj{"action": "opened", "pull_request": pull("Fix crash", "Fixes #12"), "repository": hookRepository, "sender": alice},
			want:    prEvent(forge.EventPROpened, "Fix crash", "Fixes #12"),
		},
		{
			name: "pull request opened with a mention", event: "pull_request",
			payload: obj{"action": "opened", "pull_request": pull("Fix crash", mention+" review"), "repository": hookRepository, "sender": alice},
			want:    prEvent(forge.EventMention, "Fix crash", mention+" review"),
		},
		{
			name: "pull request reopened", event: "pull_request",
			payload: obj{"action": "reopened", "pull_request": pull("Fix crash", mention+" review"), "repository": hookRepository, "sender": alice},
			want:    prEvent(forge.EventPROpened, "Fix crash", mention+" review"),
		},
		{
			name: "pull request synchronized", event: "pull_request",
			payload: obj{"action": "synchronized", "pull_request": pull("Fix crash", ""), "repository": hookRepository, "sender": alice},
			want:    prEvent(forge.EventPRUpdated, "Fix crash", ""),
		},
		{
			name: "pull request synchronize, GitHub spelling", event: "pull_request",
			payload: obj{"action": "synchronize", "pull_request": pull("Fix crash", ""), "repository": hookRepository, "sender": alice},
			want:    prEvent(forge.EventPRUpdated, "Fix crash", ""),
		},
		{
			name: "pull request marked ready: WIP prefix removed", event: "pull_request",
			payload: obj{"action": "edited", "pull_request": pull("Fix crash", ""), "changes": obj{"title": obj{"from": "WIP: Fix crash"}}, "repository": hookRepository, "sender": alice},
			want:    prEvent(forge.EventPROpened, "Fix crash", ""),
		},
		{
			name: "pull request retitled, still a draft", event: "pull_request",
			payload: obj{"action": "edited", "pull_request": pull("[WIP] Fix the crash", ""), "changes": obj{"title": obj{"from": "WIP: Fix crash"}}, "repository": hookRepository, "sender": alice},
		},
		{
			name: "pull request body edited", event: "pull_request",
			payload: obj{"action": "edited", "pull_request": pull("Fix crash", "more"), "changes": obj{"body": obj{"from": "less"}}, "repository": hookRepository, "sender": alice},
		},
		{
			name: "pull request closed", event: "pull_request",
			payload: obj{"action": "closed", "pull_request": pull("Fix crash", ""), "repository": hookRepository, "sender": alice},
			want:    prEvent(forge.EventPRClosed, "Fix crash", ""),
		},
		{
			name: "pull request labelled", event: "pull_request",
			payload: obj{"action": "label_updated", "pull_request": pull("Fix crash", ""), "repository": hookRepository, "sender": alice},
		},
		{
			name: "the bot's own pull request", event: "pull_request",
			payload: obj{"action": "opened", "pull_request": pull("WIP: Fix crash", ""), "repository": hookRepository, "sender": bot},
		},
		{
			name: "the bot's own push to its pull request", event: "pull_request",
			payload: obj{"action": "synchronized", "pull_request": pull("WIP: Fix crash", ""), "repository": hookRepository, "sender": bot},
		},
		{
			name: "push to a branch", event: "push", payload: push("refs/heads/main", nil),
			want: &forge.Event{Kind: forge.EventPush, Ref: "main", SHA: "def456", ChangedPaths: pushed, HTMLURL: compare},
		},
		{
			name: "push with more commits than the payload carries", event: "push",
			payload: push("refs/heads/main", obj{"total_commits": 9}),
			want:    &forge.Event{Kind: forge.EventPush, Ref: "main", SHA: "def456", HTMLURL: compare},
		},
		{
			name: "push without a sender names the pusher", event: "push",
			payload: push("refs/heads/main", obj{"sender": nil, "pusher": obj{"login": "carol"}}),
			want:    &forge.Event{Kind: forge.EventPush, Actor: "carol", Ref: "main", SHA: "def456", ChangedPaths: pushed, HTMLURL: compare},
		},
		{
			name: "push by the bot to the default branch (a merge)", event: "push",
			payload: push("refs/heads/main", obj{"sender": bot}),
			want:    &forge.Event{Kind: forge.EventPush, Actor: testBot, Ref: "main", SHA: "def456", ChangedPaths: pushed, HTMLURL: compare},
		},
		{name: "push by the bot to its own branch", event: "push", payload: push("refs/heads/kojo/fix-12", obj{"sender": bot})},
		{name: "push of a tag", event: "push", payload: push("refs/tags/v1.0.0", nil)},
		{name: "branch deleted", event: "push", payload: push("refs/heads/old", obj{"after": strings.Repeat("0", 40)})},
		{
			name: "commit status failed", event: "status",
			payload: obj{"sha": "abc123", "state": "failure", "context": "ci/test", "description": "2 tests failed", "target_url": "https://ci.example.com/1", "repository": hookRepository, "sender": bot},
			want: &forge.Event{
				Kind: forge.EventCheckFailed, Actor: testBot, SHA: "abc123", Title: "ci/test", Text: "2 tests failed",
				HTMLURL: "https://ci.example.com/1",
			},
		},
		{
			name: "commit status errored", event: "status",
			payload: obj{"sha": "abc123", "state": "error", "context": "ci/test", "repository": hookRepository, "sender": alice},
			want:    &forge.Event{Kind: forge.EventCheckFailed, SHA: "abc123", Title: "ci/test"},
		},
		{
			name: "commit status succeeded", event: "status",
			payload: obj{"sha": "abc123", "state": "success", "context": "ci/test", "repository": hookRepository, "sender": alice},
		},
		{
			name: "commit status pending", event: "status",
			payload: obj{"sha": "abc123", "state": "pending", "context": "ci/test", "repository": hookRepository, "sender": alice},
		},
		{
			name: "workflow run failed", event: "workflow_run",
			payload: obj{"action": "completed", "workflow_run": obj{
				"name": "ci.yaml", "display_title": "fix: crash", "head_branch": "kojo/fix-12", "head_sha": "abc123",
				"conclusion": "failure", "html_url": "https://code.example.com/acme/widgets/actions/runs/7",
			}, "repository": hookRepository, "sender": bot},
			want: &forge.Event{
				Kind: forge.EventCheckFailed, Actor: testBot, Ref: "kojo/fix-12", SHA: "abc123", Title: "fix: crash",
				HTMLURL: "https://code.example.com/acme/widgets/actions/runs/7",
			},
		},
		{
			name: "workflow run succeeded", event: "workflow_run",
			payload: obj{"action": "completed", "workflow_run": obj{"conclusion": "success"}, "repository": hookRepository, "sender": alice},
		},
		{
			name: "workflow run in progress", event: "workflow_run",
			payload: obj{"action": "in_progress", "workflow_run": obj{"conclusion": ""}, "repository": hookRepository, "sender": alice},
		},
		{
			name: "Forgejo Actions run failed on a branch", event: "action_run_failure",
			payload: obj{"action": "failure", "run": obj{
				"title": "fix: crash", "prettyref": "kojo/fix-12", "commit_sha": "abc123",
				"html_url":   "https://code.example.com/acme/widgets/actions/runs/7",
				"repository": hookRepository, "trigger_user": bot,
			}},
			want: &forge.Event{
				Kind: forge.EventCheckFailed, Actor: testBot, Ref: "kojo/fix-12", SHA: "abc123", Title: "fix: crash",
				HTMLURL: "https://code.example.com/acme/widgets/actions/runs/7",
			},
		},
		{
			name: "Forgejo Actions run failed on a pull request", event: "action_run_failure",
			payload: obj{"action": "failure", "run": obj{"title": "ci", "prettyref": "#15", "commit_sha": "abc123", "repository": hookRepository, "trigger_user": alice}},
			want:    &forge.Event{Kind: forge.EventCheckFailed, Number: 15, IsPR: true, SHA: "abc123", Title: "ci"},
		},
		{name: "Forgejo Actions run without a repository", event: "action_run_failure", payload: obj{"action": "failure", "run": obj{"title": "ci"}}},
		{name: "Forgejo Actions run succeeded", event: "action_run_success", payload: obj{"run": obj{"repository": hookRepository}}},
		{name: "unhandled event", event: "release", payload: obj{"action": "published", "repository": hookRepository, "sender": alice}},
		{name: "no event header", event: "", payload: obj{"repository": hookRepository}},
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

func TestParseWebhook_BotLookup(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	for range 3 {
		r, body := delivery("issues", obj{"action": "opened", "issue": obj{"number": 1}, "repository": hookRepository, "sender": alice})
		_, err := f.ParseWebhook(r, body)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, api.count("GET /user"), "the bot's login is asked once")

	// When it cannot be asked, the delivery fails so that the forge retries.
	api2, f2 := newFake(t)
	api2.json("GET /user", 500, obj{"message": "boom"})
	r, body := delivery("issues", obj{"action": "opened", "issue": obj{"number": 1}, "repository": hookRepository, "sender": alice})
	_, err := f2.ParseWebhook(r, body)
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
		{"@kojo.dev fix this", false},
		{"@kojo-dev fix this", false},
		{"@kojobot fix this", false},
		{"mail dev@kojo.io", false},
		{"@kojo-dev and @kojo", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, mentions(tt.text, "kojo"), "%q", tt.text)
	}
}
