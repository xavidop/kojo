package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	eventHello  = "hello"
	eventPosted = "posted"

	// channelDirect is the channel_type of a direct message channel.
	channelDirect = "D"
)

// wsMessage is what the server sends on the WebSocket: an event (Event is
// set, Seq counts the events of the connection) or the reply to a request
// (Status is set).
type wsMessage struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
	Seq   int64           `json:"seq"`

	Status   string    `json:"status"`
	SeqReply int64     `json:"seq_reply"`
	Error    *apiError `json:"error"`
}

// helloData is the data of the hello event, the first event of a new
// connection.
type helloData struct {
	ConnectionID  string `json:"connection_id"`
	ServerVersion string `json:"server_version"`
}

// postedData is the data of a posted event. Post is the post as a JSON
// string. The event also lists who the server considers mentioned; that
// list is not used, because it names the bot for @channel, @all and @here
// as well.
type postedData struct {
	Post        json.RawMessage `json:"post"`
	ChannelType string          `json:"channel_type"`
	SenderName  string          `json:"sender_name"`
}

// decodePost reads the post of a posted event: a JSON document inside a
// JSON string.
func decodePost(raw json.RawMessage) (post, error) {
	var p post
	var inner string
	if err := json.Unmarshal(raw, &inner); err == nil {
		raw = json.RawMessage(inner)
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return post{}, fmt.Errorf("the post of a posted event is not JSON: %w", err)
	}
	return p, nil
}

// preparePosted reads a posted event and decides whether the post is
// addressed to the bot: a direct message, or a post that mentions it. It
// makes no network call. For a post to deliver it returns the work that
// does so; for a post it ignores and for a duplicate it returns nil.
func (a *Adapter) preparePosted(data json.RawMessage, h chat.Handler) (func(context.Context) error, error) {
	var d postedData
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("the data of a posted event is not JSON: %w", err)
	}
	p, err := decodePost(d.Post)
	if err != nil {
		return nil, err
	}
	switch {
	case p.ID == "" || p.ChannelID == "" || p.UserID == "":
		return nil, nil
	case p.Type != "":
		// Joins, leaves, header changes and other system messages.
		return nil, nil
	case propIsTrue(p.Props, "from_bot") || propIsTrue(p.Props, "from_webhook"):
		// Another bot or a webhook. Answering those invites two bots to
		// talk to each other without end.
		return nil, nil
	}

	self, known := a.identity()
	if !known {
		// Without knowing who the bot is, nothing tells its own posts and
		// its mentions from the others.
		return nil, fmt.Errorf("the bot's identity is not known yet, post %s was not handled", p.ID)
	}
	if p.UserID == self.userID {
		return nil, nil // the bot's own post
	}
	direct := d.ChannelType == channelDirect
	text, mentioned := stripMention(p.Message, self.username)
	if !direct && !mentioned {
		return nil, nil
	}

	key := "post:" + p.ID
	if !a.seen.addIfAbsent(key, struct{}{}) {
		a.log.Debug("mattermost: duplicate dropped", "post", p.ID)
		return nil, nil
	}
	return func(ctx context.Context) error {
		err := a.deliver(ctx, p, strings.TrimPrefix(d.SenderName, "@"), text, direct, h)
		if err != nil {
			// Forgotten, so that a replay after a reconnect is handled afresh.
			a.seen.remove(key)
		}
		return err
	}, nil
}

// deliver looks the sender up and offers the message to the Handler.
func (a *Adapter) deliver(ctx context.Context, p post, senderName, text string, direct bool, h chat.Handler) error {
	thread := p.RootID
	if thread == "" {
		thread = p.ID
	}
	sender := a.lookupUser(ctx, p.UserID)
	if sender.name == "" {
		sender.name = senderName
	}
	in := chat.Incoming{
		Thread:    chat.Thread{Surface: Surface, Channel: p.ChannelID, ThreadID: thread},
		MessageID: p.ID,
		UserID:    p.UserID,
		UserName:  sender.name,
		UserEmail: sender.email,
		Text:      text,
		Direct:    direct,
	}

	// The WebSocket has no acknowledgement that would make the server send
	// the event again, so the adapter tries again itself.
	var last error
	for try := 1; try <= deliveryTries; try++ {
		if last = h.OnMessage(ctx, in); last == nil {
			return nil
		}
		if try == deliveryTries {
			break
		}
		a.log.Warn("mattermost: the handler refused a message, trying again", "post", p.ID, "try", try, "error", last)
		select {
		case <-ctx.Done():
			return fmt.Errorf("post %s: %w (%w)", p.ID, last, ctx.Err())
		case <-time.After(a.deliveryPause):
		}
	}
	return fmt.Errorf("post %s: %w", p.ID, last)
}

// propIsTrue reports whether a post prop is set. The server writes these
// flags as the string "true".
func propIsTrue(props map[string]any, key string) bool {
	switch v := props[key].(type) {
	case string:
		return v == "true"
	case bool:
		return v
	default:
		return false
	}
}

// stripMention removes the mentions of username ("@kojo") from a message
// and reports whether there was one. Code is left alone: Mattermost does
// not read "@kojo" in a code span as a mention either.
func stripMention(message, username string) (text string, mentioned bool) {
	if username == "" || !strings.Contains(message, "@") {
		return strings.TrimSpace(message), false
	}
	var (
		b       strings.Builder
		leading bool
	)
	for _, seg := range segments(message) {
		if seg.code {
			b.WriteString(seg.text)
			continue
		}
		s, last := seg.text, 0
		for _, loc := range mentionsOf(s, username) {
			start, end := loc[0], loc[1]
			if strings.TrimSpace(b.String()+s[last:start]) == "" {
				leading = true
			}
			b.WriteString(s[last:start])
			// "ask @kojo why" keeps one of the two spaces around the
			// mention, and a line that starts with it keeps none.
			if end < len(s) && s[end] == ' ' && (start == 0 || s[start-1] == ' ' || s[start-1] == '\n') {
				end++
			}
			last = end
			mentioned = true
		}
		b.WriteString(s[last:])
	}
	text = strings.TrimSpace(b.String())
	if leading {
		// "@kojo: fix it" and "@kojo, fix it" read the same as "@kojo fix it".
		text = strings.TrimSpace(strings.TrimLeft(text, ":,"))
	}
	return text, mentioned
}

// mentionsOf returns where "@username" stands in s as a mention, as byte
// ranges. Usernames are not case sensitive. Like Mattermost, it takes
// "@kojo." at the end of a sentence for a mention and "@kojo.x", "@kojo-x"
// and "mail@kojo" for something else.
func mentionsOf(s, username string) [][2]int {
	var out [][2]int
	for i := 0; i < len(s); i++ {
		if s[i] != '@' {
			continue
		}
		end := i + 1 + len(username)
		if end > len(s) || !strings.EqualFold(s[i+1:end], username) {
			continue
		}
		if prev, _ := utf8.DecodeLastRuneInString(s[:i]); i > 0 && isMentionRune(prev) {
			continue
		}
		next, size := utf8.DecodeRuneInString(s[end:])
		if end < len(s) && isNameRune(next) {
			continue
		}
		if end < len(s) && next == '.' {
			if after, _ := utf8.DecodeRuneInString(s[end+size:]); end+size < len(s) && isNameRune(after) {
				continue
			}
		}
		out = append(out, [2]int{i, end})
		i = end - 1
	}
	return out
}
