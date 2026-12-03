package discordmock

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// ErrInteractionFailed is returned by ClickButton when the bot did not
// answer the click within the deadline: what Discord shows the user as
// "This interaction failed".
var ErrInteractionFailed = errors.New("discordmock: the interaction was not acknowledged in time")

var mentionRe = regexp.MustCompile(`<@!?(\d+)>`)

// Sent names a message a user sent.
type Sent struct {
	ID        string
	ChannelID string
}

// Click is the bot's answer to a button click.
type Click struct {
	InteractionID string
	// Callback is the interaction callback type the bot answered with:
	// 6 is a deferred message update.
	Callback int
	// After is how long the answer took.
	After time.Duration
}

// pendingClick is an interaction waiting for its callback.
type pendingClick struct {
	id, token string
	sent      time.Time
	done      chan struct{}
	acked     bool
	callback  int
	after     time.Duration
}

// SendMessage sends a message of a user in a channel of the server. As for
// a bot without the message-content intent, the event only carries the text
// when the text mentions the bot.
func (m *Mock) SendMessage(channelID, userID, text string) (Sent, error) {
	return m.send(channelID, userID, text, "", false, true)
}

// SendMention sends a message that starts with a mention of the bot.
func (m *Mock) SendMention(channelID, userID, text string) (Sent, error) {
	return m.send(channelID, userID, "<@"+BotUserID+"> "+text, "", false, true)
}

// SendReply sends a reply to a message. With ping set the reply mentions
// the author of the message it answers, as Discord does by default.
func (m *Mock) SendReply(channelID, userID, toMessageID, text string, ping bool) (Sent, error) {
	return m.send(channelID, userID, text, toMessageID, ping, true)
}

// SendDM sends a direct message from a user to the bot.
func (m *Mock) SendDM(userID, text string) (Sent, error) {
	m.mu.Lock()
	channel := m.dmChannel(userID)
	m.mu.Unlock()
	return m.send(channel, userID, text, "", false, false)
}

func (m *Mock) send(channelID, userID, text, replyTo string, ping, inGuild bool) (Sent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	author := m.user(userID)

	mentioned := map[string]bool{}
	var mentions []any
	mention := func(id string) {
		if !mentioned[id] {
			mentioned[id] = true
			u := botUser()
			if id != BotUserID {
				u = m.user(id)
			}
			mentions = append(mentions, userObject(u))
		}
	}
	for _, sub := range mentionRe.FindAllStringSubmatch(text, -1) {
		mention(sub[1])
	}

	msg := &stored{authorID: userID}
	msg.ID, msg.ChannelID, msg.Content = m.newID(), channelID, text
	event := map[string]any{
		"id":               msg.ID,
		"channel_id":       channelID,
		"author":           userObject(author),
		"type":             typeDefault,
		"timestamp":        time.Now().UTC().Format(time.RFC3339),
		"tts":              false,
		"pinned":           false,
		"mention_everyone": false,
		"mention_roles":    []any{},
		"attachments":      []any{},
		"embeds":           []any{},
		"flags":            0,
	}
	if replyTo != "" {
		target, ok := m.byID[replyTo]
		if !ok {
			return Sent{}, fmt.Errorf("discordmock: no message %s to reply to", replyTo)
		}
		event["type"] = typeReply
		event["message_reference"] = map[string]any{"message_id": replyTo, "channel_id": channelID}
		// Discord sends the message a reply answers along with it.
		if target.event != nil {
			event["referenced_message"] = target.event
		} else {
			event["referenced_message"] = botMessageObject(target)
		}
		if ping {
			mention(target.authorID)
		}
	}
	if mentions == nil {
		mentions = []any{}
	}
	event["mentions"] = mentions
	if inGuild {
		msg.guildID = m.opts.Guild.ID
		event["guild_id"] = m.opts.Guild.ID
		event["member"] = memberObject(author)
	}
	// Without the message-content intent the text only comes with direct
	// messages and with messages that mention the bot.
	event["content"] = ""
	if !inGuild || mentioned[BotUserID] || m.opts.AllowedIntents&IntentMessageContent != 0 {
		event["content"] = text
	}

	msg.event = event
	m.messages = append(m.messages, msg)
	m.byID[msg.ID] = msg
	if err := m.dispatchLocked("MESSAGE_CREATE", event); err != nil {
		return Sent{}, err
	}
	return Sent{ID: msg.ID, ChannelID: channelID}, nil
}

// Redeliver sends the event of a user's message again, with a new sequence
// number.
func (m *Mock) Redeliver(messageID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.byID[messageID]
	if !ok || msg.event == nil {
		return fmt.Errorf("discordmock: no user message %s", messageID)
	}
	return m.dispatchLocked("MESSAGE_CREATE", msg.event)
}

// ClickButton plays a user clicking the button with that label on a message
// kōjō posted, and waits for the bot to answer the interaction. In a direct
// message channel the interaction carries the user; in the server it
// carries the member with their roles.
func (m *Mock) ClickButton(messageID, label, userID string) (Click, error) {
	m.mu.Lock()
	msg, ok := m.byID[messageID]
	if !ok || msg.authorID != BotUserID {
		m.mu.Unlock()
		return Click{}, fmt.Errorf("discordmock: kōjō posted no message %s", messageID)
	}
	var button *Button
	for i := range msg.Buttons {
		if msg.Buttons[i].Label == label {
			button = &msg.Buttons[i]
		}
	}
	if button == nil {
		m.mu.Unlock()
		return Click{}, fmt.Errorf("discordmock: message %s has no button %q", messageID, label)
	}
	user := m.user(userID)

	click := &pendingClick{id: m.newID(), token: randomID(24), sent: time.Now(), done: make(chan struct{})}
	m.pending[click.id] = click
	event := map[string]any{
		"id":              click.id,
		"application_id":  ApplicationID,
		"type":            3,
		"token":           click.token,
		"version":         1,
		"channel_id":      msg.ChannelID,
		"app_permissions": "0",
		"locale":          "en-US",
		"data":            map[string]any{"custom_id": button.CustomID, "component_type": 2},
		"message":         botMessageObject(msg),
	}
	if _, dm := m.dmUsers[msg.ChannelID]; dm {
		event["user"] = userObject(user)
	} else {
		member := memberObject(user)
		member["user"] = userObject(user)
		event["guild_id"] = m.opts.Guild.ID
		event["member"] = member
	}
	err := m.dispatchLocked("INTERACTION_CREATE", event)
	m.mu.Unlock()
	if err != nil {
		return Click{}, err
	}

	select {
	case <-click.done:
	case <-time.After(m.opts.InteractionDeadline):
		return Click{InteractionID: click.id}, ErrInteractionFailed
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return Click{InteractionID: click.id, Callback: click.callback, After: click.after}, nil
}
