package slack

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/test/slackmock"
)

func TestPostAndUpdate(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	ctx := context.Background()

	mention, err := s.mock.SendMention("C0BUILD", ana.ID, "status?")
	require.NoError(t, err)
	thread := s.handler.Messages()[0].Thread

	ref, err := s.adapter.Post(ctx, thread, chat.Outgoing{Text: "**Working** on it, see [run 42](https://ci.example.com/42)"})
	require.NoError(t, err)
	assert.Equal(t, thread, ref.Thread)
	assert.NotEmpty(t, ref.MessageID)

	got := s.mock.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, "C0BUILD", got[0].Channel)
	assert.Equal(t, mention.TS, got[0].ThreadTS, "the reply is in the thread of the mention")
	assert.Equal(t, "*Working* on it, see <https://ci.example.com/42|run 42>", got[0].Text)
	assert.Equal(t, got[0].Text, got[0].BlockText)
	assert.Empty(t, got[0].Buttons)

	require.NoError(t, s.adapter.Update(ctx, ref, chat.Outgoing{Text: "Done: 3 tests fixed"}))
	msg, ok := s.mock.Message(ref.Thread.Channel, ref.MessageID)
	require.True(t, ok)
	assert.Equal(t, "Done: 3 tests fixed", msg.Text)
	assert.Equal(t, 1, msg.Updates)
	assert.Len(t, s.mock.Messages(), 1)
}

func TestPostTopLevelAndErrors(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	ctx := context.Background()

	ref, err := s.adapter.Post(ctx, chat.Thread{Channel: "C0NEWS"}, chat.Outgoing{Text: "Nightly report"})
	require.NoError(t, err)
	assert.Equal(t, chat.Thread{Surface: "slack", Channel: "C0NEWS"}, ref.Thread)
	assert.Empty(t, s.mock.Messages()[0].ThreadTS)

	_, err = s.adapter.Post(ctx, chat.Thread{Channel: "C0NEWS"}, chat.Outgoing{Text: "  \n"})
	require.ErrorContains(t, err, "empty")
	_, err = s.adapter.Post(ctx, chat.Thread{}, chat.Outgoing{Text: "hi"})
	require.ErrorContains(t, err, "no channel")
	_, err = s.adapter.Post(ctx, chat.Thread{Channel: "C0NEWS", ThreadID: "1.000001"}, chat.Outgoing{Text: "hi"})
	require.ErrorContains(t, err, "thread_not_found")

	require.ErrorContains(t, s.adapter.Update(ctx, chat.MessageRef{}, chat.Outgoing{Text: "x"}), "incomplete")
	require.ErrorContains(t, s.adapter.Update(ctx, ref, chat.Outgoing{}), "empty")
	missing := chat.MessageRef{Thread: chat.Thread{Channel: "C0NEWS"}, MessageID: "1.000001"}
	require.ErrorContains(t, s.adapter.Update(ctx, missing, chat.Outgoing{Text: "x"}), "message_not_found")
}

func TestPostToUserOpensDirectMessage(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	ctx := context.Background()

	ref, err := s.adapter.Post(ctx, chat.Thread{Channel: ana.ID}, chat.Outgoing{Text: "Your schedule ran"})
	require.NoError(t, err)
	assert.Equal(t, slackmock.DMChannel(ana.ID), ref.Thread.Channel, "the ref names the DM channel, which chat.update needs")

	_, err = s.adapter.Post(ctx, chat.Thread{Channel: ana.ID}, chat.Outgoing{Text: "And again"})
	require.NoError(t, err)
	assert.Equal(t, 1, s.mock.APICalls("conversations.open"), "the DM channel is cached")

	require.NoError(t, s.adapter.Update(ctx, ref, chat.Outgoing{Text: "Your schedule ran: ok"}))

	_, err = s.adapter.Post(ctx, chat.Thread{Channel: "U404"}, chat.Outgoing{Text: "anyone?"})
	require.ErrorContains(t, err, "user_not_found")
}

func TestLongMessagesAreSplit(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	ctx := context.Background()

	// 300 paragraphs of 200 characters: 60,000 characters, more than the
	// 13 sections of 3,000 one message holds. The mock rejects any section
	// over 3,000 characters and any text over 40,000.
	paragraph := strings.TrimSpace(strings.Repeat("lorem ipsum ", 17)) // 203 characters
	paragraphs := make([]string, 300)
	for i := range paragraphs {
		paragraphs[i] = paragraph
	}
	text := strings.Join(paragraphs, "\n\n")

	ref, err := s.adapter.Post(ctx, chat.Thread{Channel: "C0LONG"}, chat.Outgoing{Text: text})
	require.NoError(t, err)

	got := s.mock.Messages()
	require.Greater(t, len(got), 1)
	assert.Equal(t, ref.MessageID, got[0].TS, "the ref is the first message")
	assert.Empty(t, got[0].ThreadTS)

	count := 0
	for i, msg := range got {
		if i > 0 {
			assert.Equal(t, ref.MessageID, msg.ThreadTS, "the rest continues in a thread under the first")
		}
		var blocks []struct {
			Type string `json:"type"`
			Text struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"text"`
		}
		require.NoError(t, json.Unmarshal(msg.Blocks, &blocks))
		assert.LessOrEqual(t, len(blocks), maxSections)
		for _, b := range blocks {
			assert.Equal(t, "section", b.Type)
			assert.Equal(t, "mrkdwn", b.Text.Type)
			assert.LessOrEqual(t, units(b.Text.Text), maxSectionText)
			count += strings.Count(b.Text.Text, paragraph)
		}
		assert.LessOrEqual(t, units(msg.Text), maxFallback)
	}
	assert.Equal(t, 300, count, "every paragraph arrives exactly once")

	// An update that outgrows its message keeps the start and replies with
	// the rest.
	before := len(got)
	require.NoError(t, s.adapter.Update(ctx, ref, chat.Outgoing{Text: text}))
	after := s.mock.Messages()
	assert.Equal(t, 1, after[0].Updates)
	assert.Equal(t, before+len(got)-1, len(after))
}

func TestApprovalRoundTrip(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	ctx := context.Background()

	_, err := s.mock.SendMention("C0BUILD", ana.ID, "fix the flaky test")
	require.NoError(t, err)
	thread := s.handler.Messages()[0].Thread

	approval := chat.Approval{
		ID:    "01JAPPROVAL",
		Title: "Open PR?",
		Text:  "The fix touches **2 files** in `internal/queue`.",
	}
	ref, err := s.adapter.AskApproval(ctx, thread, approval)
	require.NoError(t, err)
	assert.Equal(t, thread, ref.Thread)

	msg, ok := s.mock.Message(ref.Thread.Channel, ref.MessageID)
	require.True(t, ok)
	assert.Equal(t, thread.ThreadID, msg.ThreadTS)
	assert.Equal(t, "Open PR?\nThe fix touches *2 files* in `internal/queue`.", msg.BlockText)
	assert.Equal(t, "*Open PR?*\nThe fix touches *2 files* in `internal/queue`.", msg.Text)
	assert.Equal(t, []slackmock.Button{
		{BlockID: "kojo:approval:01JAPPROVAL", ActionID: "kojo:option:approve", Value: "approve", Label: "Approve", Style: "primary"},
		{BlockID: "kojo:approval:01JAPPROVAL", ActionID: "kojo:option:deny", Value: "deny", Label: "Deny", Style: "danger"},
	}, msg.Buttons)

	// Ana clicks Approve: the click comes back with the approval ID.
	require.NoError(t, s.mock.ClickButton(ref, "approve", ana.ID))
	actions := s.handler.Actions()
	require.Len(t, actions, 1)
	assert.Equal(t, chat.Action{
		ApprovalID: "01JAPPROVAL",
		Value:      "approve",
		UserID:     ana.ID,
		UserName:   "Ana Ruiz",
		UserEmail:  "ana@example.com",
		Message:    ref,
	}, actions[0])

	// The outcome replaces the buttons.
	require.NoError(t, s.adapter.ResolveApproval(ctx, actions[0].Message, approval, "Approved by @"+actions[0].UserName))
	msg, _ = s.mock.Message(ref.Thread.Channel, ref.MessageID)
	assert.Empty(t, msg.Buttons)
	assert.Equal(t, "Open PR?\nThe fix touches *2 files* in `internal/queue`.\nApproved by @Ana Ruiz", msg.BlockText)
	assert.Equal(t, 1, msg.Updates)
	assert.Contains(t, string(msg.Blocks), `"type":"context"`)

	// There is nothing left to click.
	require.ErrorContains(t, s.mock.ClickButton(ref, "approve", ana.ID), "not found")
	assert.Len(t, s.handler.Actions(), 1)
}

func TestApprovalWithCustomOptions(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	ctx := context.Background()

	approval := chat.Approval{
		ID:   "merge/42",
		Text: "Merge **#42**? Risk: medium.",
		Options: []chat.Option{
			{Value: "merge", Label: "Merge", Style: "primary"},
			{Value: "wait", Label: "Wait for review"},
			{Value: "close", Style: "danger"},
		},
	}
	// A top-level approval, outside any thread.
	ref, err := s.adapter.AskApproval(ctx, chat.Thread{Channel: "C0MERGE"}, approval)
	require.NoError(t, err)

	msg, _ := s.mock.Message("C0MERGE", ref.MessageID)
	assert.Equal(t, "Merge *#42*? Risk: medium.", msg.BlockText, "no title, no header")
	assert.Equal(t, []slackmock.Button{
		{BlockID: "kojo:approval:merge/42", ActionID: "kojo:option:merge", Value: "merge", Label: "Merge", Style: "primary"},
		{BlockID: "kojo:approval:merge/42", ActionID: "kojo:option:wait", Value: "wait", Label: "Wait for review"},
		{BlockID: "kojo:approval:merge/42", ActionID: "kojo:option:close", Value: "close", Label: "close", Style: "danger"},
	}, msg.Buttons)

	require.NoError(t, s.mock.ClickButton(ref, "wait", ana.ID))
	actions := s.handler.Actions()
	require.Len(t, actions, 1)
	assert.Equal(t, "merge/42", actions[0].ApprovalID)
	assert.Equal(t, "wait", actions[0].Value)
	assert.Equal(t, ref.MessageID, actions[0].Message.MessageID)
	assert.Equal(t, ref.MessageID, actions[0].Message.Thread.ThreadID, "a follow-up threads under the approval")

	// An empty outcome only removes the buttons.
	require.NoError(t, s.adapter.ResolveApproval(ctx, ref, approval, ""))
	msg, _ = s.mock.Message("C0MERGE", ref.MessageID)
	assert.Empty(t, msg.Buttons)
	assert.Equal(t, "Merge *#42*? Risk: medium.", msg.BlockText)
}

func TestApprovalValidation(t *testing.T) {
	t.Parallel()
	s := newHTTPStack(t)
	ctx := context.Background()
	thread := chat.Thread{Channel: "C1"}

	tests := []struct {
		name     string
		approval chat.Approval
		want     string
	}{
		{name: "no ID", approval: chat.Approval{Title: "Merge?"}, want: "no ID"},
		{name: "ID too long", approval: chat.Approval{ID: strings.Repeat("x", 250), Title: "Merge?"}, want: "longer than"},
		{name: "option without a value", approval: chat.Approval{ID: "a", Options: []chat.Option{{Label: "Go"}}}, want: "no value"},
		{name: "option listed twice", approval: chat.Approval{ID: "a", Options: []chat.Option{{Value: "go"}, {Value: "go"}}}, want: "listed twice"},
		{name: "option value too long", approval: chat.Approval{ID: "a", Options: []chat.Option{{Value: strings.Repeat("v", 300)}}}, want: "too long"},
		{name: "too many options", approval: chat.Approval{ID: "a", Options: make([]chat.Option, 26)}, want: "26 options"},
	}
	for _, tt := range tests {
		_, err := s.adapter.AskApproval(ctx, thread, tt.approval)
		require.ErrorContains(t, err, tt.want, tt.name)
	}
	assert.Empty(t, s.mock.Messages())

	// Long titles and labels are cut to what Slack takes; nothing to say
	// still makes a message.
	ref, err := s.adapter.AskApproval(ctx, thread, chat.Approval{
		ID:      "long",
		Title:   strings.Repeat("T", 400),
		Options: []chat.Option{{Value: "ok", Label: strings.Repeat("L", 200)}},
	})
	require.NoError(t, err)
	msg, _ := s.mock.Message("C1", ref.MessageID)
	assert.Equal(t, maxHeaderText, units(msg.BlockText))
	assert.Equal(t, maxButtonText, units(msg.Buttons[0].Label))

	ref, err = s.adapter.AskApproval(ctx, thread, chat.Approval{ID: "bare"})
	require.NoError(t, err)
	msg, _ = s.mock.Message("C1", ref.MessageID)
	assert.Equal(t, approvalDefault, msg.BlockText)

	require.ErrorContains(t, s.adapter.ResolveApproval(ctx, chat.MessageRef{}, chat.Approval{ID: "a"}, "ok"), "incomplete")
}
