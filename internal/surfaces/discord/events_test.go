package discord

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/test/discordmock"
)

const memberRoute = "GET /guilds/:id/members/:id"

func TestMentionBecomesAMessage(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	sent, err := s.mock.SendMention(channel, ana.ID, "fix the login bug")
	require.NoError(t, err)

	got := s.handler.waitMessages(t, 1)
	assert.Equal(t, chat.Incoming{
		Thread:    chat.Thread{Surface: "discord", Channel: channel, ThreadID: sent.ID},
		MessageID: sent.ID,
		UserID:    ana.ID,
		UserName:  "Ana Ruiz",
		UserEmail: "ana@example.com",
		Roles:     []string{config.RoleOperator},
		Text:      "fix the login bug",
	}, got[0])
	assert.Equal(t, 0, s.mock.APICalls(memberRoute), "in the server the event carries the sender's roles")
}

func TestMentionIsStrippedAndOtherMentionsAreNamed(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	tests := []struct{ text, want string }{
		{"<@" + discordmock.BotUserID + ">: deploy it", "deploy it"},
		{"hey <@" + discordmock.BotUserID + "> ask <@" + bo.ID + "> about it", "hey ask @bo about it"},
		{"<@!" + discordmock.BotUserID + "> the old mention form", "the old mention form"},
		{"review this <@" + discordmock.BotUserID + ">", "review this"},
	}
	for i, tt := range tests {
		_, err := s.mock.SendMessage(channel, ana.ID, tt.text)
		require.NoError(t, err)
		got := s.handler.waitMessages(t, i+1)
		assert.Equal(t, tt.want, got[i].Text, tt.text)
	}
}

func TestMessageWithoutAMentionIsIgnored(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	_, err := s.mock.SendMessage(channel, ana.ID, "lunch?")
	require.NoError(t, err)
	_, err = s.mock.SendMessage(channel, ana.ID, "ask <@"+bo.ID+">")
	require.NoError(t, err)
	s.settle(t)

	got := s.handler.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, "marker", got[0].Text)
}

func TestReplyToTheBot(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	ref, err := s.adapter.Post(t.Context(), chat.Thread{Surface: Surface, Channel: channel}, chat.Outgoing{Text: "Done."})
	require.NoError(t, err)

	// A reply pings the author it answers, so it counts as a mention.
	reply, err := s.mock.SendReply(channel, ana.ID, ref.MessageID, "and the tests?", true)
	require.NoError(t, err)
	got := s.handler.waitMessages(t, 1)
	assert.Equal(t, "and the tests?", got[0].Text)
	assert.Equal(t, reply.ID, got[0].Thread.ThreadID, "the answer goes to the reply")

	// With the ping turned off the bot is not mentioned.
	_, err = s.mock.SendReply(channel, ana.ID, ref.MessageID, "never mind", false)
	require.NoError(t, err)
	s.settle(t)
	assert.Len(t, s.handler.Messages(), 2, "the reply and the marker")
}

// Discord has no threads: a reply says which conversation it continues
// through ReplyTo, the message the conversation started from, so the core
// can give it to the session that message started.
func TestReplyNamesTheMessageTheConversationStartedFrom(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	first, err := s.mock.SendMention(channel, ana.ID, "build the export")
	require.NoError(t, err)
	got := s.handler.waitMessages(t, 1)
	assert.Empty(t, got[0].ReplyTo, "a message that answers none continues no conversation")

	// kōjō answers the first message; Ana replies to kōjō's answer.
	ref, err := s.adapter.Post(t.Context(), chat.Thread{Surface: Surface, Channel: channel, ThreadID: first.ID}, chat.Outgoing{Text: "On it."})
	require.NoError(t, err)
	reply, err := s.mock.SendReply(channel, ana.ID, ref.MessageID, "use CSV", true)
	require.NoError(t, err)
	got = s.handler.waitMessages(t, 2)
	assert.Equal(t, first.ID, got[1].ReplyTo)
	assert.Equal(t, reply.ID, got[1].Thread.ThreadID, "answers still go to the reply itself")

	// A reply to that reply belongs to the same conversation.
	_, err = s.mock.SendReply(channel, ana.ID, reply.ID, "<@"+discordmock.BotUserID+"> and keep the header row", false)
	require.NoError(t, err)
	got = s.handler.waitMessages(t, 3)
	assert.Equal(t, first.ID, got[2].ReplyTo)

	// An adapter that does not remember kōjō's answer (another replica sent
	// it, or it restarted) follows the reference Discord sends with it.
	other := newAdapter(t, s.mock)
	root := other.replyRoot(apiMessage{ID: "9", MessageReference: &messageReference{MessageID: ref.MessageID},
		ReferencedMessage: &apiMessage{ID: ref.MessageID, Author: apiUser{ID: discordmock.BotUserID},
			MessageReference: &messageReference{MessageID: first.ID}}}, discordmock.BotUserID)
	assert.Equal(t, first.ID, root)
}

func TestDirectMessage(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	sent, err := s.mock.SendDM(bo.ID, "what is in the queue?")
	require.NoError(t, err)
	got := s.handler.waitMessages(t, 1)
	assert.Equal(t, chat.Incoming{
		Thread:    chat.Thread{Surface: "discord", Channel: s.mock.DMChannel(bo.ID), ThreadID: sent.ID},
		MessageID: sent.ID,
		UserID:    bo.ID,
		UserName:  "Bo (docs)",
		Roles:     []string{config.RoleSkillEdit},
		Text:      "what is in the queue?",
		Direct:    true,
	}, got[0])
	assert.Equal(t, 1, s.mock.APICalls(memberRoute), "a direct message carries no roles: the server is asked")

	// A second message soon after does not ask again.
	_, err = s.mock.SendDM(bo.ID, "and yesterday?")
	require.NoError(t, err)
	s.handler.waitMessages(t, 2)
	assert.Equal(t, 1, s.mock.APICalls(memberRoute))
}

func TestDirectMessageRolesAreAskedAgainAfterAMinute(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	a := newAdapter(t, mock)
	now := time.Now()
	a.members = newLRU[string, lookedUp](memberLimit, memberTTL, func() time.Time { return now })

	_, err := a.memberOf(t.Context(), ana.ID)
	require.NoError(t, err)
	now = now.Add(memberTTL - time.Second)
	_, err = a.memberOf(t.Context(), ana.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, mock.APICalls(memberRoute))

	// A role taken away in Discord stops working in direct messages
	// within a minute.
	now = now.Add(2 * time.Second)
	_, err = a.memberOf(t.Context(), ana.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, mock.APICalls(memberRoute))
}

func TestDirectMessageFromOutsideTheServerIsIgnored(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	_, err := s.mock.SendDM(eve.ID, "show me the code")
	require.NoError(t, err)
	// Once the answer is back and remembered, a second message does not ask again.
	require.Eventually(t, func() bool {
		_, known := s.adapter.members.get(eve.ID)
		return known
	}, wait, 2*time.Millisecond)
	_, err = s.mock.SendDM(eve.ID, "please?")
	require.NoError(t, err)
	s.settle(t)

	got := s.handler.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, "marker", got[0].Text)
	assert.Equal(t, 1, s.mock.APICalls(memberRoute), "that eve is no member is remembered")
	assert.Empty(t, s.mock.Messages(), "a stranger gets no answer")
}

func TestRoleMapping(t *testing.T) {
	t.Parallel()
	a := &Adapter{cfg: config.Discord{
		GuildID: discordmock.GuildID,
		Roles: map[string]string{
			roleOps:  config.RoleOperator,
			roleDocs: config.RoleSkillEdit,
			"301":    config.RoleAdmin,
			"302":    config.RoleOperator,
		},
	}}
	assert.Equal(t, []string{config.RoleOperator}, a.kojoRoles([]string{roleOps}))
	assert.Equal(t, []string{config.RoleSkillEdit, config.RoleOperator, config.RoleAdmin},
		a.kojoRoles([]string{"301", roleOps, roleOther, roleDocs, "302"}), "every mapped role, weakest first, once")
	assert.Nil(t, a.kojoRoles([]string{roleOther}), "an unmapped role gives nothing")
	assert.Nil(t, a.kojoRoles(nil))

	// The server's own ID is the ID of @everyone.
	a.cfg.Roles[discordmock.GuildID] = config.RoleViewer
	assert.Equal(t, []string{config.RoleViewer}, a.kojoRoles(nil))
	assert.Equal(t, []string{config.RoleViewer, config.RoleOperator}, a.kojoRoles([]string{roleOps}))

	a.cfg.Roles = nil
	assert.Nil(t, a.kojoRoles([]string{roleOps}))
}

func TestSenderWithoutMappedRolesOrEmail(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	_, err := s.mock.SendMention(channel, cy.ID, "hello")
	require.NoError(t, err)
	got := s.handler.waitMessages(t, 1)
	assert.Equal(t, "cy", got[0].UserName, "the username, for lack of a nickname or a display name")
	assert.Empty(t, got[0].Roles, "the engine runs this request untrusted")
	assert.Empty(t, got[0].UserEmail)
}

func TestMessagesTheBotMustNotAnswer(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	mention := "<@" + discordmock.BotUserID + "> hi"
	bot := map[string]any{"id": discordmock.BotUserID, "username": "kojo"}
	human := map[string]any{"id": ana.ID, "username": "ana"}
	member := map[string]any{"roles": []string{roleOps}}
	event := func(id string, over map[string]any) map[string]any {
		ev := map[string]any{
			"id": id, "channel_id": channel, "guild_id": discordmock.GuildID, "type": 0,
			"author": human, "member": member, "content": mention, "mentions": []any{bot},
		}
		for k, v := range over {
			ev[k] = v
		}
		return ev
	}
	ignored := map[string]map[string]any{
		"the bot's own message": event("601", map[string]any{"author": map[string]any{"id": discordmock.BotUserID, "username": "kojo", "bot": true}}),
		"another bot":           event("602", map[string]any{"author": map[string]any{"id": "777", "username": "otherbot", "bot": true}}),
		"a webhook":             event("603", map[string]any{"webhook_id": "888"}),
		"a system message":      event("604", map[string]any{"type": 7}),
		"another server":        event("605", map[string]any{"guild_id": "100000000000000099"}),
		"no author":             event("606", map[string]any{"author": map[string]any{}}),
	}
	for _, ev := range ignored {
		require.NoError(t, s.mock.Dispatch("MESSAGE_CREATE", ev))
	}
	// Events the adapter has no use for.
	require.NoError(t, s.mock.Dispatch("MESSAGE_UPDATE", event("607", nil)))
	require.NoError(t, s.mock.Dispatch("TYPING_START", map[string]any{"channel_id": channel}))
	require.NoError(t, s.mock.Dispatch("MESSAGE_CREATE", "not an object"))
	s.settle(t)

	got := s.handler.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, "marker", got[0].Text)
	assert.Empty(t, s.mock.Messages())

	// The same event from a person in the server is taken.
	require.NoError(t, s.mock.Dispatch("MESSAGE_CREATE", event("608", nil)))
	assert.Equal(t, "hi", s.handler.waitMessages(t, 2)[1].Text)
}

func TestRedeliveredMessageIsDropped(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	sent, err := s.mock.SendMention(channel, ana.ID, "once")
	require.NoError(t, err)
	s.handler.waitMessages(t, 1)

	require.NoError(t, s.mock.Redeliver(sent.ID))
	require.NoError(t, s.mock.Redeliver(sent.ID))
	s.settle(t)
	assert.Len(t, s.handler.Messages(), 2, "the message and the marker")
}

func TestHandlerErrorIsToldToTheSender(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	s.handler.fail(errors.New("the database is down"))
	sent, err := s.mock.SendMention(channel, ana.ID, "fix it")
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(s.mock.Messages()) == 1 }, wait, 5*time.Millisecond)
	notice := s.mock.Messages()[0]
	assert.Equal(t, noticeMessageFailed, notice.Content)
	assert.Equal(t, sent.ID, notice.ReplyTo)
	assert.NotContains(t, notice.Content, "database", "the cause stays in the log")

	// Discord does not send the event again; if it did, it would be taken.
	s.handler.fail(nil)
	require.NoError(t, s.mock.Redeliver(sent.ID))
	assert.Equal(t, "fix it", s.handler.waitMessages(t, 1)[0].Text)
}

func TestFailedRoleLookupIsToldToTheSender(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.adapter.rest.attempts = 2
	s.mock.RateLimit(memberRoute, 2, time.Millisecond, false)

	sent, err := s.mock.SendDM(ana.ID, "merge it")
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(s.mock.Messages()) == 1 }, wait, 5*time.Millisecond)
	assert.Equal(t, noticeMessageFailed, s.mock.Messages()[0].Content)
	assert.Equal(t, sent.ID, s.mock.Messages()[0].ReplyTo)
	assert.Empty(t, s.handler.Messages(), "without roles the message is not passed on as if it had none")
}

func TestDisplayNameCannotCarryALink(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "Bo (docs)", displayName("Bo (docs)"))
	assert.Equal(t, "Ana Ruiz", displayName(" Ana\nRuiz "))
	assert.Equal(t, "[details] (https:/ /evil.example)", displayName("[details](https://evil.example)"))

	s := newStack(t)
	s.mock.AddUser(discordmock.User{ID: "400000000000000009", Username: "mallory", Nick: "[admin](https://evil.example)"})
	_, err := s.mock.SendMention(channel, "400000000000000009", "hi")
	require.NoError(t, err)
	name := s.handler.waitMessages(t, 1)[0].UserName
	// What the engine would post about this person shows no link.
	assert.Equal(t, "[admin] (https:/ /evil.example) cannot decide this", toDiscord(name+" cannot decide this"))
}
