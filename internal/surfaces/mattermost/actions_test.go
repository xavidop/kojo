package mattermost

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

var openPR = chat.Approval{
	ID:    "ap_42",
	Title: "Open the pull request?",
	Text:  "Branch `kojo/fix-login` is ready: **3** files changed. cc @channel",
	Options: []chat.Option{
		{Value: "approve", Label: "Approve", Style: "primary"},
		{Value: "deny", Label: "Deny", Style: "danger"},
	},
}

func TestAskApprovalPostsSignedButtons(t *testing.T) {
	s := newStack(t)
	root := s.fake.say(ana, chanFactory.ID, "@kojo fix it", "")

	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, root.ID), openPR)
	require.NoError(t, err)
	assert.Equal(t, thread(chanFactory.ID, root.ID), ref.Thread)

	p := s.fake.stored(ref.MessageID)
	assert.Equal(t, root.ID, p.RootID, "the question is asked in the thread")
	assert.Empty(t, p.Message, "the approval is the attachment; the text stays empty so that resolving it is not an edit of the text")

	att := attachmentOf(t, p)
	assert.Equal(t, "Open the pull request?", att.Title)
	assert.Equal(t, "Open the pull request?", att.Fallback)
	assert.Equal(t, "Branch `kojo/fix-login` is ready: **3** files changed. cc @\u200bchannel", att.Text)
	require.Len(t, att.Actions, 2)

	alnum := regexp.MustCompile(`^[a-zA-Z0-9]+$`)
	for i, want := range []struct{ name, style, value string }{{"Approve", "primary", "approve"}, {"Deny", "danger", "deny"}} {
		act := att.Actions[i]
		assert.Regexp(t, alnum, act.ID, "Mattermost only takes letters and digits in an action ID")
		assert.Equal(t, "button", act.Type)
		assert.Equal(t, want.name, act.Name)
		assert.Equal(t, want.style, act.Style)
		assert.Equal(t, s.kojo.URL+"/mattermost/actions", act.Integration.URL, "clicks go to kōjō's public URL")
		assert.Equal(t, map[string]string{
			"approval":  "ap_42",
			"value":     want.value,
			"thread":    root.ID,
			"signature": s.adapter.sign(chanFactory.ID, root.ID, "ap_42", want.value),
		}, act.Integration.Context)
		assert.Len(t, act.Integration.Context["signature"], 64, "an HMAC-SHA256 in hex")
	}
	assert.NotEqual(t, att.Actions[0].ID, att.Actions[1].ID)
	assert.NotEqual(t, att.Actions[0].Integration.Context["signature"], att.Actions[1].Integration.Context["signature"])
}

func TestAskApprovalDefaults(t *testing.T) {
	s := newStack(t)

	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), chat.Approval{ID: "ap_1", Options: []chat.Option{{Value: "later"}}})
	require.NoError(t, err)
	att := attachmentOf(t, s.fake.stored(ref.MessageID))
	assert.Equal(t, "Approval needed", att.Title, "an approval without title and text still says something")
	require.Len(t, att.Actions, 1)
	assert.Equal(t, "later", att.Actions[0].Name, "the value stands in for a missing label")
	assert.Equal(t, "default", att.Actions[0].Style)

	ref, err = s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), chat.Approval{ID: "ap_2", Text: "Merge?"})
	require.NoError(t, err)
	att = attachmentOf(t, s.fake.stored(ref.MessageID))
	assert.Empty(t, att.Title)
	assert.Equal(t, "Merge?", att.Fallback)
	require.Len(t, att.Actions, 2, "Approve and Deny when no options are given")
	assert.Equal(t, "Approve", att.Actions[0].Name)
	assert.Equal(t, "Deny", att.Actions[1].Name)
}

func TestAskApprovalRefusesBadApprovals(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)
	in := thread(chanFactory.ID, "")

	_, err := s.adapter.AskApproval(ctx, in, chat.Approval{Title: "x"})
	assert.ErrorContains(t, err, "has no ID")
	_, err = s.adapter.AskApproval(ctx, in, chat.Approval{ID: "a", Options: []chat.Option{{Label: "x"}}})
	assert.ErrorContains(t, err, "has no value")
	_, err = s.adapter.AskApproval(ctx, in, chat.Approval{ID: "a", Options: []chat.Option{{Value: "x"}, {Value: "x"}}})
	assert.ErrorContains(t, err, "listed twice")
	_, err = s.adapter.AskApproval(ctx, in, chat.Approval{ID: "a", Options: make([]chat.Option, maxOptions+1)})
	assert.ErrorContains(t, err, "at most")
	_, err = s.adapter.AskApproval(ctx, thread("", ""), chat.Approval{ID: "a"})
	assert.ErrorContains(t, err, "has no channel")
	assert.Empty(t, s.fake.botPosts())
}

func TestApprovalRoundTrip(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)
	root := s.fake.say(ana, chanFactory.ID, "@kojo fix it", "")
	ref, err := s.adapter.AskApproval(ctx, thread(chanFactory.ID, root.ID), openPR)
	require.NoError(t, err)

	// Like the engine, the handler resolves the approval while it handles
	// the click, with the message reference of the action.
	s.handler.onAction = func(a chat.Action) {
		assert.NoError(t, s.adapter.ResolveApproval(ctx, a.Message, openPR, "Approved by "+a.UserName))
	}
	status, body := s.fake.click(ref.MessageID, "option0", ana, nil)
	require.Equal(t, http.StatusOK, status, body)

	actions := s.handler.Actions()
	require.Len(t, actions, 1)
	assert.Equal(t, chat.Action{
		ApprovalID: "ap_42",
		Value:      "approve",
		UserID:     ana.ID,
		UserName:   "Ana Ruiz",
		UserEmail:  "ana@example.com",
		Message:    chat.MessageRef{Thread: thread(chanFactory.ID, root.ID), MessageID: ref.MessageID},
	}, actions[0])

	assert.Contains(t, body, `"update"`, "the resolved message travels in the answer to the click")
	assert.Zero(t, s.fake.called("PUT /posts/"+ref.MessageID+"/patch"), "and the post is not edited through the API")
	p := s.fake.stored(ref.MessageID)
	att := attachmentOf(t, p)
	assert.Empty(t, att.Actions, "the buttons are gone")
	assert.Equal(t, "Open the pull request?", att.Title)
	assert.Equal(t, "Branch `kojo/fix-login` is ready: **3** files changed. cc @\u200bchannel\n\nApproved by Ana Ruiz", att.Text)
	assert.Empty(t, p.Message)
	assert.Empty(t, s.adapter.clicks, "no click stays registered")
}

func TestClickThatResolvesNothingLeavesTheMessage(t *testing.T) {
	s := newStack(t)
	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)

	// What the engine does with a click from someone who may not decide.
	status, body := s.fake.click(ref.MessageID, "option0", ana, nil)
	require.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{}`, body)
	assert.Len(t, attachmentOf(t, s.fake.stored(ref.MessageID)).Actions, 2, "the buttons stay")
}

func TestResolveApprovalOutsideAClickEditsThePost(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)
	ref, err := s.adapter.AskApproval(ctx, thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)

	require.NoError(t, s.adapter.ResolveApproval(ctx, ref, openPR, "Approved by Ana Ruiz"))
	assert.Equal(t, 1, s.fake.called("PUT /posts/"+ref.MessageID+"/patch"))
	p := s.fake.stored(ref.MessageID)
	att := attachmentOf(t, p)
	assert.Empty(t, att.Actions)
	assert.True(t, strings.HasSuffix(att.Text, "\n\nApproved by Ana Ruiz"))
	assert.Empty(t, p.Message)
}

func TestResolveApprovalAfterASlowClickEditsThePost(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)
	s.adapter.ackBudget = 20 * time.Millisecond
	s.handler.delay = 150 * time.Millisecond
	ref, err := s.adapter.AskApproval(ctx, thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)
	resolved := make(chan error, 1)
	s.handler.onAction = func(a chat.Action) {
		resolved <- s.adapter.ResolveApproval(ctx, a.Message, openPR, "Approved by "+a.UserName)
	}

	// The click is answered before the handler is done, so the answer
	// cannot carry the resolved message.
	status, body := s.fake.click(ref.MessageID, "option0", ana, nil)
	require.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{}`, body)

	select {
	case err := <-resolved:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not resolve the approval")
	}
	assert.Equal(t, 1, s.fake.called("PUT /posts/"+ref.MessageID+"/patch"), "the handler's resolve falls back to the API")
	assert.Empty(t, attachmentOf(t, s.fake.stored(ref.MessageID)).Actions)
}

func TestApprovalAtTheTopOfAChannelStartsAThread(t *testing.T) {
	s := newStack(t)
	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)

	status, _ := s.fake.click(ref.MessageID, "option1", bo, nil)
	require.Equal(t, http.StatusOK, status)
	actions := s.handler.Actions()
	require.Len(t, actions, 1)
	assert.Equal(t, "deny", actions[0].Value)
	assert.Equal(t, "Bo", actions[0].UserName)
	assert.Equal(t, ref.MessageID, actions[0].Message.Thread.ThreadID, "what the engine says about the click goes under the approval")
}

func TestClickWithoutAnEmailStillArrives(t *testing.T) {
	s := newStack(t)
	s.fake.setHideEmails(true)
	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)

	status, _ := s.fake.click(ref.MessageID, "option0", ana, nil)
	require.Equal(t, http.StatusOK, status)
	actions := s.handler.Actions()
	require.Len(t, actions, 1)
	assert.Empty(t, actions[0].UserEmail, "without an email the engine finds no operator role and refuses the decision")
	assert.Equal(t, ana.ID, actions[0].UserID)
}

func TestForgedClicksAreRefused(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)
	root := s.fake.say(ana, chanFactory.ID, "@kojo fix it", "")
	ref, err := s.adapter.AskApproval(ctx, thread(chanFactory.ID, root.ID), openPR)
	require.NoError(t, err)
	other, err := s.adapter.AskApproval(ctx, thread(chanBuilds.ID, ""), chat.Approval{ID: "ap_other", Title: "Merge?"})
	require.NoError(t, err)
	otherSig := attachmentOf(t, s.fake.stored(other.MessageID)).Actions[0].Integration.Context["signature"]

	context := func(req map[string]any) map[string]any { return req["context"].(map[string]any) }
	for name, forge := range map[string]func(req map[string]any){
		"no signature":                func(req map[string]any) { delete(context(req), "signature") },
		"an empty signature":          func(req map[string]any) { context(req)["signature"] = "" },
		"a made-up signature":         func(req map[string]any) { context(req)["signature"] = strings.Repeat("ab", 32) },
		"a signature that is not hex": func(req map[string]any) { context(req)["signature"] = "not hex" },
		"a signature that is not a string": func(req map[string]any) {
			context(req)["signature"] = 12345
		},
		"deny turned into approve": func(req map[string]any) {
			// The context of the Deny button, with the value changed.
			context(req)["value"] = "approve"
		},
		"another approval's ID":        func(req map[string]any) { context(req)["approval"] = "ap_other" },
		"another approval's signature": func(req map[string]any) { context(req)["signature"] = otherSig },
		"another channel":              func(req map[string]any) { req["channel_id"] = chanBuilds.ID },
		"another thread":               func(req map[string]any) { context(req)["thread"] = "" },
		"no context":                   func(req map[string]any) { delete(req, "context") },
	} {
		status, body := s.fake.click(ref.MessageID, "option1", ana, forge)
		assert.Equal(t, http.StatusUnauthorized, status, "%s: %s", name, body)
	}
	assert.Empty(t, s.handler.Actions(), "no forged click reaches the engine")
	assert.Contains(t, s.logs.String(), "a click was refused")
	assert.NotContains(t, s.logs.String(), testSecret)

	// The untouched click still works.
	status, _ := s.fake.click(ref.MessageID, "option1", ana, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Len(t, s.handler.Actions(), 1)
}

func TestClicksSignedWithAnotherSecretAreRefused(t *testing.T) {
	s := newStack(t)
	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)

	// A second kōjō with its own secret, as after a restart without a
	// configured action_secret.
	restarted, err := New(config.Mattermost{URL: s.fake.url(), Token: fakeToken}, s.kojo.URL, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	handler := &recorder{}
	srv := httptest.NewServer(restarted.Routes(handler)[ActionsPath])
	t.Cleanup(srv.Close)

	att := attachmentOf(t, s.fake.stored(ref.MessageID))
	status, _ := postJSON(t, srv.URL, map[string]any{
		"user_id": ana.ID, "post_id": ref.MessageID, "channel_id": chanFactory.ID,
		"context": att.Actions[0].Integration.Context,
	})
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Empty(t, handler.Actions())
}

func TestActionsEndpointRefusesWhatIsNotAClick(t *testing.T) {
	s := newStack(t)
	url := s.kojo.URL + ActionsPath

	resp, err := http.Get(url)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	assert.Equal(t, http.MethodPost, resp.Header.Get("Allow"))

	resp, err = http.Post(url, "application/json", strings.NewReader("not json"))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, err = http.Post(url, "application/json", strings.NewReader(`{"context":"`+strings.Repeat("x", maxActionBody)+`"}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)

	// Signed, but it names nobody: a click always has a user and a post.
	status, _ := postJSON(t, url, map[string]any{
		"channel_id": chanFactory.ID,
		"context": map[string]string{
			"approval": "ap_42", "value": "approve", "thread": "",
			"signature": s.adapter.sign(chanFactory.ID, "", "ap_42", "approve"),
		},
	})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Empty(t, s.handler.Actions())
}

func TestClickTheHandlerRefusesCanBeClickedAgain(t *testing.T) {
	s := newStack(t)
	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)
	s.handler.fail(nil, errors.New("the store is down"))

	status, _ := s.fake.click(ref.MessageID, "option0", ana, nil)
	assert.Equal(t, http.StatusInternalServerError, status, "Mattermost shows the user that the click failed")
	assert.Empty(t, s.handler.Actions())

	status, _ = s.fake.click(ref.MessageID, "option0", ana, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Len(t, s.handler.Actions(), 1)
}

func TestSlowClickIsAnsweredWithinTheBudget(t *testing.T) {
	s := newStack(t)
	s.adapter.ackBudget = 30 * time.Millisecond
	s.handler.delay = time.Second
	ref, err := s.adapter.AskApproval(ctxT(t), thread(chanFactory.ID, ""), openPR)
	require.NoError(t, err)

	start := time.Now()
	status, _ := s.fake.click(ref.MessageID, "option0", ana, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Less(t, time.Since(start), 800*time.Millisecond, "the answer does not wait for a slow handler")
	require.Eventually(t, func() bool { return len(s.handler.Actions()) == 1 }, 5*time.Second, 5*time.Millisecond,
		"the handler still gets the click")
}

func TestResolveApproval(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)

	t.Run("an empty outcome only removes the buttons", func(t *testing.T) {
		ref, err := s.adapter.AskApproval(ctx, thread(chanFactory.ID, ""), openPR)
		require.NoError(t, err)
		require.NoError(t, s.adapter.ResolveApproval(ctx, ref, openPR, " "))
		att := attachmentOf(t, s.fake.stored(ref.MessageID))
		assert.Empty(t, att.Actions)
		assert.Equal(t, "Branch `kojo/fix-login` is ready: **3** files changed. cc @\u200bchannel", att.Text)
	})

	t.Run("an approval without text shows only the outcome", func(t *testing.T) {
		ap := chat.Approval{ID: "ap_9", Title: "Merge?"}
		ref, err := s.adapter.AskApproval(ctx, thread(chanFactory.ID, ""), ap)
		require.NoError(t, err)
		require.NoError(t, s.adapter.ResolveApproval(ctx, ref, ap, "Denied by @ana"))
		att := attachmentOf(t, s.fake.stored(ref.MessageID))
		assert.Equal(t, "Merge?", att.Title)
		assert.Equal(t, "Denied by @\u200bana", att.Text)
	})

	t.Run("errors", func(t *testing.T) {
		assert.ErrorContains(t, s.adapter.ResolveApproval(ctx, chat.MessageRef{}, openPR, "x"), "reference is incomplete")
		gone := chat.MessageRef{Thread: thread(chanFactory.ID, ""), MessageID: "nosuchpostnosuchpostnosuch"}
		assert.ErrorContains(t, s.adapter.ResolveApproval(ctx, gone, openPR, "x"), "HTTP 404")
	})
}

func TestSignature(t *testing.T) {
	s := newStack(t)
	a := s.adapter

	sig := a.sign("chan", "thread", "ap", "approve")
	assert.True(t, a.verify(sig, "chan", "thread", "ap", "approve"))
	assert.False(t, a.verify(sig, "chan", "thread", "ap", "deny"))
	assert.False(t, a.verify(strings.ToUpper(sig)+"00", "chan", "thread", "ap", "approve"))
	assert.False(t, a.verify("", "chan", "thread", "ap", "approve"))

	// Fields cannot be shifted into one another.
	assert.NotEqual(t, a.sign("ab", "c", "d", "e"), a.sign("a", "bc", "d", "e"))
	assert.NotEqual(t, a.sign("a", "", "b", "c"), a.sign("a", "b", "", "c"))
}
