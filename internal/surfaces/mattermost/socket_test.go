package mattermost

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

func TestRunDeliversMentions(t *testing.T) {
	s := newStack(t)
	s.run(t)

	root := s.fake.say(ana, chanFactory.ID, "@kojo fix the login bug in github/acme/app", "")
	got := s.waitMessages(t, 1)
	assert.Equal(t, chat.Incoming{
		Thread:    chat.Thread{Surface: "mattermost", Channel: chanFactory.ID, ThreadID: root.ID},
		MessageID: root.ID,
		UserID:    ana.ID,
		UserName:  "Ana Ruiz",
		UserEmail: "ana@example.com",
		Text:      "fix the login bug in github/acme/app",
	}, got[0], "a mention at the top of a channel starts a thread under itself")

	reply := s.fake.say(ana, chanFactory.ID, "and @KOJO add a test", root.ID)
	got = s.waitMessages(t, 2)
	assert.Equal(t, root.ID, got[1].Thread.ThreadID, "a mention in a thread stays in the thread")
	assert.Equal(t, reply.ID, got[1].MessageID)
	assert.Equal(t, "and add a test", got[1].Text)
	assert.False(t, got[1].Direct)
}

func TestRunDeliversDirectMessages(t *testing.T) {
	s := newStack(t)
	s.run(t)

	dm := s.fake.direct(ana)
	p := s.fake.say(ana, dm, "what is running?", "")
	got := s.waitMessages(t, 1)
	assert.Equal(t, chat.Incoming{
		Thread:    chat.Thread{Surface: "mattermost", Channel: dm, ThreadID: p.ID},
		MessageID: p.ID,
		UserID:    ana.ID,
		UserName:  "Ana Ruiz",
		UserEmail: "ana@example.com",
		Text:      "what is running?",
		Direct:    true,
	}, got[0], "a direct message needs no mention")
}

func TestRunIgnoresWhatIsNotForTheBot(t *testing.T) {
	s := newStack(t)
	s.run(t)

	// None of these is a request to kōjō.
	s.fake.say(ana, chanFactory.ID, "nobody is addressed here", "")
	s.fake.say(ana, chanFactory.ID, "@channel the build is red", "") // the event's mentions list names the bot
	s.fake.say(ana, chanFactory.ID, "@all and @here too", "")
	s.fake.say(ana, chanFactory.ID, "type `@kojo help` to ask it", "")
	s.fake.say(ana, chanFactory.ID, "mail kojo@kojo.example or @kojo-dev or @kojo.bot", "")
	s.fake.sayRaw(post{UserID: fakeBot.ID, ChannelID: chanFactory.ID, Message: "@kojo talking to myself"}, "O", "kojo", nil)
	s.fake.sayRaw(post{UserID: bo.ID, ChannelID: chanFactory.ID, Message: "@kojo from a bot", Props: map[string]any{"from_bot": "true"}}, "O", "bo", nil)
	s.fake.sayRaw(post{UserID: bo.ID, ChannelID: chanFactory.ID, Message: "@kojo from a webhook", Props: map[string]any{"from_webhook": "true"}}, "O", "bo", nil)
	s.fake.sayRaw(post{UserID: ana.ID, ChannelID: chanFactory.ID, Message: "@kojo was added to the channel", Type: "system_add_to_channel"}, "O", "ana", nil)
	s.fake.broadcast("typing", map[string]any{"user_id": ana.ID})
	s.fake.broadcast("post_edited", map[string]any{"post": `{"id":"x","message":"@kojo edited"}`})
	s.fake.broadcast(eventPosted, map[string]any{"post": "not json"})

	assert.Empty(t, s.settle(t))
	assert.Contains(t, s.logs.String(), "a posted event was ignored")
}

func TestRunDeliversWithoutAnEmailWhenTheServerHidesIt(t *testing.T) {
	s := newStack(t)
	s.fake.setHideEmails(true)
	s.run(t)

	s.fake.say(ana, chanFactory.ID, "@kojo hello", "")
	got := s.waitMessages(t, 1)
	assert.Empty(t, got[0].UserEmail, "no email: the engine runs the request untrusted")
	assert.Equal(t, "Ana Ruiz", got[0].UserName)
	assert.Equal(t, ana.ID, got[0].UserID)

	// The answer without an email was not cached: once the server shows
	// emails, the next message carries one.
	s.fake.setHideEmails(false)
	s.fake.say(ana, chanFactory.ID, "@kojo hello again", "")
	got = s.waitMessages(t, 2)
	assert.Equal(t, "ana@example.com", got[1].UserEmail)
}

func TestRunDeliversWhenTheUserLookupFails(t *testing.T) {
	s := newStack(t)
	s.run(t)
	s.fake.failOnce("GET /users/"+ana.ID, 500)

	s.fake.say(ana, chanFactory.ID, "@kojo hello", "")
	got := s.waitMessages(t, 1)
	assert.Empty(t, got[0].UserEmail)
	assert.Equal(t, "ana", got[0].UserName, "the sender name of the event stands in")
}

func TestRunDropsDuplicates(t *testing.T) {
	s := newStack(t)
	s.run(t)

	p := s.fake.say(ana, chanFactory.ID, "@kojo once", "")
	s.waitMessages(t, 1)
	s.fake.rebroadcast(p)
	s.fake.rebroadcast(p)

	assert.Len(t, s.settle(t), 1, "an event the server repeats is delivered once")
	assert.Contains(t, s.logs.String(), "duplicate dropped")
}

func TestRunRetriesAMessageTheHandlerRefuses(t *testing.T) {
	s := newStack(t)
	s.run(t)
	s.handler.fail(nil, errors.New("the store is down"), errors.New("still down"))

	p := s.fake.say(ana, chanFactory.ID, "@kojo hello", "")
	got := s.waitMessages(t, 1)
	assert.Equal(t, p.ID, got[0].MessageID)
	assert.Equal(t, 3, s.handler.Calls(), "two refusals, then accepted")
}

func TestRunGivesUpOnAMessageAndTakesItAgainLater(t *testing.T) {
	s := newStack(t)
	s.run(t)
	s.handler.fail(errors.New("the store is down"))

	p := s.fake.say(ana, chanFactory.ID, "@kojo hello", "")
	require.Eventually(t, func() bool { return strings.Contains(s.logs.String(), "a message was not delivered") },
		5*time.Second, 5*time.Millisecond)
	assert.Equal(t, deliveryTries, s.handler.Calls())
	assert.Empty(t, s.handler.Messages())

	// The post was not remembered as handled: when it comes again, as it
	// does in a replay after a reconnect, it is delivered.
	s.handler.fail(nil)
	s.fake.rebroadcast(p)
	got := s.waitMessages(t, 1)
	assert.Equal(t, p.ID, got[0].MessageID)
}

func TestRunResumesAfterTheConnectionDrops(t *testing.T) {
	s := newStack(t)
	s.run(t)

	first := s.fake.say(ana, chanFactory.ID, "@kojo before the cut", "")
	s.waitMessages(t, 1)

	s.fake.drop()
	s.waitLive(t, 0)
	missed := s.fake.say(ana, chanFactory.ID, "@kojo during the cut", "")

	got := s.waitMessages(t, 2)
	assert.Equal(t, first.ID, got[0].MessageID)
	assert.Equal(t, missed.ID, got[1].MessageID, "the server replays what the adapter missed")

	after := s.fake.say(ana, chanFactory.ID, "@kojo after the cut", "")
	got = s.waitMessages(t, 3)
	assert.Equal(t, after.ID, got[2].MessageID)
	assert.Len(t, s.settle(t), 3, "nothing is delivered twice")

	upgrades := s.fake.upgrades()
	require.GreaterOrEqual(t, len(upgrades), 2)
	assert.Empty(t, upgrades[0], "the first connection is a new one")
	// hello was event 0 and the first message event 1.
	assert.Regexp(t, `^connection_id=conn\d+x+&sequence_number=2$`, upgrades[1], "the second asks to resume where the first broke off")
	assert.Contains(t, s.logs.String(), "connection resumed")
}

func TestRunStartsAfreshWhenTheServerForgotTheConnection(t *testing.T) {
	s := newStack(t)
	s.run(t)
	s.fake.say(ana, chanFactory.ID, "@kojo before the restart", "")
	s.waitMessages(t, 1)

	s.fake.forget() // a server restart: connections and their queues are gone
	s.waitLive(t, 1)

	p := s.fake.say(ana, chanFactory.ID, "@kojo after the restart", "")
	got := s.waitMessages(t, 2)
	assert.Equal(t, p.ID, got[1].MessageID, "the new connection counts its events from its own hello")
	assert.Contains(t, s.logs.String(), "could not resume the connection")
}

func TestRunReconnectsWhenAnEventIsMissing(t *testing.T) {
	s := newStack(t)
	s.run(t)

	// The stream loses event 1: event 2 arrives where 1 was expected.
	s.fake.skipEvent("typing", map[string]any{"user_id": ana.ID})
	p := s.fake.say(ana, chanFactory.ID, "@kojo after the gap", "")

	got := s.waitMessages(t, 1)
	assert.Equal(t, p.ID, got[0].MessageID)
	assert.Contains(t, s.logs.String(), "event 2 arrived where event 1 was expected")
	upgrades := s.fake.upgrades()
	require.GreaterOrEqual(t, len(upgrades), 2)
	assert.Contains(t, upgrades[1], "sequence_number=1", "the adapter asks for the event it did not get")
	assert.Len(t, s.settle(t), 1)
}

func TestRunReconnectsWhenTheServerGoesSilent(t *testing.T) {
	s := newStack(t)
	s.adapter.pongWait = 400 * time.Millisecond
	s.run(t)

	// Pings keep the connection up well past the silence limit.
	for range 20 {
		time.Sleep(50 * time.Millisecond)
		s.fake.ping()
	}
	assert.Len(t, s.fake.upgrades(), 1, "a pinged connection stays")

	// Without them the adapter takes the connection for dead and reconnects.
	require.Eventually(t, func() bool { return len(s.fake.upgrades()) >= 2 }, 5*time.Second, 10*time.Millisecond)
	p := s.fake.say(ana, chanFactory.ID, "@kojo still there?", "")
	got := s.waitMessages(t, 1)
	assert.Equal(t, p.ID, got[0].MessageID)
}

func TestRunReconnectsWhenANewConnectionGetsNoHello(t *testing.T) {
	s := newStack(t)
	s.adapter.helloWait = 50 * time.Millisecond
	s.fake.setSilent(true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.adapter.Run(ctx, s.handler) }()
	require.Eventually(t, func() bool { return len(s.fake.upgrades()) >= 3 }, 5*time.Second, 10*time.Millisecond,
		"a connection that never says hello is given up and opened again")
	cancel()
	require.NoError(t, <-done)
}

func TestRunWaitsLongerAfterEveryFailure(t *testing.T) {
	s := newStack(t)
	a := s.adapter
	a.backoffMin, a.backoffMax = time.Second, time.Minute

	for failures, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second} {
		got := a.backoff(failures)
		assert.LessOrEqual(t, got, want, "after %d failures", failures)
		assert.Greater(t, got, want*3/4-time.Millisecond, "after %d failures", failures)
	}
	assert.LessOrEqual(t, a.backoff(50), time.Minute, "the pause is bounded")
	assert.Greater(t, a.backoff(50), 44*time.Second)
}

func TestRunKeepsTryingWhileTheServerIsDown(t *testing.T) {
	s := newStack(t)
	// The server answers 502 a few times, as a proxy does while Mattermost
	// restarts, then works.
	s.fake.failOnce("GET /users/me", 502, 502, 502)
	s.run(t)

	p := s.fake.say(ana, chanFactory.ID, "@kojo are you up?", "")
	got := s.waitMessages(t, 1)
	assert.Equal(t, p.ID, got[0].MessageID)
	assert.GreaterOrEqual(t, s.fake.called("GET /users/me"), 4)
}

func TestRunFailsWhenTheTokenIsRefused(t *testing.T) {
	s := newStack(t)
	s.fake.setToken("another-token")

	done := make(chan error, 1)
	go func() { done <- s.adapter.Run(context.Background(), s.handler) }()
	select {
	case err := <-done:
		require.Error(t, err, "no retry fixes a refused token")
		assert.ErrorIs(t, err, errRefused)
		assert.NotContains(t, err.Error(), fakeToken)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestRunFailsWhenTheTokenIsRevokedLater(t *testing.T) {
	s := newStack(t)
	r := s.run(t)

	s.fake.setToken("rotated")
	s.fake.drop()
	assert.ErrorIs(t, r.wait(t), errRefused)
}

func TestRunEndsWithItsContext(t *testing.T) {
	s := newStack(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.adapter.Run(ctx, s.handler) }()
	s.waitLive(t, 1)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	s.waitLive(t, 0)
}

func TestRunNeedsAHandler(t *testing.T) {
	s := newStack(t)
	assert.ErrorContains(t, s.adapter.Run(context.Background(), nil), "needs a handler")
}

func TestStripMention(t *testing.T) {
	for _, tc := range []struct {
		in        string
		text      string
		mentioned bool
	}{
		{"@kojo fix it", "fix it", true},
		{"@kojo: fix it", "fix it", true},
		{"@kojo, fix it", "fix it", true},
		{"hey @kojo fix it", "hey fix it", true},
		{"fix it @kojo", "fix it", true},
		{"fix it, @kojo.", "fix it, .", true},
		{"@Kojo FIX", "FIX", true},
		{"(@kojo) fix", "() fix", true},
		{"@kojo @kojo twice", "twice", true},
		{"@kojo", "", true},
		{"first line\n@kojo second line", "first line\nsecond line", true},
		{"no mention", "no mention", false},
		{"@kojo-dev fix it", "@kojo-dev fix it", false},
		{"@kojo_dev fix it", "@kojo_dev fix it", false},
		{"@kojo.bot fix it", "@kojo.bot fix it", false},
		{"@kojobot fix it", "@kojobot fix it", false},
		{"mail me@kojo now", "mail me@kojo now", false},
		{"see `@kojo help`", "see `@kojo help`", false},
		{"```\n@kojo in code\n```", "```\n@kojo in code\n```", false},
		{"`@kojo` is the bot, @kojo fix it", "`@kojo` is the bot, fix it", true},
		{"  spaced  ", "spaced", false},
	} {
		text, mentioned := stripMention(tc.in, "kojo")
		assert.Equal(t, tc.text, text, "text of %q", tc.in)
		assert.Equal(t, tc.mentioned, mentioned, "mention in %q", tc.in)
	}

	text, mentioned := stripMention("@kojo hi", "")
	assert.Equal(t, "@kojo hi", text)
	assert.False(t, mentioned, "without a username nothing is a mention")
}

func TestDecodePost(t *testing.T) {
	asString, err := decodePost([]byte(`"{\"id\":\"p1\",\"message\":\"hi\"}"`))
	require.NoError(t, err)
	assert.Equal(t, post{ID: "p1", Message: "hi"}, asString, "the post is JSON inside a JSON string")

	asObject, err := decodePost([]byte(`{"id":"p1","message":"hi"}`))
	require.NoError(t, err)
	assert.Equal(t, asString, asObject)

	_, err = decodePost([]byte(`"not json"`))
	assert.Error(t, err)
}
