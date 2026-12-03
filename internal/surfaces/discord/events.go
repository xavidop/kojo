package discord

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// Message types a person writes
// (https://discord.com/developers/docs/resources/message#message-object-message-types).
// Everything else is a system message: a join, a pin, a boost.
const (
	messageDefault = 0
	messageReply   = 19
)

const (
	interactionComponent = 3 // a click on a message component
	componentActionRow   = 1
	componentButton      = 2

	// callbackDeferredUpdate acknowledges a click without changing the
	// message and without a loading state; the message is edited later.
	callbackDeferredUpdate = 6

	flagSuppressEmbeds = 1 << 2 // no link previews under the message
	flagEphemeral      = 1 << 6 // only the user who clicked sees the message
)

// What the adapter tells a user when it could not do its part.
const (
	noticeMessageFailed = "kōjō could not take this request because of an internal error. Try again in a moment."
	noticeClickFailed   = "kōjō could not record this click because of an internal error. Try again in a moment."
	noticeNotMember     = "kōjō only takes decisions from members of its server."
)

// interaction is the part of an interaction event the adapter reads.
type interaction struct {
	ID            string      `json:"id"`
	ApplicationID string      `json:"application_id"`
	Type          int         `json:"type"`
	Token         string      `json:"token"`
	GuildID       string      `json:"guild_id"`
	ChannelID     string      `json:"channel_id"`
	Member        *member     `json:"member"` // in a server
	User          *apiUser    `json:"user"`   // in a direct message
	Message       *apiMessage `json:"message"`
	Data          struct {
		CustomID      string `json:"custom_id"`
		ComponentType int    `json:"component_type"`
	} `json:"data"`
}

// sender is what the adapter knows about the author of a message or a click.
type sender struct {
	name  string
	email string
	roles []string // kōjō roles
}

// handleMessage turns a message event into a chat.Incoming and hands it to
// the Handler. It takes direct messages from members of the configured
// server, and messages in that server that mention the bot. Its own
// messages, those of other bots and webhooks, system messages, messages
// from other servers and events it has seen before are dropped.
func (a *Adapter) handleMessage(ctx context.Context, raw json.RawMessage, h chat.Handler) {
	var m apiMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		a.log.Debug("discord: unreadable message event", "error", err)
		return
	}
	self := a.self()
	switch {
	case m.ID == "" || m.ChannelID == "" || m.Author.ID == "":
		return
	case m.Type != messageDefault && m.Type != messageReply:
		return
	case m.Author.ID == self.userID:
		return // the bot's own message
	case m.Author.Bot || m.WebhookID != "":
		return // another bot: answering those can loop
	}
	direct := m.GuildID == ""
	if !direct {
		if m.GuildID != a.cfg.GuildID {
			a.log.Debug("discord: message from another server ignored", "server", m.GuildID)
			return
		}
		// A reply to one of the bot's messages mentions it too, unless
		// the author turned the ping off.
		if !slices.ContainsFunc(m.Mentions, func(u apiUser) bool { return u.ID == self.userID }) {
			return
		}
	}

	key := "message:" + m.ID
	if !a.seen.addIfAbsent(key, struct{}{}) {
		a.log.Debug("discord: duplicate message dropped", "message", m.ID)
		return
	}
	// Discord does not send the event again, so a failure is told to the
	// sender instead of being left for a retry.
	origin := chat.Thread{Surface: Surface, Channel: m.ChannelID, ThreadID: m.ID}
	failed := func(what string, err error) {
		a.seen.remove(key)
		a.log.Error("discord: "+what, "message", m.ID, "error", err)
		if _, err := a.Post(ctx, origin, chat.Outgoing{Text: noticeMessageFailed}); err != nil {
			a.log.Warn("discord: could not tell the sender about the failure", "error", err)
		}
	}

	who, isMember, err := a.sender(ctx, m.GuildID, m.Author, m.Member)
	if err != nil {
		failed("cannot look up the sender's roles", err)
		return
	}
	if !isMember {
		a.log.Debug("discord: direct message from someone who is not a member of the server ignored", "user", m.Author.ID)
		return
	}

	names := make(map[string]string, len(m.Mentions))
	for _, u := range m.Mentions {
		names[u.ID] = firstNonEmpty(u.GlobalName, u.Username)
	}
	replyTo := a.replyRoot(m, self.userID)
	if replyTo != "" {
		a.roots.put(m.ID, replyTo)
	}
	err = h.OnMessage(ctx, chat.Incoming{
		// Replies answer the message itself: see Post.
		Thread:    origin,
		MessageID: m.ID,
		UserID:    m.Author.ID,
		UserName:  who.name,
		UserEmail: who.email,
		Roles:     who.roles,
		Text:      strings.TrimSpace(nameMentions(stripMention(m.Content, self.userID), names)),
		Direct:    direct,
		ReplyTo:   replyTo,
	})
	if err != nil {
		failed("the handler refused a message", err)
	}
}

// handleInteraction turns a click on an approval button into a chat.Action.
//
// The click is acknowledged first, with a deferred update: Discord shows
// "This interaction failed" when no answer arrives within three seconds, and
// looking up the roles of someone who clicked in a direct message can take
// longer. The message itself changes later, when the engine resolves the
// approval.
func (a *Adapter) handleInteraction(ctx context.Context, raw json.RawMessage, h chat.Handler) {
	var in interaction
	if err := json.Unmarshal(raw, &in); err != nil {
		a.log.Debug("discord: unreadable interaction event", "error", err)
		return
	}
	if in.Type != interactionComponent || in.ID == "" || in.Token == "" {
		return // kōjō registers no commands
	}
	if !a.seen.addIfAbsent("interaction:"+in.ID, struct{}{}) {
		a.log.Debug("discord: duplicate click dropped", "interaction", in.ID)
		return
	}
	if err := a.rest.interactionCallback(ctx, in.ID, in.Token, map[string]int{"type": callbackDeferredUpdate}); err != nil {
		// The user sees a failure, but the click itself still counts.
		a.log.Warn("discord: could not acknowledge a click", "interaction", in.ID, "error", err)
	}
	// tell answers the click with a message only the user who clicked sees.
	tell := func(text string) {
		err := a.rest.followup(ctx, in.ApplicationID, in.Token, messageBody{
			Content: &text, AllowedMentions: noMentions(false), Flags: flagEphemeral,
		})
		if err != nil {
			a.log.Warn("discord: could not answer a click", "interaction", in.ID, "error", err)
		}
	}

	approvalID, value, ok := parseCustomID(in.Data.CustomID)
	user := in.User
	if in.Member != nil && in.Member.User != nil {
		user = in.Member.User
	}
	if !ok || in.Data.ComponentType != componentButton || user == nil || in.Message == nil {
		return // not one of kōjō's buttons
	}
	if in.GuildID != "" && in.GuildID != a.cfg.GuildID {
		a.log.Debug("discord: click from another server ignored", "server", in.GuildID)
		return
	}

	who, isMember, err := a.sender(ctx, in.GuildID, *user, in.Member)
	if err != nil {
		a.log.Error("discord: cannot look up the roles of who clicked", "interaction", in.ID, "error", err)
		tell(noticeClickFailed)
		return
	}
	if !isMember {
		tell(noticeNotMember)
		return
	}

	channel := firstNonEmpty(in.ChannelID, in.Message.ChannelID)
	err = h.OnAction(ctx, chat.Action{
		ApprovalID: approvalID,
		Value:      value,
		UserID:     user.ID,
		UserName:   who.name,
		UserEmail:  who.email,
		Roles:      who.roles,
		Message: chat.MessageRef{
			// What the engine posts about the click answers the
			// approval message.
			Thread:    chat.Thread{Surface: Surface, Channel: channel, ThreadID: in.Message.ID},
			MessageID: in.Message.ID,
		},
	})
	if err != nil {
		a.log.Error("discord: the handler refused a click", "interaction", in.ID, "error", err)
		tell(noticeClickFailed)
	}
}

// sender resolves the author of a message or a click: the display name, the
// email kojo.yaml maps the user to, and the kōjō roles their Discord roles
// give them.
//
// In the server the event carries the member with their roles. A direct
// message carries none, so the member is looked up in the configured
// server; isMember is false when the user is not in it.
func (a *Adapter) sender(ctx context.Context, guildID string, u apiUser, m *member) (s sender, isMember bool, err error) {
	if guildID == "" || m == nil {
		found, err := a.memberOf(ctx, u.ID)
		if err != nil {
			return sender{}, false, err
		}
		if found.absent {
			return sender{}, false, nil
		}
		m = &found.member
	}
	return sender{
		name:  displayName(firstNonEmpty(m.Nick, u.GlobalName, u.Username)),
		email: a.cfg.Users[u.ID],
		roles: a.kojoRoles(m.Roles),
	}, true, nil
}

// displayName makes a name a person chose for themselves safe to repeat. The
// engine writes it into messages the bot posts ("Approved by ..."), where a
// name such as [details](https://example.com) would otherwise show as a link
// the bot vouches for. Link syntax is broken up; the name stays readable.
func displayName(name string) string {
	return strings.NewReplacer("](", "] (", "://", ":/ /").Replace(oneLine(name))
}

// lookedUp is a cached member lookup. absent records that the user is not a
// member, so that a stranger's messages do not cost a lookup each.
type lookedUp struct {
	member member
	absent bool
}

// memberOf asks Discord for a user's membership of the configured server.
// The answer is kept for memberTTL.
func (a *Adapter) memberOf(ctx context.Context, userID string) (lookedUp, error) {
	if m, ok := a.members.get(userID); ok {
		return m, nil
	}
	m, err := a.rest.guildMember(ctx, a.cfg.GuildID, userID)
	switch {
	case isCode(err, codeUnknownMember):
		absent := lookedUp{absent: true}
		a.members.put(userID, absent)
		return absent, nil
	case err != nil:
		return lookedUp{}, err
	}
	found := lookedUp{member: m}
	a.members.put(userID, found)
	return found, nil
}

// kojoRoles maps Discord role IDs to kōjō roles with chat.discord.roles,
// weakest first. Every member has @everyone, whose ID is the server's.
func (a *Adapter) kojoRoles(roleIDs []string) []string {
	if len(a.cfg.Roles) == 0 {
		return nil
	}
	has := map[string]bool{}
	for _, id := range append([]string{a.cfg.GuildID}, roleIDs...) {
		if role, ok := a.cfg.Roles[id]; ok {
			has[role] = true
		}
	}
	var out []string
	for _, role := range config.Roles {
		if has[role] {
			out = append(out, role)
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// root returns the message the conversation of message id started from: the
// one remembered for it, or id itself.
func (a *Adapter) root(id string) string {
	if r, ok := a.roots.get(id); ok && r != "" {
		return r
	}
	return id
}

// replyRoot returns, for a reply, the message its conversation started
// from, and "" for a message that answers none. A reply to one of the bot's
// own replies that the adapter does not remember (it restarted, or another
// replica sent it) is followed through the reference the gateway sends
// with it.
func (a *Adapter) replyRoot(m apiMessage, botID string) string {
	if m.MessageReference == nil || m.MessageReference.MessageID == "" {
		return ""
	}
	to := m.MessageReference.MessageID
	if r, ok := a.roots.get(to); ok && r != "" {
		return r
	}
	if ref := m.ReferencedMessage; ref != nil && ref.Author.ID == botID && botID != "" &&
		ref.MessageReference != nil && ref.MessageReference.MessageID != "" {
		return ref.MessageReference.MessageID
	}
	return to
}
