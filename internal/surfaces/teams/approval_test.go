package teams

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// executeClick is the invoke activity Teams sends when a user selects an
// Action.Execute button of the card in message cardID.
func executeClick(id, conversationID, cardID, userID, userName string, data any) map[string]any {
	return map[string]any{
		"type":      "invoke",
		"name":      "adaptiveCard/action",
		"id":        id,
		"channelId": "msteams",
		"from":      map[string]any{"id": userID, "name": userName},
		"conversation": map[string]any{
			"isGroup": true, "conversationType": "channel", "tenantId": testTenant, "id": conversationID,
		},
		"recipient": map[string]any{"id": botID, "name": "kojo"},
		"replyToId": cardID,
		"value": map[string]any{
			"action":  map[string]any{"type": "Action.Execute", "verb": "kojo.approval", "data": data},
			"trigger": "manual",
		},
		"channelData": map[string]any{
			"channel": map[string]any{"id": channelID}, "team": map[string]any{"id": teamID}, "tenant": map[string]any{"id": testTenant},
			"source": map[string]any{"name": "message"},
		},
	}
}

// submitClick is the message activity an Action.Submit button sends: what a
// client that does not know Action.Execute falls back to.
func submitClick(id, conversationID, cardID, userID, userName string, data any) map[string]any {
	act := executeClick(id, conversationID, cardID, userID, userName, nil)
	act["type"] = "message"
	delete(act, "name")
	act["value"] = data
	return act
}

// buttonData finds the data of a button on the card of a sent activity.
func buttonData(t *testing.T, call sent, title string) any {
	t.Helper()
	attachments := call.Activity["attachments"].([]any)
	require.Len(t, attachments, 1)
	attachment := attachments[0].(map[string]any)
	require.Equal(t, "application/vnd.microsoft.card.adaptive", attachment["contentType"])
	body := attachment["content"].(map[string]any)["body"].([]any)
	for _, el := range body {
		set := el.(map[string]any)
		if set["type"] != "ActionSet" {
			continue
		}
		for _, a := range set["actions"].([]any) {
			action := a.(map[string]any)
			if action["title"] == title {
				require.Equal(t, action["data"], action["fallback"].(map[string]any)["data"], "the fallback carries the same data")
				return action["data"]
			}
		}
	}
	t.Fatalf("the card has no button %q", title)
	return nil
}

func TestApprovalRoundTrip(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addMember(anaID, "Ana Ruiz", "ana@example.com", "")
	b := newBot(t, w)
	ctx := t.Context()
	conversationID := channelID + ";messageid=1700000000001"
	thread := b.thread(conversationID)
	ap := chat.Approval{ID: "ap_01J8", Title: "Open a pull request?", Text: "1 file changed, tests pass."}

	// Ask.
	ref, err := b.AskApproval(ctx, thread, ap)
	require.NoError(t, err)
	posts := w.sentCalls(http.MethodPost)
	require.Len(t, posts, 1)
	assert.Equal(t, conversationID, posts[0].Conversation, "the card is posted in the thread")
	assert.Equal(t, "message", posts[0].Activity["type"])
	assert.Equal(t, "Open a pull request?", posts[0].Activity["summary"], "the notification names the question")
	assert.NotContains(t, posts[0].Activity, "text", "a card travels alone, or Teams splits the message in two")
	assert.Equal(t, chat.MessageRef{Thread: thread, MessageID: "1800000000001"}, ref)

	// Click: Teams sends the data of the button back, and names the card.
	rr := b.deliver(executeClick("f:6a1e", conversationID, ref.MessageID, anaID, "Ana Ruiz", buttonData(t, posts[0], "Approve")))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, `{"statusCode":200,"type":"application/vnd.microsoft.activity.message","value":"Your choice was sent to kōjō."}`, rr.Body.String(),
		"an invoke is answered in the body")
	assert.Contains(t, rr.Header().Get("Content-Type"), "application/json")
	messages, actions := b.rec.got()
	assert.Empty(t, messages)
	require.Len(t, actions, 1)
	assert.Equal(t, chat.Action{
		ApprovalID: "ap_01J8",
		Value:      "approve",
		UserID:     anaID,
		UserName:   "Ana Ruiz",
		UserEmail:  "ana@example.com",
		Message:    ref,
	}, actions[0])

	// Resolve: the card is replaced by one without buttons.
	require.NoError(t, b.ResolveApproval(ctx, actions[0].Message, ap, "Approved by Ana Ruiz"))
	puts := w.sentCalls(http.MethodPut)
	require.Len(t, puts, 1)
	assert.Equal(t, conversationID, puts[0].Conversation)
	assert.Equal(t, ref.MessageID, puts[0].ActivityID)
	raw := string(puts[0].Raw)
	assert.Contains(t, raw, "Open a pull request?")
	assert.Contains(t, raw, "1 file changed, tests pass.")
	assert.Contains(t, raw, "Approved by Ana Ruiz")
	assert.NotContains(t, raw, "Action.Execute")
	assert.NotContains(t, raw, "Action.Submit")

	// The same click delivered again changes nothing.
	rr = b.deliver(executeClick("f:6a1e", conversationID, ref.MessageID, anaID, "Ana Ruiz", buttonData(t, posts[0], "Approve")))
	assert.Equal(t, http.StatusOK, rr.Code)
	_, actions = b.rec.got()
	assert.Len(t, actions, 1)
}

func TestApprovalClickFromAnOlderClient(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addMember(viID, "Vi", "vi@example.com", "")
	b := newBot(t, w)
	_, err := b.AskApproval(t.Context(), b.thread(personal), chat.Approval{ID: "ap_2", Title: "Merge?"})
	require.NoError(t, err)
	deny := buttonData(t, w.sentCalls(http.MethodPost)[0], "Deny")

	// The fallback Action.Submit arrives as a message with a value.
	act := submitClick("1700000000050", personal, "1800000000001", viID, "Vi", deny)
	act["conversation"] = map[string]any{"conversationType": "personal", "tenantId": testTenant, "id": personal}
	act["channelData"] = map[string]any{"tenant": map[string]any{"id": testTenant}}
	rr := b.deliver(act)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Empty(t, rr.Body.String(), "a message needs no answer in the body")
	messages, actions := b.rec.got()
	assert.Empty(t, messages, "a click is not a message to the bot")
	require.Len(t, actions, 1)
	assert.Equal(t, "ap_2", actions[0].ApprovalID)
	assert.Equal(t, "deny", actions[0].Value)
	assert.Equal(t, "vi@example.com", actions[0].UserEmail)
	assert.Equal(t, chat.MessageRef{Thread: b.thread(personal), MessageID: "1800000000001"}, actions[0].Message)
}

func TestInvokes(t *testing.T) {
	t.Parallel()
	data := map[string]any{"kojo": map[string]any{"approval": "ap_1", "value": "approve"}}

	t.Run("an invoke that is not an approval is not implemented", func(t *testing.T) {
		t.Parallel()
		b := newBot(t, newWorld(t))
		for name, act := range map[string]map[string]any{
			"another name":  with(executeClick("f:1", channelID, "1", anaID, "Ana", data), func(a map[string]any) { a["name"] = "composeExtension/query" }),
			"other data":    executeClick("f:2", channelID, "1", anaID, "Ana", map[string]any{"feedback": "nice"}),
			"a task module": with(executeClick("f:3", channelID, "1", anaID, "Ana", nil), func(a map[string]any) { a["name"] = "task/fetch"; a["value"] = map[string]any{} }),
		} {
			rr := b.deliver(act)
			assert.Equal(t, http.StatusNotImplemented, rr.Code, name)
		}
		_, actions := b.rec.got()
		assert.Empty(t, actions)
	})

	t.Run("a refused click is answered as an error and can be repeated", func(t *testing.T) {
		t.Parallel()
		b := newBot(t, newWorld(t))
		b.rec.fail(assert.AnError)

		rr := b.deliver(executeClick("f:1", channelID, "1", anaID, "Ana", data))

		assert.Equal(t, http.StatusOK, rr.Code, "a processed invoke is answered with 200 and says how it went in the body")
		assert.JSONEq(t, `{"statusCode":500,"type":"application/vnd.microsoft.error","value":{"code":"InternalServerError","message":"kōjō could not record the choice. Try again."}}`, rr.Body.String())

		b.rec.fail(nil)
		rr = b.deliver(executeClick("f:1", channelID, "1", anaID, "Ana", data))
		assert.Contains(t, rr.Body.String(), `"statusCode":200`)
		_, actions := b.rec.got()
		assert.Len(t, actions, 1)
	})

	t.Run("an unauthenticated click gets nowhere", func(t *testing.T) {
		t.Parallel()
		b := newBot(t, newWorld(t))
		rr := b.deliver(executeClick("f:1", channelID, "1", anaID, "Ana", data), tokenOptions{key: keyRogue()})
		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		_, actions := b.rec.got()
		assert.Empty(t, actions)
	})
}

// TestRolesWithTheEngine puts the real engine behind the adapter: who a
// Teams user is in kōjō is decided by the email the roster gives, mapped
// through the rbac object.
func TestRolesWithTheEngine(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	w := newWorld(t)
	w.addMember(anaID, "Ana Ruiz", "Ana@Example.com", "")
	w.addMember(viID, "Vi", "vi@example.com", "")
	b := newBot(t, w)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	tier := config.Tier{Provider: "mock", Model: "m"}
	boot := &config.Boot{Models: config.Models{Tiers: map[string]config.Tier{"fast": tier, "strong": tier}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{
		"ana@example.com": {config.RoleOperator},
		"vi@example.com":  {config.RoleViewer},
	}}, "test", "")
	require.NoError(t, err)
	engine := &core.Engine{Store: st, Config: cfg, Chats: map[string]chat.Adapter{Surface: b.Adapter}, Log: log}
	b.route = b.Routes(engine)[MessagesPath]
	deliver := func(act map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		rr := b.deliver(act)
		require.Contains(t, []int{http.StatusOK}, rr.Code, rr.Body.String())
		return rr
	}

	// A mention by an operator becomes a trusted request; one by a viewer
	// and one by a stranger do not.
	conversationID := channelID + ";messageid=1700000000001"
	deliver(channelMessage("1700000000001", "1700000000001", "<at>kojo</at> fix the flaky queue test", botMention()))
	fromVi := channelMessage("1700000000002", "1700000000001", "<at>kojo</at> and merge it", botMention())
	fromVi["from"] = map[string]any{"id": viID, "name": "Vi"}
	deliver(fromVi)
	stranger := channelMessage("1700000000003", "1700000000001", "<at>kojo</at> delete the repository", botMention())
	stranger["from"] = map[string]any{"id": "29:unknown", "name": "Mallory"}
	deliver(stranger)

	sessions, err := st.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, sessions, 3)
	trusted := map[string]bool{}
	for _, s := range sessions {
		trusted[s.Request.Text] = s.Request.Actor.Trusted
		require.NotNil(t, s.Request.Thread)
		assert.Equal(t, store.ThreadRef{Surface: "teams", Channel: conversationID + "|" + w.connector.URL + "/", ThreadID: "1700000000001"}, *s.Request.Thread,
			"the session keeps what a reply needs: the conversation and the service URL")
	}
	assert.Equal(t, map[string]bool{
		"fix the flaky queue test": true,
		"and merge it":             false,
		"delete the repository":    false,
	}, trusted)

	// The engine asks in that thread, as it does from a session.
	thread := sessions[0].Request.Thread
	approval := &store.Approval{SessionID: sessions[0].ID, Kind: "open_pr", Title: "Open a pull request?", Text: "1 file changed.", Thread: thread}
	require.NoError(t, st.PutApproval(ctx, approval))
	ask := chat.Approval{ID: approval.ID, Title: approval.Title, Text: approval.Text}
	ref, err := b.AskApproval(ctx, chat.Thread{Surface: thread.Surface, Channel: thread.Channel, ThreadID: thread.ThreadID}, ask)
	require.NoError(t, err)
	card := w.sentCalls(http.MethodPost)[0]
	approve := buttonData(t, card, "Approve")

	// A viewer clicks Approve: nothing is decided, the buttons stay, and the
	// thread is told why.
	deliver(executeClick("f:1", conversationID, ref.MessageID, viID, "Vi", approve))
	got, err := st.GetApproval(ctx, approval.ID)
	require.NoError(t, err)
	assert.Equal(t, "pending", got.Status)
	assert.Empty(t, w.sentCalls(http.MethodPut), "the card keeps its buttons")
	posts := w.sentCalls(http.MethodPost)
	require.Len(t, posts, 2)
	assert.Equal(t, conversationID, posts[1].Conversation)
	assert.Equal(t, "Vi cannot decide this: it needs the operator role in kōjō.", posts[1].Activity["text"])

	// So does someone the roster does not know.
	deliver(executeClick("f:2", conversationID, ref.MessageID, "29:unknown", "Mallory", approve))
	got, err = st.GetApproval(ctx, approval.ID)
	require.NoError(t, err)
	assert.Equal(t, "pending", got.Status)

	// An operator clicks: decided, and the card shows the outcome.
	deliver(executeClick("f:3", conversationID, ref.MessageID, anaID, "Ana Ruiz", approve))
	got, err = st.GetApproval(ctx, approval.ID)
	require.NoError(t, err)
	assert.Equal(t, "approved", got.Status)
	assert.Equal(t, "Ana@Example.com", got.DecidedBy)
	puts := w.sentCalls(http.MethodPut)
	require.Len(t, puts, 1)
	assert.Equal(t, ref.MessageID, puts[0].ActivityID)
	assert.Contains(t, string(puts[0].Raw), "Approved by Ana Ruiz")
	assert.NotContains(t, string(puts[0].Raw), "Action.Execute")

	// A later click by the same operator does not change the decision.
	deliver(executeClick("f:4", conversationID, ref.MessageID, anaID, "Ana Ruiz", buttonData(t, card, "Deny")))
	got, err = st.GetApproval(ctx, approval.ID)
	require.NoError(t, err)
	assert.Equal(t, "approved", got.Status)

	// Both refusals are in the audit log.
	audit, err := st.ListAudit(ctx, store.AuditFilter{})
	require.NoError(t, err)
	var rejected, decided int
	for _, e := range audit {
		switch e.Action {
		case "request.reject":
			rejected++
		case "approval.decide":
			decided++
		}
	}
	assert.Equal(t, 2, rejected)
	assert.Equal(t, 1, decided)
}
