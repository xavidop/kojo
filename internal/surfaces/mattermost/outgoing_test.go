package mattermost

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

func thread(channel, id string) chat.Thread {
	return chat.Thread{Surface: Surface, Channel: channel, ThreadID: id}
}

func TestPostRepliesInTheThread(t *testing.T) {
	s := newStack(t)
	root := s.fake.say(ana, chanFactory.ID, "@kojo fix it", "")

	ref, err := s.adapter.Post(ctxT(t), thread(chanFactory.ID, root.ID), chat.Outgoing{Text: "On it.\n\n- [x] cloned\n- [ ] tests"})
	require.NoError(t, err)

	posts := s.fake.botPosts()
	require.Len(t, posts, 1)
	assert.Equal(t, root.ID, posts[0].RootID, "the reply goes into the thread of the message")
	assert.Equal(t, chanFactory.ID, posts[0].ChannelID)
	assert.Equal(t, "On it.\n\n- [x] cloned\n- [ ] tests", posts[0].Message, "Markdown goes out as it is")
	assert.Equal(t, chat.MessageRef{Thread: thread(chanFactory.ID, root.ID), MessageID: posts[0].ID}, ref)
}

func TestPostWithoutAThreadStartsAtTheTop(t *testing.T) {
	s := newStack(t)

	ref, err := s.adapter.Post(ctxT(t), thread(chanFactory.ID, ""), chat.Outgoing{Text: "The nightly audit found nothing."})
	require.NoError(t, err)

	posts := s.fake.botPosts()
	require.Len(t, posts, 1)
	assert.Empty(t, posts[0].RootID)
	assert.Equal(t, posts[0].ID, ref.MessageID)
	assert.Empty(t, ref.Thread.ThreadID)
}

func TestPostSplitsALongMessage(t *testing.T) {
	s := newStack(t)
	paragraph := strings.Repeat("word ", 1000) // 5000 characters
	text := strings.TrimSpace(strings.Repeat(paragraph+"\n\n", 7))

	ref, err := s.adapter.Post(ctxT(t), thread(chanFactory.ID, ""), chat.Outgoing{Text: text})
	require.NoError(t, err)

	posts := s.fake.botPosts()
	require.Len(t, posts, 3, "seven paragraphs of 5000 characters: three fit in a post of at most 16383")
	assert.Equal(t, posts[0].ID, ref.MessageID, "the ref is the first post")
	assert.Empty(t, posts[0].RootID)
	for _, p := range posts[1:] {
		assert.Equal(t, posts[0].ID, p.RootID, "the rest continues under the first post")
	}
	var words int
	for _, p := range posts {
		assert.LessOrEqual(t, utf8.RuneCountInString(p.Message), maxPostRunes)
		words += len(strings.Fields(p.Message))
	}
	assert.Equal(t, 7*1000, words, "nothing is lost")
}

func TestPostSplitsInsideAThread(t *testing.T) {
	s := newStack(t)
	root := s.fake.say(ana, chanFactory.ID, "@kojo explain", "")

	_, err := s.adapter.Post(ctxT(t), thread(chanFactory.ID, root.ID), chat.Outgoing{Text: strings.Repeat("line of text\n", 3000)})
	require.NoError(t, err)

	posts := s.fake.botPosts()
	require.Greater(t, len(posts), 1)
	for _, p := range posts {
		assert.Equal(t, root.ID, p.RootID, "every part stays in the thread")
	}
}

func TestPostDefusesMentions(t *testing.T) {
	s := newStack(t)

	_, err := s.adapter.Post(ctxT(t), thread(chanFactory.ID, ""), chat.Outgoing{
		Text: "@channel the fix by @octocat is in. Run `npm i @scope/pkg` or mail a@b.example.",
	})
	require.NoError(t, err)

	got := s.fake.botPosts()[0].Message
	assert.Equal(t, "@\u200bchannel the fix by @\u200boctocat is in. Run `npm i @scope/pkg` or mail a@b.example.", got,
		"a mention cannot notify anyone; code and addresses stay as they are")
}

func TestPostRefusesAnEmptyMessage(t *testing.T) {
	s := newStack(t)
	_, err := s.adapter.Post(ctxT(t), thread(chanFactory.ID, ""), chat.Outgoing{Text: " \n "})
	assert.ErrorContains(t, err, "the message is empty")
	_, err = s.adapter.Post(ctxT(t), thread("", ""), chat.Outgoing{Text: "hi"})
	assert.ErrorContains(t, err, "the thread has no channel")
	assert.Empty(t, s.fake.botPosts())
}

func TestPostReportsTheServersRefusal(t *testing.T) {
	s := newStack(t)
	_, err := s.adapter.Post(ctxT(t), thread(chanFactory.ID, "nosuchrootnosuchrootnosuch"), chat.Outgoing{Text: "hi"})
	require.Error(t, err)
	assert.ErrorContains(t, err, "Invalid RootId parameter")
	assert.ErrorContains(t, err, "HTTP 400")
}

func TestPostResolvesChannelNames(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)

	t.Run("team/channel", func(t *testing.T) {
		ref, err := s.adapter.Post(ctx, thread("ops/builds", ""), chat.Outgoing{Text: "hi"})
		require.NoError(t, err)
		assert.Equal(t, chanBuilds2.ID, ref.Thread.Channel, "the ref carries the channel's ID")
	})

	t.Run("a name that exists in one team", func(t *testing.T) {
		ref, err := s.adapter.Post(ctx, thread("factory", ""), chat.Outgoing{Text: "hi"})
		require.NoError(t, err)
		assert.Equal(t, chanFactory.ID, ref.Thread.Channel)

		// The answer is cached.
		before := s.fake.called("GET /users/me/teams")
		_, err = s.adapter.Post(ctx, thread("factory", ""), chat.Outgoing{Text: "again"})
		require.NoError(t, err)
		assert.Equal(t, before, s.fake.called("GET /users/me/teams"))
	})

	t.Run("a name that exists in two teams", func(t *testing.T) {
		_, err := s.adapter.Post(ctx, thread("builds", ""), chat.Outgoing{Text: "hi"})
		require.Error(t, err)
		assert.ErrorContains(t, err, "exists in several teams (eng, ops)")
		assert.ErrorContains(t, err, "team/channel")
	})

	t.Run("a name that does not exist", func(t *testing.T) {
		_, err := s.adapter.Post(ctx, thread("nowhere", ""), chat.Outgoing{Text: "hi"})
		assert.ErrorContains(t, err, `no channel named "nowhere"`)
		_, err = s.adapter.Post(ctx, thread("eng/nowhere", ""), chat.Outgoing{Text: "hi"})
		assert.ErrorContains(t, err, "look up channel eng/nowhere")
	})

	t.Run("@username opens a direct message", func(t *testing.T) {
		ref, err := s.adapter.Post(ctx, thread("@ana", ""), chat.Outgoing{Text: "your audit is done"})
		require.NoError(t, err)
		assert.Equal(t, s.fake.direct(ana), ref.Thread.Channel)

		_, err = s.adapter.Post(ctx, thread("@nobody", ""), chat.Outgoing{Text: "hi"})
		assert.ErrorContains(t, err, "look up @nobody")
	})
}

func TestUpdateReplacesTheText(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)
	ref, err := s.adapter.Post(ctx, thread(chanFactory.ID, ""), chat.Outgoing{Text: "working on it"})
	require.NoError(t, err)

	require.NoError(t, s.adapter.Update(ctx, ref, chat.Outgoing{Text: "done: **3** files changed"}))
	assert.Equal(t, "done: **3** files changed", s.fake.stored(ref.MessageID).Message)
	assert.Len(t, s.fake.botPosts(), 1)

	// A text too long for one post keeps its start and continues in replies.
	require.NoError(t, s.adapter.Update(ctx, ref, chat.Outgoing{Text: strings.Repeat("line of text\n", 3000)}))
	posts := s.fake.botPosts()
	require.Greater(t, len(posts), 1)
	assert.True(t, strings.HasPrefix(posts[0].Message, "line of text\nline of text"))
	for _, p := range posts[1:] {
		assert.Equal(t, ref.MessageID, p.RootID)
	}
}

func TestUpdateRefusesWhatItCannotDo(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)
	assert.ErrorContains(t, s.adapter.Update(ctx, chat.MessageRef{}, chat.Outgoing{Text: "x"}), "reference is incomplete")
	ref := chat.MessageRef{Thread: thread(chanFactory.ID, ""), MessageID: "nosuchpostnosuchpostnosuch"}
	assert.ErrorContains(t, s.adapter.Update(ctx, ref, chat.Outgoing{Text: ""}), "the message is empty")
	assert.ErrorContains(t, s.adapter.Update(ctx, ref, chat.Outgoing{Text: "x"}), "HTTP 404")
}

func TestIsID(t *testing.T) {
	assert.True(t, isID("1xxq1irrapnnmjdsiyz9gyodec"))
	assert.False(t, isID("town-square"))
	assert.False(t, isID("1xxq1irrapnnmjdsiyz9gyode"), "25 characters")
	assert.False(t, isID("1XXQ1IRRAPNNMJDSIYZ9GYODEC"), "IDs are lowercase")
	assert.False(t, isID(""))
}
