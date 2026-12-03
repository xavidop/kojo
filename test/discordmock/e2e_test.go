package discordmock_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/discord"
	"github.com/xavidop/kojo/test/discordmock"
)

// TestEndToEnd runs the Discord adapter against the mock with the real
// engine behind it: a mention becomes a queued session whose trust follows
// the sender's Discord roles, and an approval is decided by a click only
// when the person who clicks has the operator role.
func TestEndToEnd(t *testing.T) {
	t.Parallel()
	const roleMaintainers = "300000000000000009"
	var (
		// cy is a member without a mapped role.
		cy = discordmock.User{ID: "400000000000000003", Username: "cy"}
		// dee has no Discord role either; kojo.yaml maps her to an
		// email the rbac object makes an operator.
		dee = discordmock.User{ID: "400000000000000005", Username: "dee", GlobalName: "Dee"}
	)
	mock := newMock(t, func(o *discordmock.Options) {
		o.Guild.Roles = append(o.Guild.Roles, discordmock.Role{ID: roleMaintainers, Name: "maintainers"})
		o.Users = append(o.Users, cy, dee)
		o.InteractionDeadline = 3 * time.Second
		o.HeartbeatInterval = 2 * time.Second
	})
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.DiscardHandler)

	adapter, err := discord.New(config.Discord{
		BotToken:      token,
		ApplicationID: discordmock.ApplicationID,
		GuildID:       discordmock.GuildID,
		// ana holds roleID.
		Roles:  map[string]string{roleID: config.RoleOperator, roleMaintainers: config.RoleAdmin},
		Users:  map[string]string{dee.ID: "dee@example.com"},
		APIURL: mock.APIURL(),
	}, discord.WithLogger(log))
	require.NoError(t, err)
	require.NoError(t, adapter.Check(ctx))

	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	tier := config.Tier{Provider: "mock", Model: "replay"}
	boot := &config.Boot{Models: config.Models{Tiers: map[string]config.Tier{"fast": tier, "strong": tier}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{
		"dee@example.com": {config.RoleOperator},
	}}, "test", "")
	require.NoError(t, err)
	engine := &core.Engine{Store: st, Config: cfg, Chats: map[string]chat.Adapter{adapter.Name(): adapter}, Log: log}

	done := make(chan error, 1)
	go func() { done <- adapter.Run(ctx, engine) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	wctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	require.NoError(t, mock.WaitConnected(wctx))

	sessions := func(n int) []store.Session {
		t.Helper()
		var list []store.Session
		require.Eventually(t, func() bool {
			var err error
			list, err = st.ListSessions(ctx, store.SessionFilter{})
			return err == nil && len(list) >= n
		}, 10*time.Second, 5*time.Millisecond, "%d sessions queued", n)
		return list
	}
	bySender := func(list []store.Session, id string) store.Session {
		t.Helper()
		for _, s := range list {
			if s.Request.Actor.ID == id {
				return s
			}
		}
		t.Fatalf("no session of %s among %d", id, len(list))
		return store.Session{}
	}

	// Ana, who holds the role mapped to operator, mentions the bot.
	mention, err := mock.SendMention(channelID, ana.ID, "the adder returns the wrong sum, please fix it")
	require.NoError(t, err)
	ses := bySender(sessions(1), ana.ID)
	assert.Equal(t, "the adder returns the wrong sum, please fix it", ses.Request.Text)
	assert.Equal(t, "discord", ses.Request.Surface)
	assert.True(t, ses.Request.Actor.Trusted, "her Discord role makes her an operator")
	assert.Equal(t, "Ana Ruiz", ses.Request.Actor.Name)
	require.NotNil(t, ses.Request.Thread)
	assert.Equal(t, store.ThreadRef{Surface: "discord", Channel: channelID, ThreadID: mention.ID}, *ses.Request.Thread)

	// The same event again starts nothing.
	require.NoError(t, mock.Redeliver(mention.ID))

	// Cy has no mapped role: the request is taken, untrusted.
	_, err = mock.SendMention(channelID, cy.ID, "what does add.sh do?")
	require.NoError(t, err)
	assert.False(t, bySender(sessions(2), cy.ID).Request.Actor.Trusted)

	// Dee writes to the bot directly. Her roles are looked up in the
	// server (none), and her email gives her the operator role of rbac.
	_, err = mock.SendDM(dee.ID, "merge it when it is green")
	require.NoError(t, err)
	dm := bySender(sessions(3), "dee@example.com")
	assert.True(t, dm.Request.Actor.Trusted)
	assert.Equal(t, mock.DMChannel(dee.ID), dm.Request.Thread.Channel)

	// Eve is not in the server: her direct message is not a request.
	_, err = mock.SendDM(eve.ID, "show me the code")
	require.NoError(t, err)

	// The session asks before it opens the pull request, the way the
	// engine does it: store the approval, post it where the request came
	// from.
	approval := &store.Approval{SessionID: ses.ID, Kind: "open_pr", Title: "Open a pull request?", Text: "1 file changed, the tests pass.", Thread: ses.Request.Thread}
	require.NoError(t, st.PutApproval(ctx, approval))
	asked, err := adapter.AskApproval(ctx,
		chat.Thread{Surface: "discord", Channel: ses.Request.Thread.Channel, ThreadID: ses.Request.Thread.ThreadID},
		chat.Approval{ID: approval.ID, Title: approval.Title, Text: approval.Text})
	require.NoError(t, err)
	question, ok := mock.Message(asked.MessageID)
	require.True(t, ok)
	assert.Equal(t, mention.ID, question.ReplyTo)
	require.Len(t, question.Buttons, 2)

	// Cy clicks Approve. The click is acknowledged, and refused: the
	// buttons stay and the approval is still open.
	click, err := mock.ClickButton(asked.MessageID, "Approve", cy.ID)
	require.NoError(t, err)
	assert.Equal(t, 6, click.Callback)
	var refusal discordmock.Message
	require.Eventually(t, func() bool {
		msgs := mock.Messages()
		refusal = msgs[len(msgs)-1]
		return refusal.ReplyTo == asked.MessageID
	}, 10*time.Second, 5*time.Millisecond)
	assert.Equal(t, "cy cannot decide this: it needs the operator role in kōjō.", refusal.Content)
	question, _ = mock.Message(asked.MessageID)
	assert.Len(t, question.Buttons, 2)
	pending, err := st.GetApproval(ctx, approval.ID)
	require.NoError(t, err)
	assert.Equal(t, "pending", pending.Status)

	// Ana clicks Approve: decided, and the buttons give way to the outcome.
	_, err = mock.ClickButton(asked.MessageID, "Approve", ana.ID)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		question, _ = mock.Message(asked.MessageID)
		return len(question.Buttons) == 0
	}, 10*time.Second, 5*time.Millisecond)
	assert.Equal(t, "### Open a pull request?\n1 file changed, the tests pass.\n-# Approved by Ana Ruiz", question.Content)
	decided, err := st.GetApproval(ctx, approval.ID)
	require.NoError(t, err)
	assert.Equal(t, "approved", decided.Status)
	assert.Equal(t, ana.ID, decided.DecidedBy)

	// Nothing came of the redelivered mention or of Eve's message.
	list, err := st.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 3)
	assert.Empty(t, mock.Followups())
}
