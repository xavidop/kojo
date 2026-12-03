package discord

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/test/discordmock"
)

const (
	postRoute     = "POST /channels/:id/messages"
	editRoute     = "PATCH /channels/:id/messages/:id"
	callbackRoute = "POST /interactions/:id/:token/callback"
)

// offline is an adapter with a mock behind it and no gateway connection:
// posting needs none.
func offline(t *testing.T) (*discordmock.Mock, *Adapter) {
	t.Helper()
	mock := newMock(t)
	return mock, newAdapter(t, mock)
}

func TestPostRepliesToTheMessage(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	sent, err := s.mock.SendMention(channel, ana.ID, "status?")
	require.NoError(t, err)
	in := s.handler.waitMessages(t, 1)[0]

	ref, err := s.adapter.Post(t.Context(), in.Thread, chat.Outgoing{Text: "All **green**, see [the run](https://ci.example.com/1). @everyone"})
	require.NoError(t, err)
	assert.Equal(t, chat.MessageRef{
		Thread:    chat.Thread{Surface: "discord", Channel: channel, ThreadID: sent.ID},
		MessageID: ref.MessageID,
	}, ref)

	msg, ok := s.mock.Message(ref.MessageID)
	require.True(t, ok)
	assert.Equal(t, "All **green**, see [the run](https://ci.example.com/1). @everyone", msg.Content)
	assert.Equal(t, sent.ID, msg.ReplyTo, "the answer is a reply to the request")
	assert.True(t, msg.PingsReply, "which tells its author that the answer is there")
	assert.Equal(t, []string{}, msg.AllowedParse, "nothing in the text notifies anyone")
	assert.Equal(t, flagSuppressEmbeds, msg.Flags)
	assert.Equal(t, []string{"DiscordBot (https://github.com/xavidop/kojo, dev)"}, s.mock.UserAgents())
}

func TestPostWithoutAThreadIsAPlainMessage(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)

	// What a schedule's notify: discord:<channel id> leads to.
	ref, err := a.Post(t.Context(), chat.Thread{Surface: Surface, Channel: channel}, chat.Outgoing{Text: "Nightly digest"})
	require.NoError(t, err)
	msg, _ := mock.Message(ref.MessageID)
	assert.Empty(t, msg.ReplyTo)
	assert.Empty(t, ref.Thread.ThreadID)
}

func TestPostToAUser(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)

	for range 2 {
		ref, err := a.Post(t.Context(), chat.Thread{Surface: Surface, Channel: "user:" + ana.ID}, chat.Outgoing{Text: "hello"})
		require.NoError(t, err)
		assert.Equal(t, mock.DMChannel(ana.ID), ref.Thread.Channel, "the ref names the DM channel, so it can be updated")
	}
	assert.Equal(t, 1, mock.APICalls("POST /users/@me/channels"), "the DM channel is opened once")
	assert.Len(t, mock.Messages(), 2)
}

func TestPostRejectsWhatIsNotAnID(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	ctx := t.Context()

	for _, ch := range []string{"", "general", "#general", "user:ana", "../../users/@me", "user:"} {
		_, err := a.Post(ctx, chat.Thread{Channel: ch}, chat.Outgoing{Text: "x"})
		assert.Error(t, err, ch)
	}
	_, err := a.Post(ctx, chat.Thread{Channel: channel, ThreadID: "1700000000.000100"}, chat.Outgoing{Text: "x"})
	require.ErrorContains(t, err, "not a message ID")
	_, err = a.Post(ctx, chat.Thread{Channel: channel}, chat.Outgoing{Text: " \n "})
	require.ErrorContains(t, err, "empty")
	assert.Empty(t, mock.Messages())
	assert.Equal(t, 0, mock.APICalls(postRoute))
}

func TestPostSplitsALongText(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	sent, err := s.mock.SendMention(channel, ana.ID, "report")
	require.NoError(t, err)
	in := s.handler.waitMessages(t, 1)[0]

	var b strings.Builder
	for i := range 60 {
		b.WriteString("Paragraph " + strings.Repeat("word ", 20) + "\n\n")
		if i == 30 {
			b.WriteString("```go\n" + strings.Repeat("fmt.Println(\"x\")\n", 30) + "```\n\n")
		}
	}
	ref, err := s.adapter.Post(t.Context(), in.Thread, chat.Outgoing{Text: b.String()})
	require.NoError(t, err)

	msgs := s.mock.Messages()
	require.Greater(t, len(msgs), 2)
	assert.Equal(t, msgs[0].ID, ref.MessageID, "the ref is the first part")
	for i, m := range msgs {
		assert.LessOrEqual(t, utf8.RuneCountInString(m.Content), 2000)
		assert.Zero(t, strings.Count(m.Content, "```")%2, "part %d leaves no code block open", i)
		if i == 0 {
			assert.Equal(t, sent.ID, m.ReplyTo)
		} else {
			assert.Empty(t, m.ReplyTo, "the following parts are plain messages")
		}
	}
}

func TestPostFallsBackToAPlainMessageWithoutReadMessageHistory(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	sent, err := s.mock.SendMention(channel, ana.ID, "status?")
	require.NoError(t, err)
	in := s.handler.waitMessages(t, 1)[0]
	s.mock.DenyReplies(channel)

	ref, err := s.adapter.Post(t.Context(), in.Thread, chat.Outgoing{Text: "All green."})
	require.NoError(t, err)
	msg, ok := s.mock.Message(ref.MessageID)
	require.True(t, ok)
	assert.Equal(t, "All green.", msg.Content)
	assert.Empty(t, msg.ReplyTo)
	assert.Equal(t, sent.ID, ref.Thread.ThreadID)
	assert.Equal(t, 2, s.mock.APICalls(postRoute))
}

func TestPostToADeletedMessageStillPosts(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)

	// fail_if_not_exists is false: Discord posts a plain message.
	ref, err := a.Post(t.Context(), chat.Thread{Channel: channel, ThreadID: "599999999999999999"}, chat.Outgoing{Text: "Done."})
	require.NoError(t, err)
	msg, _ := mock.Message(ref.MessageID)
	assert.Empty(t, msg.ReplyTo)
}

func TestPostReportsAnAPIError(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	a.rest.token = "revoked"

	_, err := a.Post(t.Context(), chat.Thread{Channel: channel}, chat.Outgoing{Text: "x"})
	require.ErrorContains(t, err, "discord: post message (part 1 of 1): POST /channels/:id/messages: HTTP 401")
	assert.NotContains(t, err.Error(), "revoked")
	apiErr, ok := errors.AsType[*APIError](err)
	require.True(t, ok)
	assert.Equal(t, 401, apiErr.Status)
	assert.Empty(t, mock.Messages())
}

func TestUpdate(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	ctx := t.Context()

	ref, err := a.Post(ctx, chat.Thread{Channel: channel}, chat.Outgoing{Text: "Working…"})
	require.NoError(t, err)
	require.NoError(t, a.Update(ctx, ref, chat.Outgoing{Text: "#### Result\n__Fixed__ `TestQueue`"}))

	msg, _ := mock.Message(ref.MessageID)
	assert.Equal(t, "**Result**\n**Fixed** `TestQueue`", msg.Content)
	assert.Equal(t, 1, msg.Edits)
	assert.Equal(t, []string{}, msg.AllowedParse)
	assert.Len(t, mock.Messages(), 1)

	// A text too long for one message keeps its start in the message
	// and continues in a reply to it.
	long := strings.Repeat("A line of the report that goes on for a while.\n\n", 70)
	require.NoError(t, a.Update(ctx, ref, chat.Outgoing{Text: long}))
	msgs := mock.Messages()
	require.Len(t, msgs, 2)
	assert.Equal(t, 2, msgs[0].Edits)
	assert.Equal(t, ref.MessageID, msgs[1].ReplyTo)
	assert.False(t, msgs[1].PingsReply)
	assert.Equal(t, strings.TrimSpace(long), msgs[0].Content+"\n\n"+msgs[1].Content)

	require.ErrorContains(t, a.Update(ctx, chat.MessageRef{}, chat.Outgoing{Text: "x"}), "incomplete")
	require.ErrorContains(t, a.Update(ctx, ref, chat.Outgoing{Text: ""}), "empty")
	err = a.Update(ctx, chat.MessageRef{Thread: chat.Thread{Channel: channel}, MessageID: "599999999999999999"}, chat.Outgoing{Text: "x"})
	require.ErrorContains(t, err, "HTTP 404 Unknown Message (code 10008)")
}

func TestAskApprovalPostsButtons(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)

	ap := chat.Approval{ID: "01JAPPROVAL", Title: "Open a pull request?", Text: "1 file changed, **tests pass**.", Options: []chat.Option{
		{Value: "approve", Label: "Approve", Style: "primary"},
		{Value: "deny", Label: "Deny", Style: "danger"},
		{Value: "later", Label: ""},
	}}
	ref, err := a.AskApproval(t.Context(), chat.Thread{Surface: Surface, Channel: channel}, ap)
	require.NoError(t, err)

	msg, ok := mock.Message(ref.MessageID)
	require.True(t, ok)
	assert.Equal(t, "### Open a pull request?\n1 file changed, **tests pass**.", msg.Content)
	assert.Equal(t, []discordmock.Button{
		{Label: "Approve", CustomID: "kojo:approval:01JAPPROVAL:approve", Style: styleSuccess},
		{Label: "Deny", CustomID: "kojo:approval:01JAPPROVAL:deny", Style: styleDanger},
		{Label: "later", CustomID: "kojo:approval:01JAPPROVAL:later", Style: styleSecondary},
	}, msg.Buttons)
}

func TestAskApprovalDefaultsAndLimits(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	ctx := t.Context()
	thread := chat.Thread{Channel: channel}

	// No options: Approve and Deny. No title or text: a default title.
	ref, err := a.AskApproval(ctx, thread, chat.Approval{ID: "a1"})
	require.NoError(t, err)
	msg, _ := mock.Message(ref.MessageID)
	assert.Equal(t, "### Approval needed", msg.Content)
	require.Len(t, msg.Buttons, 2)
	assert.Equal(t, "Approve", msg.Buttons[0].Label)

	// Seven options take two rows of buttons.
	var many []chat.Option
	for _, v := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		many = append(many, chat.Option{Value: v, Label: strings.ToUpper(v)})
	}
	ref, err = a.AskApproval(ctx, thread, chat.Approval{ID: "a2", Title: "Pick", Options: many})
	require.NoError(t, err)
	msg, _ = mock.Message(ref.MessageID)
	assert.Len(t, msg.Buttons, 7)

	// A title is shown as it is, and a long text is cut to one message
	// with room left for the outcome.
	long := strings.Repeat("A long line of explanation. ", 200) + "\n\n```json\n" + strings.Repeat("{\"k\": 1}\n", 50) + "```"
	ref, err = a.AskApproval(ctx, thread, chat.Approval{ID: "a3", Title: "Merge *now*?\nReally", Text: long})
	require.NoError(t, err)
	msg, _ = mock.Message(ref.MessageID)
	assert.True(t, strings.HasPrefix(msg.Content, "### Merge \\*now\\*? Really\n"), msg.Content[:40])
	assert.True(t, strings.HasSuffix(msg.Content, "\n…"))
	assert.LessOrEqual(t, units(msg.Content), maxContent-outcomeReserve)

	bad := map[string]chat.Approval{
		"no ID":            {},
		"contains a colon": {ID: "a:b"},
		"no value":         {ID: "x", Options: []chat.Option{{Label: "Go"}}},
		"listed twice":     {ID: "x", Options: []chat.Option{{Value: "a"}, {Value: "a"}}},
		"26 options":       {ID: "x", Options: make([]chat.Option, 26)},
		"longer than":      {ID: strings.Repeat("i", 90), Options: []chat.Option{{Value: "approve"}}},
	}
	before := mock.APICalls(postRoute)
	for want, ap := range bad {
		_, err := a.AskApproval(ctx, thread, ap)
		require.ErrorContains(t, err, want)
	}
	assert.Equal(t, before, mock.APICalls(postRoute), "a bad approval is not sent")
}

func TestApprovalRoundTrip(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	ctx := t.Context()

	sent, err := s.mock.SendMention(channel, ana.ID, "fix the adder")
	require.NoError(t, err)
	in := s.handler.waitMessages(t, 1)[0]

	ap := chat.Approval{ID: "01JAPPROVAL", Title: "Open a pull request?", Text: "1 file changed."}
	ref, err := s.adapter.AskApproval(ctx, in.Thread, ap)
	require.NoError(t, err)
	asked, _ := s.mock.Message(ref.MessageID)
	assert.Equal(t, sent.ID, asked.ReplyTo, "the question answers the request")

	// Ana clicks Approve. The click is acknowledged well within the
	// three seconds Discord allows, without changing the message.
	click, err := s.mock.ClickButton(ref.MessageID, "Approve", ana.ID)
	require.NoError(t, err)
	assert.Equal(t, callbackDeferredUpdate, click.Callback)
	assert.Less(t, click.After, 3*time.Second)

	require.Eventually(t, func() bool { return len(s.handler.Actions()) == 1 }, wait, 5*time.Millisecond)
	assert.Equal(t, chat.Action{
		ApprovalID: "01JAPPROVAL",
		Value:      "approve",
		UserID:     ana.ID,
		UserName:   "Ana Ruiz",
		UserEmail:  "ana@example.com",
		Roles:      []string{config.RoleOperator},
		Message: chat.MessageRef{
			Thread:    chat.Thread{Surface: "discord", Channel: channel, ThreadID: ref.MessageID},
			MessageID: ref.MessageID,
		},
	}, s.handler.Actions()[0])
	still, _ := s.mock.Message(ref.MessageID)
	assert.Len(t, still.Buttons, 2, "the buttons stay until the engine has decided")

	// The engine resolves the approval: the buttons give way to the outcome.
	require.NoError(t, s.adapter.ResolveApproval(ctx, s.handler.Actions()[0].Message, ap, "Approved by **Ana Ruiz**"))
	resolved, _ := s.mock.Message(ref.MessageID)
	assert.Equal(t, "### Open a pull request?\n1 file changed.\n-# Approved by **Ana Ruiz**", resolved.Content)
	assert.Empty(t, resolved.Buttons)
	assert.Equal(t, 1, resolved.Edits)

	// The buttons are gone: there is nothing left to click.
	_, err = s.mock.ClickButton(ref.MessageID, "Approve", ana.ID)
	require.ErrorContains(t, err, `has no button "Approve"`)
	assert.Empty(t, s.mock.Followups())
}

func TestClickBySomeoneWithoutARole(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	ctx := t.Context()

	ap := chat.Approval{ID: "01JAPPROVAL", Title: "Merge?"}
	ref, err := s.adapter.AskApproval(ctx, chat.Thread{Channel: channel}, ap)
	require.NoError(t, err)

	_, err = s.mock.ClickButton(ref.MessageID, "Approve", cy.ID)
	require.NoError(t, err, "the click is acknowledged whoever made it")
	require.Eventually(t, func() bool { return len(s.handler.Actions()) == 1 }, wait, 5*time.Millisecond)
	action := s.handler.Actions()[0]
	assert.Empty(t, action.Roles, "which is what makes the engine refuse the decision")
	assert.Empty(t, action.UserEmail)

	// What the engine then does: say so under the approval, and leave
	// the buttons.
	notice, err := s.adapter.Post(ctx, action.Message.Thread, chat.Outgoing{Text: "cy cannot decide this: it needs the operator role in kōjō."})
	require.NoError(t, err)
	posted, _ := s.mock.Message(notice.MessageID)
	assert.Equal(t, ref.MessageID, posted.ReplyTo)
	asked, _ := s.mock.Message(ref.MessageID)
	assert.Len(t, asked.Buttons, 2)
	assert.Zero(t, asked.Edits)
}

func TestClickInADirectMessage(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	ctx := t.Context()

	ref, err := s.adapter.AskApproval(ctx, chat.Thread{Channel: "user:" + ana.ID}, chat.Approval{ID: "dm1", Title: "Merge?"})
	require.NoError(t, err)

	// The click carries no roles: they are looked up in the server.
	_, err = s.mock.ClickButton(ref.MessageID, "Deny", ana.ID)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(s.handler.Actions()) == 1 }, wait, 5*time.Millisecond)
	action := s.handler.Actions()[0]
	assert.Equal(t, "deny", action.Value)
	assert.Equal(t, []string{config.RoleOperator}, action.Roles)
	assert.Equal(t, s.mock.DMChannel(ana.ID), action.Message.Thread.Channel)
	assert.Equal(t, 1, s.mock.APICalls(memberRoute))

	// Someone who has left the server decides nothing, and is told.
	ref, err = s.adapter.AskApproval(ctx, chat.Thread{Channel: "user:" + eve.ID}, chat.Approval{ID: "dm2", Title: "Merge?"})
	require.NoError(t, err)
	click, err := s.mock.ClickButton(ref.MessageID, "Approve", eve.ID)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(s.mock.Followups()) == 1 }, wait, 5*time.Millisecond)
	assert.Equal(t, discordmock.Followup{InteractionID: click.InteractionID, Content: noticeNotMember, Flags: flagEphemeral}, s.mock.Followups()[0])
	assert.Len(t, s.handler.Actions(), 1)
}

func TestClickTheHandlerRefuses(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	ref, err := s.adapter.AskApproval(t.Context(), chat.Thread{Channel: channel}, chat.Approval{ID: "a1", Title: "Merge?"})
	require.NoError(t, err)
	s.handler.fail(errors.New("the database is down"))

	click, err := s.mock.ClickButton(ref.MessageID, "Approve", ana.ID)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(s.mock.Followups()) == 1 }, wait, 5*time.Millisecond)
	// Only who clicked sees it.
	assert.Equal(t, discordmock.Followup{InteractionID: click.InteractionID, Content: noticeClickFailed, Flags: flagEphemeral}, s.mock.Followups()[0])
}

func TestClicksTheAdapterIgnores(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	ref, err := s.adapter.AskApproval(t.Context(), chat.Thread{Channel: channel}, chat.Approval{ID: "a1", Title: "Merge?"})
	require.NoError(t, err)
	message := map[string]any{"id": ref.MessageID, "channel_id": channel}
	user := map[string]any{"id": ana.ID, "username": "ana"}
	member := map[string]any{"roles": []string{roleOps}, "user": user}
	click := func(id string, over map[string]any) map[string]any {
		ev := map[string]any{
			"id": id, "application_id": discordmock.ApplicationID, "type": 3, "token": "tok-" + id,
			"guild_id": discordmock.GuildID, "channel_id": channel, "member": member, "message": message,
			"data": map[string]any{"custom_id": "kojo:approval:a1:approve", "component_type": 2},
		}
		for k, v := range over {
			ev[k] = v
		}
		return ev
	}
	for _, ev := range []map[string]any{
		click("701", map[string]any{"type": 2}), // a slash command
		click("702", map[string]any{"data": map[string]any{"custom_id": "someone:else", "component_type": 2}}),
		click("703", map[string]any{"data": map[string]any{"custom_id": "kojo:approval:a1:approve", "component_type": 3}}),
		click("704", map[string]any{"data": map[string]any{"custom_id": "kojo:approval::approve", "component_type": 2}}),
		click("705", map[string]any{"guild_id": "100000000000000099"}),
		click("706", map[string]any{"member": nil}),
		click("707", map[string]any{"token": ""}),
	} {
		require.NoError(t, s.mock.Dispatch("INTERACTION_CREATE", ev))
	}

	// One that counts, sent twice: a replayed event is not a second click.
	require.NoError(t, s.mock.Dispatch("INTERACTION_CREATE", click("708", nil)))
	require.NoError(t, s.mock.Dispatch("INTERACTION_CREATE", click("708", nil)))
	require.Eventually(t, func() bool { return len(s.handler.Actions()) == 1 }, wait, 5*time.Millisecond)
	// Component clicks are answered even when they are not kōjō's, so
	// that Discord does not show them as failed; the command is not.
	require.Eventually(t, func() bool { return s.mock.APICalls(callbackRoute) == 6 }, wait, 5*time.Millisecond)
	s.settle(t)
	assert.Len(t, s.handler.Actions(), 1)
	assert.Equal(t, "approve", s.handler.Actions()[0].Value)
	assert.Equal(t, 6, s.mock.APICalls(callbackRoute))
}

func TestResolveApproval(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	ctx := t.Context()
	ap := chat.Approval{ID: "a1", Title: "Add the schedule?", Text: "**nightly** — `0 3 * * *`"}

	ref, err := a.AskApproval(ctx, chat.Thread{Channel: channel}, ap)
	require.NoError(t, err)

	// An empty outcome only removes the buttons.
	require.NoError(t, a.ResolveApproval(ctx, ref, ap, ""))
	msg, _ := mock.Message(ref.MessageID)
	assert.Equal(t, "### Add the schedule?\n**nightly** — `0 3 * * *`", msg.Content)
	assert.Empty(t, msg.Buttons)

	// An outcome of several lines, or a very long one, stays one line.
	require.NoError(t, a.ResolveApproval(ctx, ref, ap, "Could not create the schedule:\n"+strings.Repeat("cron ", 100)))
	msg, _ = mock.Message(ref.MessageID)
	lines := strings.Split(msg.Content, "\n")
	require.Len(t, lines, 3)
	assert.True(t, strings.HasPrefix(lines[2], "-# Could not create the schedule: cron cron"))
	assert.True(t, strings.HasSuffix(lines[2], "…"))
	assert.LessOrEqual(t, units(lines[2]), outcomeReserve)

	require.ErrorContains(t, a.ResolveApproval(ctx, chat.MessageRef{}, ap, "x"), "incomplete")
}

func TestRateLimitedCallIsRepeated(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	mock.RateLimit(postRoute, 2, 30*time.Millisecond, false)

	start := time.Now()
	ref, err := a.Post(t.Context(), chat.Thread{Channel: channel}, chat.Outgoing{Text: "after the limit"})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 60*time.Millisecond, "it waited retry_after, twice")
	assert.Equal(t, 3, mock.APICalls(postRoute))
	assert.Len(t, mock.Messages(), 1, "the message was posted once")
	_, ok := mock.Message(ref.MessageID)
	assert.True(t, ok)
}

func TestRateLimitThatDoesNotEndIsAnError(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	a.rest.attempts = 3
	mock.RateLimit(postRoute, 10, time.Millisecond, false)

	_, err := a.Post(t.Context(), chat.Thread{Channel: channel}, chat.Outgoing{Text: "x"})
	require.ErrorContains(t, err, "HTTP 429 You are being rate limited.")
	assert.Equal(t, 3, mock.APICalls(postRoute), "it gives up after a few tries")
	apiErr, _ := errors.AsType[*APIError](err)
	require.NotNil(t, apiErr)
	assert.Equal(t, time.Millisecond, apiErr.RetryAfter)
}

func TestExhaustedBucketIsNotCalledUntilItResets(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	ctx := t.Context()
	thread := chat.Thread{Channel: channel}

	// The first answer says the bucket is used up for 80 ms.
	mock.ExhaustBucket(postRoute, 80*time.Millisecond)
	_, err := a.Post(ctx, thread, chat.Outgoing{Text: "one"})
	require.NoError(t, err)

	start := time.Now()
	_, err = a.Post(ctx, thread, chat.Outgoing{Text: "two"})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 60*time.Millisecond, "the second call waited for the reset")
	assert.Equal(t, 0, mock.RateLimited(postRoute), "so Discord never had to answer 429")

	// The limit is kept per channel, as Discord keeps it.
	assert.Equal(t, "POST /channels/:id/messages "+channel, bucketOf(a, channel))
}

// bucketOf returns the key of the bucket the adapter holds closed for a
// channel's messages.
func bucketOf(a *Adapter, channelID string) string {
	a.rest.mu.Lock()
	defer a.rest.mu.Unlock()
	for k := range a.rest.buckets {
		if strings.HasSuffix(k, " "+channelID) && strings.HasPrefix(k, "POST /channels") {
			return k
		}
	}
	return ""
}

func TestGlobalRateLimitHoldsEveryCall(t *testing.T) {
	t.Parallel()
	mock, a := offline(t)
	mock.RateLimit(postRoute, 1, 50*time.Millisecond, true)

	_, err := a.Post(t.Context(), chat.Thread{Channel: channel}, chat.Outgoing{Text: "x"})
	require.NoError(t, err)
	a.rest.mu.Lock()
	global := a.rest.globalUntil
	a.rest.mu.Unlock()
	assert.False(t, global.IsZero(), "a global 429 closes every route, not one bucket")
	assert.Empty(t, bucketOf(a, channel))
}
