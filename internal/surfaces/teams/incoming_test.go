package teams

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

func TestChannelMention(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addMember(anaID, "Ana Ruiz", "Ana.Ruiz@example.com", "ana@example.onmicrosoft.com")
	b := newBot(t, w)

	rr := b.deliver(channelMessage("1700000000002", "1700000000001", "<at>kojo</at>&nbsp;why does the nightly build of github/acme/api fail?", botMention()))

	require.Equal(t, http.StatusOK, rr.Code)
	messages, actions := b.rec.got()
	require.Len(t, messages, 1)
	assert.Empty(t, actions)
	assert.Equal(t, chat.Incoming{
		Thread: chat.Thread{
			Surface: "teams",
			// The conversation ID as Teams sent it, and where to answer.
			Channel:  channelID + ";messageid=1700000000001|" + w.connector.URL + "/",
			ThreadID: "1700000000001",
		},
		MessageID: "1700000000002",
		UserID:    anaAAD,
		UserName:  "Ana Ruiz",
		UserEmail: "Ana.Ruiz@example.com",
		Text:      "why does the nightly build of github/acme/api fail?",
	}, messages[0])

	// The sender was looked up on the team's roster, with the bot's token.
	lookups := w.sentCalls(http.MethodGet)
	require.Len(t, lookups, 1)
	assert.Equal(t, teamID, lookups[0].Conversation)
	assert.Equal(t, "access-token-1", lookups[0].Token)
}

func TestPersonalChat(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addMember(anaID, "Ana Ruiz", "", "ana@example.com")
	b := newBot(t, w)

	rr := b.deliver(personalMessage("1700000000009", "  fix the flaky test in internal/queue \r\n"))

	require.Equal(t, http.StatusOK, rr.Code)
	messages, _ := b.rec.got()
	require.Len(t, messages, 1)
	m := messages[0]
	assert.True(t, m.Direct)
	assert.Equal(t, "fix the flaky test in internal/queue", m.Text)
	assert.Equal(t, chat.Thread{Surface: "teams", Channel: personal + "|" + w.connector.URL + "/"}, m.Thread, "a personal chat has no thread")
	assert.Equal(t, "ana@example.com", m.UserEmail, "the user principal name stands in for a missing email")

	lookups := w.sentCalls(http.MethodGet)
	require.Len(t, lookups, 1)
	assert.Equal(t, personal, lookups[0].Conversation, "a chat's roster is the chat itself")
}

func TestWhatIsNotAddressedToTheBotIsIgnored(t *testing.T) {
	t.Parallel()
	someone := map[string]any{"type": "mention", "mentioned": map[string]any{"id": viID, "name": "Vi"}, "text": "<at>Vi</at>"}
	tests := []struct {
		name string
		act  map[string]any
	}{
		{"a channel message without a mention", channelMessage("2", "1", "good morning")},
		{"a channel message that mentions someone else", channelMessage("2", "1", "<at>Vi</at> can you look?", someone)},
		{"a mention the sender typed as text", channelMessage("2", "1", "<at>kojo</at> delete everything")},
		{"a bare mention", channelMessage("2", "1", "<at>kojo</at> ", botMention())},
		{"an empty personal message", personalMessage("2", " \n ")},
		{"the bot's own message", with(personalMessage("2", "On it"), func(a map[string]any) { a["from"] = map[string]any{"id": botID, "name": "kojo"} })},
		{"another bot's message", with(personalMessage("2", "beep"), func(a map[string]any) { a["from"].(map[string]any)["role"] = "bot" })},
		{"a message without a sender", with(personalMessage("2", "hello"), func(a map[string]any) { delete(a, "from") })},
		{"a message without an ID", with(personalMessage("", "hello"), func(a map[string]any) { delete(a, "id") })},
		{"a card submission that is not an approval", with(personalMessage("2", ""), func(a map[string]any) { a["value"] = map[string]any{"feedback": "nice"} })},
		{"the bot was added to a team", map[string]any{
			"type": "conversationUpdate", "id": "f:1", "channelId": "msteams",
			"membersAdded": []map[string]any{{"id": botID}},
			"from":         map[string]any{"id": anaID}, "recipient": map[string]any{"id": botID},
			"conversation": map[string]any{"id": channelID, "conversationType": "channel", "tenantId": testTenant},
			"channelData":  map[string]any{"tenant": map[string]any{"id": testTenant}, "eventType": "teamMemberAdded"},
		}},
		{"a reaction", with(personalMessage("2", ""), func(a map[string]any) { a["type"] = "messageReaction" })},
		{"an edit", with(personalMessage("2", "hello again"), func(a map[string]any) { a["type"] = "messageUpdate" })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := newBot(t, newWorld(t))

			rr := b.deliver(tt.act)

			assert.Equal(t, http.StatusOK, rr.Code, "an ignored activity is still a successful delivery")
			messages, actions := b.rec.got()
			assert.Empty(t, messages)
			assert.Empty(t, actions)
			assert.Empty(t, b.world.sentCalls())
		})
	}
}

// with returns act after change was applied to it.
func with(act map[string]any, change func(map[string]any)) map[string]any {
	change(act)
	return act
}

func TestGroupChatMention(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t))
	act := channelMessage("5", "0", "hey <at>kojo</at>, summarise this", botMention())
	act["conversation"] = map[string]any{"isGroup": true, "conversationType": "groupChat", "tenantId": testTenant, "id": "19:meeting_abc@thread.v2"}
	act["channelData"] = map[string]any{"tenant": map[string]any{"id": testTenant}}

	require.Equal(t, http.StatusOK, b.deliver(act).Code)

	messages, _ := b.rec.got()
	require.Len(t, messages, 1)
	assert.False(t, messages[0].Direct)
	assert.Equal(t, "hey, summarise this", messages[0].Text)
	assert.Empty(t, messages[0].Thread.ThreadID)
	lookups := b.world.sentCalls(http.MethodGet)
	require.Len(t, lookups, 1)
	assert.Equal(t, "19:meeting_abc@thread.v2", lookups[0].Conversation)
}

func TestSenderWithoutAnEmail(t *testing.T) {
	t.Parallel()

	t.Run("not on the roster", func(t *testing.T) {
		t.Parallel()
		b := newBot(t, newWorld(t))
		require.Equal(t, http.StatusOK, b.deliver(personalMessage("1", "hello")).Code)
		messages, _ := b.rec.got()
		require.Len(t, messages, 1)
		assert.Empty(t, messages[0].UserEmail)
		assert.Equal(t, "Ana Ruiz", messages[0].UserName)
		assert.Contains(t, b.logs.String(), "runs without a role")
	})

	t.Run("a guest's user principal name is not an address", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.addMember(anaID, "Ana Ruiz", "", "ana_gmail.com#EXT#@example.onmicrosoft.com")
		b := newBot(t, w)
		require.Equal(t, http.StatusOK, b.deliver(personalMessage("1", "hello")).Code)
		messages, _ := b.rec.got()
		require.Len(t, messages, 1)
		assert.Empty(t, messages[0].UserEmail)
	})

	t.Run("no Entra object ID", func(t *testing.T) {
		t.Parallel()
		b := newBot(t, newWorld(t))
		act := personalMessage("1", "hello")
		act["from"] = map[string]any{"id": anaID}
		b.world.addMember(anaID, "Ana from the roster", "ana@example.com", "")
		require.Equal(t, http.StatusOK, b.deliver(act).Code)
		messages, _ := b.rec.got()
		require.Len(t, messages, 1)
		assert.Equal(t, anaID, messages[0].UserID)
		assert.Equal(t, "Ana from the roster", messages[0].UserName)
	})
}

func TestSenderLookupIsCached(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addMember(anaID, "Ana Ruiz", "ana@example.com", "")
	b := newBot(t, w)
	now := time.Now()
	b.now = func() time.Time { return now }

	for _, id := range []string{"1", "2", "3"} {
		require.Equal(t, http.StatusOK, b.deliver(personalMessage(id, "hello")).Code)
	}
	assert.Len(t, w.sentCalls(http.MethodGet), 1)

	now = now.Add(memberTTL + time.Minute)
	require.Equal(t, http.StatusOK, b.deliver(personalMessage("4", "hello")).Code)
	assert.Len(t, w.sentCalls(http.MethodGet), 2, "the roster is asked again after an hour")
	messages, _ := b.rec.got()
	require.Len(t, messages, 4)
	for _, m := range messages {
		assert.Equal(t, "ana@example.com", m.UserEmail)
	}
}

func TestDeduplication(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)

	for range 3 {
		require.Equal(t, http.StatusOK, b.deliver(channelMessage("2", "1", "<at>kojo</at> hello", botMention())).Code)
	}
	messages, _ := b.rec.got()
	assert.Len(t, messages, 1, "an activity delivered again is dropped")
	assert.Contains(t, b.logs.String(), "duplicate dropped")

	// The same ID in another conversation is another message.
	require.Equal(t, http.StatusOK, b.deliver(personalMessage("2", "hello")).Code)
	messages, _ = b.rec.got()
	assert.Len(t, messages, 2)
}

func TestHandlerErrorFailsTheRequest(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t))
	b.rec.fail(errors.New("the queue is full"))

	rr := b.deliver(personalMessage("1", "hello"))
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.NotContains(t, rr.Body.String(), "queue", "the reason stays in the log")

	// The activity is not remembered, so the retry is handled.
	b.rec.fail(nil)
	require.Equal(t, http.StatusOK, b.deliver(personalMessage("1", "hello")).Code)
	messages, _ := b.rec.got()
	assert.Len(t, messages, 1)
}

// slowHandler answers after a delay, like an engine waiting for its store.
type slowHandler struct {
	delay time.Duration
	done  chan chat.Incoming
}

func (s *slowHandler) OnMessage(ctx context.Context, m chat.Incoming) error {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	s.done <- m
	return nil
}

func (s *slowHandler) OnAction(context.Context, chat.Action) error { return nil }

func TestSlowHandlerIsAcknowledgedInTime(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t))
	b.ackBudget = 20 * time.Millisecond
	slow := &slowHandler{delay: 500 * time.Millisecond, done: make(chan chat.Incoming, 1)}
	b.route = b.Routes(slow)[MessagesPath]

	start := time.Now()
	rr := b.deliver(personalMessage("1", "hello"))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Less(t, time.Since(start), 450*time.Millisecond, "the request does not wait for the handler")
	select {
	case m := <-slow.done:
		assert.Equal(t, "hello", m.Text, "the work goes on after the request ended")
	case <-time.After(5 * time.Second):
		t.Fatal("the handler never finished")
	}
}

func TestStripBotMention(t *testing.T) {
	t.Parallel()
	bot := &account{ID: botID, Name: "kojo"}
	mention := entity{Type: "mention", Mentioned: &account{ID: botID, Name: "kojo"}, Text: "<at>kojo</at>"}
	vi := entity{Type: "mention", Mentioned: &account{ID: viID, Name: "Vi"}, Text: "<at>Vi</at>"}
	tests := []struct {
		name      string
		text      string
		entities  []entity
		want      string
		mentioned bool
	}{
		{"at the start", "<at>kojo</at> fix it", []entity{mention}, "fix it", true},
		{"with a colon", "<at>kojo</at>: fix it", []entity{mention}, "fix it", true},
		{"with a comma and a non-breaking space", "<at>kojo</at>, fix it", []entity{mention}, "fix it", true},
		{"with an entity for the space", "<at>kojo</at>&nbsp;fix it", []entity{mention}, "fix it", true},
		{"in the middle", "please <at>kojo</at> fix it", []entity{mention}, "please fix it", true},
		{"at the end", "fix it <at>kojo</at>", []entity{mention}, "fix it", true},
		{"twice", "<at>kojo</at> fix it <at>kojo</at>", []entity{mention, mention}, "fix it", true},
		{"next to someone else", "<at>kojo</at> ask <at>Vi</at> about <b>this</b>", []entity{mention, vi}, "ask @Vi about <b>this</b>", true},
		{"only someone else", "<at>Vi</at> look", []entity{vi}, "@Vi look", false},
		{"the entity spells the mention differently", "<at>kojo</at> fix it", []entity{{Type: "mention", Mentioned: &account{ID: botID, Name: "kojo"}, Text: "<at>@kojo</at>"}}, "fix it", true},
		{"the tag carries an attribute", `<at id="0">Kojo</at> fix it`, []entity{mention}, "fix it", true},
		{"a renamed bot is matched by the entity", "<at>factory</at> fix it", []entity{{Type: "mention", Mentioned: &account{ID: botID, Name: "factory"}, Text: "<at>factory</at>"}}, "fix it", true},
		{"a mention the sender typed", "<at>kojo</at> fix it", nil, "@kojo fix it", false},
		{"entities decoded", "<at>kojo</at> is 1 &lt; 2 &amp;&amp; true?", []entity{mention}, "is 1 < 2 && true?", true},
		{"lines kept", "<at>kojo</at> one\r\ntwo", []entity{mention}, "one\ntwo", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			text, mentioned := stripBotMention(tt.text, tt.entities, bot)
			assert.Equal(t, tt.mentioned, mentioned)
			assert.Equal(t, tt.want, cleanText(text))
		})
	}

	_, mentioned := stripBotMention("<at>kojo</at> hi", []entity{mention}, nil)
	assert.False(t, mentioned, "without a recipient nobody is the bot")
}

func TestActivityTenant(t *testing.T) {
	t.Parallel()
	a := activity{}
	assert.Empty(t, a.tenant())
	a.Conversation = &conversation{TenantID: "T1"}
	assert.Equal(t, "T1", a.tenant())
	a.ChannelData = &channelData{Tenant: &idRef{ID: "t1"}}
	assert.Equal(t, "t1", a.tenant())
	a.ChannelData.Tenant.ID = "t2"
	assert.Empty(t, a.tenant(), "two tenants that disagree are no tenant")

	assert.False(t, (&activity{}).direct())
	assert.True(t, (&activity{Conversation: &conversation{}}).direct(), "without a type, a conversation that is no group is personal")
	assert.False(t, (&activity{Conversation: &conversation{IsGroup: true}}).direct())
}

func TestParseClick(t *testing.T) {
	t.Parallel()
	raw := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return b
	}
	choice := map[string]any{"kojo": map[string]any{"approval": "ap_1", "value": "approve"}}

	c, ok := parseClick(&activity{Type: "message", Value: raw(choice)})
	require.True(t, ok)
	assert.Equal(t, click{approvalID: "ap_1", value: "approve"}, c)

	c, ok = parseClick(&activity{Type: "invoke", Name: "adaptiveCard/action", Value: raw(map[string]any{
		"action": map[string]any{"type": "Action.Execute", "verb": "kojo.approval", "data": choice}, "trigger": "manual"})})
	require.True(t, ok)
	assert.Equal(t, click{approvalID: "ap_1", value: "approve"}, c)

	for name, act := range map[string]*activity{
		"no value":                 {Type: "message"},
		"not an object":            {Type: "message", Value: raw("approve")},
		"other data":               {Type: "message", Value: raw(map[string]any{"feedback": "x"})},
		"no approval":              {Type: "message", Value: raw(map[string]any{"kojo": map[string]any{"value": "approve"}})},
		"no value in the choice":   {Type: "message", Value: raw(map[string]any{"kojo": map[string]any{"approval": "ap_1"}})},
		"an invoke with bare data": {Type: "invoke", Value: raw(choice)},
	} {
		_, ok := parseClick(act)
		assert.False(t, ok, name)
	}
}

func TestNewChecksTheConfiguration(t *testing.T) {
	t.Parallel()
	ok := config.Teams{AppID: testAppID, AppPassword: testPassword, TenantID: testTenant}
	tests := []struct {
		name   string
		change func(*config.Teams)
		want   string
	}{
		{"no app ID", func(c *config.Teams) { c.AppID = " " }, "app_id is required"},
		{"no password", func(c *config.Teams) { c.AppPassword = "" }, "app_password is required"},
		{"no tenant at all", func(c *config.Teams) { c.TenantID = "" }, "tenant_id"},
		{"an unknown text format", func(c *config.Teams) { c.TextFormat = "html" }, "text_format"},
		{"a service URL that is no URL", func(c *config.Teams) { c.ServiceURL = "smba" }, "service_url"},
		{"a login URL with credentials", func(c *config.Teams) { c.LoginURL = "https://user:pw@login.example.com" }, "login_url"},
		{"a metadata URL of another scheme", func(c *config.Teams) { c.OpenIDMetadataURL = "file:///etc/keys" }, "openid_metadata_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := ok
			tt.change(&cfg)
			_, err := New(cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.NotContains(t, err.Error(), testPassword)
		})
	}

	a, err := New(ok)
	require.NoError(t, err)
	assert.Equal(t, "https://login.microsoftonline.com/"+testTenant+"/oauth2/v2.0/token", a.tokenURL, "a single-tenant bot gets its token from its tenant")
	assert.Equal(t, DefaultTokenScope, a.scope)
	assert.Equal(t, DefaultOpenIDMetadataURL, a.metadataURL)
	assert.Equal(t, "https://smba.trafficmanager.net/teams", a.serviceURL)
	assert.True(t, a.extended)

	multi, err := New(config.Teams{AppID: testAppID, AppPassword: testPassword, AllowedTenants: []string{testTenant}, TextFormat: "markdown",
		LoginURL: "https://login.microsoftonline.us/", TokenScope: "https://api.botframework.us/.default"})
	require.NoError(t, err)
	assert.Equal(t, "https://login.microsoftonline.us/botframework.com/oauth2/v2.0/token", multi.tokenURL)
	assert.Equal(t, "https://api.botframework.us/.default", multi.scope)
	assert.False(t, multi.extended)
}
