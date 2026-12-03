package teams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// maxBody bounds a request body. Teams limits a message to about 100 KB.
const maxBody = 1 << 20

// messageIDMarker precedes the root message of a channel thread in the
// conversation ID Teams sends: "19:…@thread.tacv2;messageid=1700000000000".
const messageIDMarker = ";messageid="

// atTagRe matches a mention in the text of an activity: <at>Name</at>.
var atTagRe = regexp.MustCompile(`(?is)<at\b[^>]*>(.*?)</at>`)

// Routes returns the handler to mount on the public server: /teams/messages,
// the bot's messaging endpoint.
func (a *Adapter) Routes(h chat.Handler) map[string]http.Handler {
	return map[string]http.Handler{
		MessagesPath: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.serve(w, r, h) }),
	}
}

// serve answers one request of the Bot Connector. Nothing of the body is
// acted on before the bearer token is verified and the activity agrees with
// it.
func (a *Adapter) serve(w http.ResponseWriter, r *http.Request, h chat.Handler) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	reject := func(status int, public string, reason error) {
		a.log.Warn("teams: request rejected", "status", status, "reason", reason.Error())
		http.Error(w, public, status)
	}

	who, err := a.authenticate(r.Context(), r.Header.Get("Authorization"))
	switch {
	case errors.Is(err, errKeysUnavailable):
		reject(http.StatusServiceUnavailable, "the token cannot be verified right now", err)
		return
	case err != nil:
		reject(http.StatusUnauthorized, "invalid token", err)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "cannot read the request body", http.StatusBadRequest)
		return
	}
	var act activity
	if err := json.Unmarshal(body, &act); err != nil {
		http.Error(w, "the body is not an activity", http.StatusBadRequest)
		return
	}

	// The token vouches for one service URL and, through its key, for a set
	// of channels. An activity that names another is not what was signed.
	switch {
	case !sameURL(who.serviceURL, act.ServiceURL):
		reject(http.StatusForbidden, "the service URL does not match the token", fmt.Errorf("the activity names service URL %q, the token %q", act.ServiceURL, who.serviceURL))
		return
	case act.ChannelID != channelTeams:
		reject(http.StatusForbidden, "only Microsoft Teams is served here", fmt.Errorf("the activity comes from channel %q", act.ChannelID))
		return
	case !slices.Contains(who.endorsements, act.ChannelID):
		reject(http.StatusForbidden, "the token is not endorsed for this channel", fmt.Errorf("the signing key does not endorse channel %q", act.ChannelID))
		return
	}
	if _, err := a.trusted(act.ServiceURL); err != nil {
		reject(http.StatusForbidden, "the service URL is not a Teams endpoint", err)
		return
	}
	if tenant := act.tenant(); !a.allowedTenant(tenant) {
		reject(http.StatusForbidden, "this tenant is not allowed", fmt.Errorf("tenant %q is not tenant_id or one of allowed_tenants", tenant))
		return
	}

	switch act.Type {
	case typeMessage:
		if err := a.handleMessage(r.Context(), &act, h); err != nil {
			a.log.Error("teams: the handler refused a message", "error", err)
			http.Error(w, "the message could not be accepted", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	case typeInvoke:
		a.serveInvoke(w, r, &act, h)
	default:
		// conversationUpdate, installationUpdate, messageReaction, typing
		// and the rest: nothing to do.
		w.WriteHeader(http.StatusOK)
	}
}

// serveInvoke answers an invoke activity. The only one handled is the click
// on an Action.Execute button, which wants its answer in the response body.
func (a *Adapter) serveInvoke(w http.ResponseWriter, r *http.Request, act *activity, h chat.Handler) {
	c, ok := parseClick(act)
	if act.Name != invokeCardAction || !ok {
		http.Error(w, "this invoke is not handled", http.StatusNotImplemented)
		return
	}
	answer := map[string]any{"statusCode": http.StatusOK, "type": invokeMessage, "value": "Your choice was sent to kōjō."}
	if err := a.handleClick(r.Context(), act, c, h); err != nil {
		a.log.Error("teams: the handler refused a click", "error", err)
		answer = map[string]any{"statusCode": http.StatusInternalServerError, "type": invokeError,
			"value": map[string]string{"code": "InternalServerError", "message": "kōjō could not record the choice. Try again."}}
	}
	// An invoke that was processed is answered with 200; the outcome is in
	// the body.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(answer)
}

// handleMessage turns a message activity into a chat.Incoming and hands it
// to the Handler: a message in a personal chat, or one that mentions the bot
// anywhere else. A click on an Action.Submit button also arrives as a
// message. It returns nil for what it ignores and for duplicates.
func (a *Adapter) handleMessage(ctx context.Context, act *activity, h chat.Handler) error {
	if act.fromID() == "" || act.conversationID() == "" {
		return nil
	}
	if act.fromID() == act.recipientID() || act.From.Role == roleBot {
		return nil // the bot's own message, or another bot's
	}
	if c, ok := parseClick(act); ok {
		return a.handleClick(ctx, act, c, h)
	}
	if act.ID == "" {
		return nil
	}

	direct := act.direct()
	text, mentioned := stripBotMention(act.Text, act.Entities, act.Recipient)
	if !direct && !mentioned {
		// The bot only sees such messages when the app was granted all
		// messages of the conversation; they are not addressed to it.
		return nil
	}
	text = cleanText(text)
	if text == "" {
		return nil
	}

	conv := act.conversationID()
	return a.accept(ctx, []string{"activity:" + conv + ":" + act.ID}, func(ctx context.Context) error {
		who := a.sender(ctx, act)
		return h.OnMessage(ctx, chat.Incoming{
			Thread:    a.thread(act),
			MessageID: act.ID,
			UserID:    who.id,
			UserName:  who.name,
			UserEmail: who.email,
			Text:      text,
			Direct:    direct,
		})
	})
}

// click is what a button of an approval card carries.
type click struct {
	approvalID string
	value      string
}

// handleClick turns a click on an approval button into a chat.Action.
func (a *Adapter) handleClick(ctx context.Context, act *activity, c click, h chat.Handler) error {
	if act.fromID() == "" || act.conversationID() == "" {
		return nil
	}
	var keys []string
	if act.ID != "" {
		keys = append(keys, "activity:"+act.conversationID()+":"+act.ID)
	}
	return a.accept(ctx, keys, func(ctx context.Context) error {
		who := a.sender(ctx, act)
		return h.OnAction(ctx, chat.Action{
			ApprovalID: c.approvalID,
			Value:      c.value,
			UserID:     who.id,
			UserName:   who.name,
			UserEmail:  who.email,
			// The click names the card it came from in replyToId.
			Message: chat.MessageRef{Thread: a.thread(act), MessageID: act.ReplyToID},
		})
	})
}

// parseClick reads the data of an approval button out of an activity. An
// Action.Execute click is an invoke whose value wraps the action; an
// Action.Submit click is a message whose value is the data itself.
func parseClick(act *activity) (click, bool) {
	if len(act.Value) == 0 {
		return click{}, false
	}
	var v struct {
		cardData
		Action *struct {
			Data cardData `json:"data"`
		} `json:"action"`
	}
	if err := json.Unmarshal(act.Value, &v); err != nil {
		return click{}, false
	}
	data := v.cardData
	if act.Type == typeInvoke {
		if v.Action == nil {
			return click{}, false
		}
		data = v.Action.Data
	}
	if data.Kojo == nil || data.Kojo.Approval == "" || data.Kojo.Value == "" {
		return click{}, false
	}
	return click{approvalID: data.Kojo.Approval, value: data.Kojo.Value}, true
}

// thread is where an activity belongs, as a reply needs it: the conversation
// ID exactly as Teams sent it (in a channel it names the thread) and the
// service URL to answer at.
func (a *Adapter) thread(act *activity) chat.Thread {
	conv := act.conversationID()
	t := chat.Thread{Surface: Surface, Channel: joinChannel(conv, act.ServiceURL)}
	if _, root, ok := strings.Cut(conv, messageIDMarker); ok {
		t.ThreadID = root
	}
	return t
}

// member is what the conversation roster tells about a sender.
type member struct {
	id    string
	name  string
	email string
}

// sender resolves who sent an activity. The email comes from the roster of
// the conversation (email, or the user principal name when there is none)
// and is cached. A failed lookup is logged and leaves the email empty: the
// request is still delivered, and runs without a role.
func (a *Adapter) sender(ctx context.Context, act *activity) member {
	who := member{id: act.From.AADObjectID, name: act.From.Name}
	if who.id == "" {
		who.id = act.From.ID
	}
	key := strings.ToLower(act.tenant()) + ":" + act.From.ID
	if m, ok := a.members.get(key); ok {
		who.email = m.email
		if who.name == "" {
			who.name = m.name
		}
		return who
	}
	var out memberResponse
	path := "/v3/conversations/" + url.PathEscape(act.rosterID()) + "/members/" + url.PathEscape(act.From.ID)
	if err := a.call(ctx, http.MethodGet, act.ServiceURL, path, nil, &out); err != nil {
		a.log.Warn("teams: could not look up the sender, the request runs without a role", "user", who.id, "error", err)
		return who
	}
	m := member{name: out.Name, email: strings.TrimSpace(out.Email)}
	if upn := strings.TrimSpace(out.UserPrincipalName); m.email == "" && isAddress(upn) {
		m.email = upn
	}
	a.members.put(key, m)
	who.email = m.email
	if who.name == "" {
		who.name = m.name
	}
	return who
}

// isAddress reports whether a user principal name can stand in for an email
// address. A guest's does not: it reads user_host#EXT#@tenant.
func isAddress(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && at < len(s)-1 && !strings.ContainsAny(s, "# \t")
}

// stripBotMention removes the mentions of the bot from the text of an
// activity and reports whether there was one. Whether a mention is the bot's
// is read from the entities, never from the text, which the sender controls.
func stripBotMention(text string, entities []entity, bot *account) (string, bool) {
	if bot == nil || bot.ID == "" {
		return text, false
	}
	names := map[string]bool{}
	for _, e := range entities {
		if e.Type != entityMention || e.Mentioned == nil || e.Mentioned.ID != bot.ID {
			continue
		}
		names[mentionName(e.Text)] = true
		names[mentionName(e.Mentioned.Name)] = true
	}
	if len(names) == 0 {
		return text, false
	}
	names[mentionName(bot.Name)] = true
	delete(names, "")

	var (
		b       strings.Builder
		last    int
		leading bool
	)
	for _, loc := range atTagRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := loc[0], loc[1]
		if !names[mentionName(text[loc[2]:loc[3]])] {
			continue
		}
		leading = leading || strings.TrimSpace(text[:start]) == ""
		if start > last && text[start-1] == ' ' && end < len(text) {
			switch {
			case text[end] == ' ':
				end++ // "ask <at>kojo</at> why" keeps one of the two spaces
			case strings.IndexByte(",.:;!?", text[end]) >= 0:
				start-- // "hey <at>kojo</at>, why" keeps none
			}
		}
		b.WriteString(text[last:start])
		last = end
	}
	b.WriteString(text[last:])
	out := b.String()
	if leading {
		// "@kojo: fix it" and "@kojo, fix it" read the same as "@kojo fix it".
		out = strings.TrimLeft(strings.TrimLeft(cleanSpaces(out), " \t\n"), ":,")
	}
	return out, true
}

// mentionName normalises the name inside a mention for comparison.
func mentionName(s string) string {
	if m := atTagRe.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(html.UnescapeString(s)), "@"))
}

// cleanText turns the text of a Teams message into plain text: mentions of
// other people become @Name, HTML entities are decoded and non-breaking
// spaces become spaces.
func cleanText(s string) string {
	s = atTagRe.ReplaceAllStringFunc(s, func(m string) string {
		name := strings.TrimPrefix(strings.TrimSpace(atTagRe.FindStringSubmatch(m)[1]), "@")
		if name == "" {
			return ""
		}
		return "@" + name
	})
	return strings.TrimSpace(cleanSpaces(html.UnescapeString(s)))
}

// cleanSpaces normalises line ends and the non-breaking spaces Teams puts
// after a mention.
func cleanSpaces(s string) string {
	return strings.NewReplacer("\r\n", "\n", "\r", "\n", " ", " ", "&nbsp;", " ").Replace(s)
}

// accept runs work for an activity identified by keys, unless one of the
// keys was accepted before: then the activity is a duplicate and accept
// returns nil without running anything.
//
// It waits for work up to the ack budget. When work fails in that time the
// keys are forgotten and the error is returned, so that the request fails
// and a retry is handled afresh. When work takes longer, accept returns nil
// and work finishes in the background: it is detached from ctx, which ends
// with the HTTP request.
func (a *Adapter) accept(ctx context.Context, keys []string, work func(context.Context) error) error {
	claimed := make([]string, 0, len(keys))
	for _, k := range keys {
		if !a.seen.addIfAbsent(k, struct{}{}) {
			a.log.Debug("teams: duplicate dropped", "key", k)
			return nil
		}
		claimed = append(claimed, k)
	}

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workTimeout)
	done := make(chan error, 1)
	go func() {
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("teams: the handler panicked: %v", p)
			}
		}()
		done <- work(wctx)
	}()

	timer := time.NewTimer(a.ackBudget)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			for _, k := range claimed {
				a.seen.remove(k)
			}
		}
		return err
	case <-timer.C:
		go func() {
			if err := <-done; err != nil {
				a.log.Error("teams: handling failed after the request was acknowledged", "error", err)
			}
		}()
		return nil
	}
}
