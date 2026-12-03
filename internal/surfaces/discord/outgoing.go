package discord

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// customIDPrefix starts the custom_id of an approval button; the rest
	// is "<approval ID>:<option value>".
	customIDPrefix = "kojo:approval:"

	maxRowButtons = 5 // buttons in one action row
	maxRows       = 5 // action rows in one message

	// outcomeReserve is the room an approval message keeps for the line
	// that later replaces its buttons.
	outcomeReserve  = 200
	approvalDefault = "Approval needed"

	// Button styles
	// (https://discord.com/developers/docs/components/reference#button-button-styles).
	styleSecondary = 2 // grey
	styleSuccess   = 3 // green
	styleDanger    = 4 // red
)

// defaultOptions are the buttons of an approval that names none.
var defaultOptions = []chat.Option{
	{Value: "approve", Label: "Approve", Style: "primary"},
	{Value: "deny", Label: "Deny", Style: "danger"},
}

// Post sends a message to a channel. The Markdown text is converted to
// Discord's dialect. When t names a message (ThreadID) the message is a
// reply to it, which notifies its author; this works the same in server
// channels, in Discord threads and in direct messages. A text longer than
// one message continues in further messages of the channel; the returned
// ref is the first one.
//
// t.Channel is a channel ID, or "user:<user id>" to send a direct message.
// Nothing in the text notifies anyone: mentions are shown but do not ping.
func (a *Adapter) Post(ctx context.Context, t chat.Thread, m chat.Outgoing) (chat.MessageRef, error) {
	chunks := splitMessage(toDiscord(m.Text), maxContent)
	if len(chunks) == 0 {
		return chat.MessageRef{}, errors.New("discord: post: the message is empty")
	}
	if t.ThreadID != "" && !isSnowflake(t.ThreadID) {
		return chat.MessageRef{}, fmt.Errorf("discord: post: %q is not a message ID", t.ThreadID)
	}
	channel, err := a.channelFor(ctx, t.Channel)
	if err != nil {
		return chat.MessageRef{}, err
	}

	var first chat.MessageRef
	for i, text := range chunks {
		replyTo := ""
		if i == 0 {
			replyTo = t.ThreadID
		}
		id, err := a.send(ctx, channel, replyTo, true, text, nil)
		if err != nil {
			return first, fmt.Errorf("discord: post message (part %d of %d): %w", i+1, len(chunks), err)
		}
		if i == 0 {
			first = chat.MessageRef{
				Thread:    chat.Thread{Surface: Surface, Channel: channel, ThreadID: t.ThreadID},
				MessageID: id,
			}
		}
	}
	return first, nil
}

// Update replaces a posted message. A text too long for one message keeps
// its first part in the message and posts the rest after it, the first of
// them as a reply to the message.
func (a *Adapter) Update(ctx context.Context, ref chat.MessageRef, m chat.Outgoing) error {
	if !isSnowflake(ref.Thread.Channel) || !isSnowflake(ref.MessageID) {
		return errors.New("discord: update: the message reference is incomplete")
	}
	chunks := splitMessage(toDiscord(m.Text), maxContent)
	if len(chunks) == 0 {
		return errors.New("discord: update: the message is empty")
	}
	if err := a.edit(ctx, ref, chunks[0], nil); err != nil {
		return err
	}
	for i, text := range chunks[1:] {
		replyTo := ""
		if i == 0 {
			replyTo = ref.MessageID
		}
		if _, err := a.send(ctx, ref.Thread.Channel, replyTo, false, text, nil); err != nil {
			return fmt.Errorf("discord: update message (part %d of %d): %w", i+2, len(chunks), err)
		}
	}
	return nil
}

// AskApproval posts a message with one button per option: the title as a
// heading, the text below it, then the buttons. Without options it offers
// Approve and Deny. The approval ID and the option travel in each button's
// custom_id, so a click comes back as a chat.Action carrying them.
func (a *Adapter) AskApproval(ctx context.Context, t chat.Thread, ap chat.Approval) (chat.MessageRef, error) {
	rows, err := approvalButtons(ap)
	if err != nil {
		return chat.MessageRef{}, err
	}
	if t.ThreadID != "" && !isSnowflake(t.ThreadID) {
		return chat.MessageRef{}, fmt.Errorf("discord: ask approval: %q is not a message ID", t.ThreadID)
	}
	channel, err := a.channelFor(ctx, t.Channel)
	if err != nil {
		return chat.MessageRef{}, err
	}
	id, err := a.send(ctx, channel, t.ThreadID, true, approvalBody(ap), &rows)
	if err != nil {
		return chat.MessageRef{}, fmt.Errorf("discord: ask approval: %w", err)
	}
	return chat.MessageRef{
		Thread:    chat.Thread{Surface: Surface, Channel: channel, ThreadID: t.ThreadID},
		MessageID: id,
	}, nil
}

// ResolveApproval replaces the buttons of an approval message with the
// outcome, shown as a line of small text under it: "Approved by ana". The
// outcome is Markdown; an empty outcome only removes the buttons.
func (a *Adapter) ResolveApproval(ctx context.Context, ref chat.MessageRef, ap chat.Approval, outcome string) error {
	if !isSnowflake(ref.Thread.Channel) || !isSnowflake(ref.MessageID) {
		return errors.New("discord: resolve approval: the message reference is incomplete")
	}
	text := approvalBody(ap)
	if line := oneLine(toDiscord(outcome)); line != "" {
		// "-# " starts a line of subtext.
		text += "\n-# " + truncate(line, outcomeReserve-len("\n-# "))
	}
	return a.edit(ctx, ref, text, &[]component{})
}

// send posts one message and returns its ID. replyTo makes it a reply; ping
// says whether the reply notifies the author of the message it answers.
func (a *Adapter) send(ctx context.Context, channel, replyTo string, ping bool, text string, components *[]component) (string, error) {
	body := messageBody{
		Content:         &text,
		AllowedMentions: noMentions(ping && replyTo != ""),
		Components:      components,
		// Link previews would bury a summary that lists several links.
		Flags: flagSuppressEmbeds,
	}
	if replyTo != "" {
		// fail_if_not_exists stays false: when the message was deleted
		// in the meantime Discord posts a plain message instead.
		body.MessageReference = &messageReference{MessageID: replyTo}
	}
	msg, err := a.rest.createMessage(ctx, channel, body)
	if replyTo != "" && isCode(err, codeReplyNeedsHistory) {
		// The bot lacks Read Message History in this channel, which a
		// reply needs. A plain message still gets through.
		a.log.Warn("discord: cannot reply without the Read Message History permission, posting a plain message", "channel", channel)
		body.MessageReference, body.AllowedMentions = nil, noMentions(false)
		msg, err = a.rest.createMessage(ctx, channel, body)
	}
	if err != nil {
		return "", err
	}
	if body.MessageReference != nil {
		a.roots.put(msg.ID, a.root(replyTo))
	}
	return msg.ID, nil
}

// edit replaces the text of a message. components is nil to leave the
// buttons as they are, or an empty list to remove them.
func (a *Adapter) edit(ctx context.Context, ref chat.MessageRef, text string, components *[]component) error {
	err := a.rest.editMessage(ctx, ref.Thread.Channel, ref.MessageID, messageBody{
		Content:         &text,
		AllowedMentions: noMentions(false),
		Components:      components,
		Flags:           flagSuppressEmbeds,
	})
	if err != nil {
		return fmt.Errorf("discord: update message: %w", err)
	}
	return nil
}

// noMentions is the allowed_mentions of every message: nothing written in
// the text notifies anyone, so a model cannot be made to ping @everyone.
// repliedUser lets a reply notify the author of the message it answers.
func noMentions(repliedUser bool) *allowedMentions {
	return &allowedMentions{Parse: []string{}, RepliedUser: repliedUser}
}

// channelFor returns the channel to post in. "user:<id>" is turned into that
// user's DM channel; anything else must be a channel ID.
func (a *Adapter) channelFor(ctx context.Context, channel string) (string, error) {
	userID, isUser := strings.CutPrefix(channel, UserChannelPrefix)
	switch {
	case channel == "":
		return "", errors.New("discord: the thread has no channel")
	case !isUser && isSnowflake(channel):
		return channel, nil
	case !isUser || !isSnowflake(userID):
		return "", fmt.Errorf("discord: %q is neither a channel ID nor %s<user ID>", channel, UserChannelPrefix)
	}
	if dm, ok := a.dms.get(userID); ok {
		return dm, nil
	}
	ch, err := a.rest.createDM(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("discord: open a direct message with %s: %w", userID, err)
	}
	if ch.ID == "" {
		return "", fmt.Errorf("discord: open a direct message with %s: Discord returned no channel", userID)
	}
	a.dms.put(userID, ch.ID)
	return ch.ID, nil
}

// approvalBody is the text of an approval message, with and without its
// buttons: the title as a small heading and the text, cut to leave room for
// the outcome line.
func approvalBody(ap chat.Approval) string {
	title := oneLine(ap.Title)
	body := toDiscord(ap.Text)
	if title == "" && body == "" {
		title = approvalDefault
	}
	var parts []string
	if title != "" {
		parts = append(parts, "### "+escapeInline(title))
	}
	if body != "" {
		parts = append(parts, body)
	}
	text := strings.Join(parts, "\n")
	if limit := maxContent - outcomeReserve; units(text) > limit {
		// The first part of a split ends on a line and closes its code block.
		text = splitMessage(text, limit-len("\n"+ellipsis))[0] + "\n" + ellipsis
	}
	return text
}

// approvalButtons builds the action rows of an approval, five buttons a row.
func approvalButtons(ap chat.Approval) ([]component, error) {
	switch {
	case ap.ID == "":
		return nil, errors.New("discord: ask approval: the approval has no ID")
	case strings.Contains(ap.ID, ":"):
		return nil, errors.New("discord: ask approval: the approval ID contains a colon")
	}
	opts := ap.Options
	if len(opts) == 0 {
		opts = defaultOptions
	}
	if len(opts) > maxRows*maxRowButtons {
		return nil, fmt.Errorf("discord: ask approval: %d options, Discord allows %d buttons", len(opts), maxRows*maxRowButtons)
	}

	seen := make(map[string]bool, len(opts))
	var rows []component
	for i, o := range opts {
		customID := customIDPrefix + ap.ID + ":" + o.Value
		switch {
		case o.Value == "":
			return nil, errors.New("discord: ask approval: an option has no value")
		case seen[o.Value]:
			return nil, fmt.Errorf("discord: ask approval: option %q is listed twice", o.Value)
		case units(customID) > maxCustomID:
			return nil, fmt.Errorf("discord: ask approval: the approval ID and option value %q are longer than %d characters together",
				truncate(o.Value, 40), maxCustomID-len(customIDPrefix)-1)
		}
		seen[o.Value] = true

		label := strings.TrimSpace(o.Label)
		if label == "" {
			label = o.Value
		}
		// Discord's "primary" is its brand colour. Green and red are how
		// it shows a confirmation and its refusal.
		style := styleSecondary
		switch o.Style {
		case "primary":
			style = styleSuccess
		case "danger":
			style = styleDanger
		}
		if i%maxRowButtons == 0 {
			rows = append(rows, component{Type: componentActionRow})
		}
		row := &rows[len(rows)-1]
		row.Components = append(row.Components, component{
			Type: componentButton, Style: style, Label: truncate(label, maxLabel), CustomID: customID,
		})
	}
	return rows, nil
}

// parseCustomID reads the approval ID and the option value out of the
// custom_id of a clicked button. ok is false for a button kōjō did not make.
func parseCustomID(customID string) (approvalID, value string, ok bool) {
	rest, ok := strings.CutPrefix(customID, customIDPrefix)
	if !ok {
		return "", "", false
	}
	approvalID, value, ok = strings.Cut(rest, ":")
	if !ok || approvalID == "" || value == "" {
		return "", "", false
	}
	return approvalID, value, true
}

// isSnowflake reports whether s looks like a Discord ID: digits only.
func isSnowflake(s string) bool {
	if s == "" || len(s) > 20 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
