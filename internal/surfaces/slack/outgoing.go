package slack

import (
	"context"
	"errors"
	"fmt"
	"strings"

	slackapi "github.com/slack-go/slack"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// approvalBlockPrefix starts the block_id of the buttons block; the rest
	// is the approval ID.
	approvalBlockPrefix = "kojo:approval:"
	// optionActionPrefix starts the action_id of a button; the rest is the
	// option's value.
	optionActionPrefix = "kojo:option:"

	maxBlockID      = 255
	maxActionID     = 255
	maxButtonValue  = 2000
	maxButtons      = 25
	approvalDefault = "Approval needed"
)

// defaultOptions are the buttons of an approval that names none.
var defaultOptions = []chat.Option{
	{Value: "approve", Label: "Approve", Style: "primary"},
	{Value: "deny", Label: "Deny", Style: "danger"},
}

// Post sends a message to a thread. The Markdown text is converted to mrkdwn.
// A text too long for one message continues in further messages of the same
// thread (under the first message when t names no thread); the returned ref
// is the first message.
//
// t.Channel is a channel ID, or a user ID (U…) to send a direct message.
func (a *Adapter) Post(ctx context.Context, t chat.Thread, m chat.Outgoing) (chat.MessageRef, error) {
	messages := groupSections(splitMrkdwn(toMrkdwn(m.Text), maxSectionText))
	if len(messages) == 0 {
		return chat.MessageRef{}, errors.New("slack: post: the message is empty")
	}
	channel, err := a.channelFor(ctx, t.Channel)
	if err != nil {
		return chat.MessageRef{}, err
	}

	var first chat.MessageRef
	threadTS := t.ThreadID
	for i, sections := range messages {
		ch, ts, err := a.send(ctx, channel, threadTS, sections, sectionBlocks(sections))
		if err != nil {
			return first, fmt.Errorf("slack: post message (part %d of %d): %w", i+1, len(messages), err)
		}
		if i == 0 {
			first = chat.MessageRef{
				Thread:    chat.Thread{Surface: Surface, Channel: ch, ThreadID: t.ThreadID},
				MessageID: ts,
			}
			channel = ch
			if threadTS == "" {
				threadTS = ts
			}
		}
	}
	return first, nil
}

// Update replaces a posted message. A text too long for one message keeps
// its first part in the message and posts the rest as replies in the thread.
func (a *Adapter) Update(ctx context.Context, ref chat.MessageRef, m chat.Outgoing) error {
	if ref.Thread.Channel == "" || ref.MessageID == "" {
		return errors.New("slack: update: the message reference is incomplete")
	}
	messages := groupSections(splitMrkdwn(toMrkdwn(m.Text), maxSectionText))
	if len(messages) == 0 {
		return errors.New("slack: update: the message is empty")
	}
	if err := a.update(ctx, ref, messages[0], sectionBlocks(messages[0])); err != nil {
		return err
	}
	threadTS := ref.Thread.ThreadID
	if threadTS == "" {
		threadTS = ref.MessageID
	}
	for i, sections := range messages[1:] {
		if _, _, err := a.send(ctx, ref.Thread.Channel, threadTS, sections, sectionBlocks(sections)); err != nil {
			return fmt.Errorf("slack: update message (part %d of %d): %w", i+2, len(messages), err)
		}
	}
	return nil
}

// AskApproval posts a message with one button per option: the title as a
// header, the text below it, then the buttons. Without options it offers
// Approve and Deny. The approval ID travels in the block_id of the buttons,
// so a click comes back as a chat.Action carrying it.
func (a *Adapter) AskApproval(ctx context.Context, t chat.Thread, ap chat.Approval) (chat.MessageRef, error) {
	buttons, err := approvalButtons(ap)
	if err != nil {
		return chat.MessageRef{}, err
	}
	channel, err := a.channelFor(ctx, t.Channel)
	if err != nil {
		return chat.MessageRef{}, err
	}
	sections, blocks := approvalBody(ap)
	blocks = append(blocks, buttons)

	ch, ts, err := a.send(ctx, channel, t.ThreadID, sections, blocks)
	if err != nil {
		return chat.MessageRef{}, fmt.Errorf("slack: ask approval: %w", err)
	}
	return chat.MessageRef{
		Thread:    chat.Thread{Surface: Surface, Channel: ch, ThreadID: t.ThreadID},
		MessageID: ts,
	}, nil
}

// ResolveApproval replaces the buttons of an approval message with the
// outcome, shown as a context line: "Approved by @ana". The outcome is
// Markdown; an empty outcome only removes the buttons.
func (a *Adapter) ResolveApproval(ctx context.Context, ref chat.MessageRef, ap chat.Approval, outcome string) error {
	if ref.Thread.Channel == "" || ref.MessageID == "" {
		return errors.New("slack: resolve approval: the message reference is incomplete")
	}
	sections, blocks := approvalBody(ap)
	if line := strings.TrimSpace(toMrkdwn(outcome)); line != "" {
		line = truncate(line, maxContextText)
		blocks = append(blocks, slackapi.NewContextBlock("",
			slackapi.NewTextBlockObject(slackapi.MarkdownType, line, false, false)))
		sections = append(sections, line)
	}
	return a.update(ctx, ref, sections, blocks)
}

// send posts one message: blocks, plus the same content as plain text for
// notifications and clients that show no blocks.
func (a *Adapter) send(ctx context.Context, channel, threadTS string, text []string, blocks []slackapi.Block) (ch, ts string, err error) {
	opts := []slackapi.MsgOption{
		slackapi.MsgOptionText(fallbackText(text), false),
		slackapi.MsgOptionBlocks(blocks...),
	}
	if threadTS != "" {
		opts = append(opts, slackapi.MsgOptionTS(threadTS))
	}
	return a.api.PostMessageContext(ctx, channel, opts...)
}

// update replaces the text and blocks of one message.
func (a *Adapter) update(ctx context.Context, ref chat.MessageRef, text []string, blocks []slackapi.Block) error {
	_, _, _, err := a.api.UpdateMessageContext(ctx, ref.Thread.Channel, ref.MessageID,
		slackapi.MsgOptionText(fallbackText(text), false),
		slackapi.MsgOptionBlocks(blocks...),
	)
	if err != nil {
		return fmt.Errorf("slack: update message: %w", err)
	}
	return nil
}

// channelFor returns the conversation to post in. A user ID is turned into
// the user's DM channel with conversations.open; anything else is used as is.
func (a *Adapter) channelFor(ctx context.Context, channel string) (string, error) {
	if channel == "" {
		return "", errors.New("slack: the thread has no channel")
	}
	if !strings.HasPrefix(channel, "U") && !strings.HasPrefix(channel, "W") {
		return channel, nil
	}
	if dm, ok := a.dms.get(channel); ok {
		return dm, nil
	}
	conv, _, _, err := a.api.OpenConversationContext(ctx, &slackapi.OpenConversationParameters{Users: []string{channel}})
	if err != nil {
		return "", fmt.Errorf("slack: open a direct message with %s: %w", channel, err)
	}
	if conv == nil || conv.ID == "" {
		return "", fmt.Errorf("slack: open a direct message with %s: Slack returned no channel", channel)
	}
	a.dms.put(channel, conv.ID)
	return conv.ID, nil
}

// approvalBody builds the blocks an approval message has with and without
// its buttons: the header and the text. It also returns the same content as
// lines of mrkdwn, for the fallback text.
func approvalBody(ap chat.Approval) (text []string, blocks []slackapi.Block) {
	title := strings.TrimSpace(ap.Title)
	body := splitMrkdwn(toMrkdwn(ap.Text), maxSectionText)
	if len(body) > maxSections {
		body = body[:maxSections]
		body[maxSections-1] = truncate(body[maxSections-1], maxSectionText-2) + "\n" + ellipsis
	}
	if title == "" && len(body) == 0 {
		title = approvalDefault
	}
	if title != "" {
		// A header is plain text: no mrkdwn, no escaping.
		blocks = append(blocks, slackapi.NewHeaderBlock(
			slackapi.NewTextBlockObject(slackapi.PlainTextType, truncate(title, maxHeaderText), true, false)))
		text = append(text, "*"+escapeText(title)+"*")
	}
	blocks = append(blocks, sectionBlocks(body)...)
	return append(text, body...), blocks
}

// approvalButtons builds the actions block of an approval.
func approvalButtons(ap chat.Approval) (*slackapi.ActionBlock, error) {
	if ap.ID == "" {
		return nil, errors.New("slack: ask approval: the approval has no ID")
	}
	blockID := approvalBlockPrefix + ap.ID
	if len(blockID) > maxBlockID {
		return nil, fmt.Errorf("slack: ask approval: the approval ID is longer than %d bytes", maxBlockID-len(approvalBlockPrefix))
	}
	opts := ap.Options
	if len(opts) == 0 {
		opts = defaultOptions
	}
	if len(opts) > maxButtons {
		return nil, fmt.Errorf("slack: ask approval: %d options, Slack allows %d buttons", len(opts), maxButtons)
	}

	seen := make(map[string]bool, len(opts))
	elements := make([]slackapi.BlockElement, 0, len(opts))
	for _, o := range opts {
		switch {
		case o.Value == "":
			return nil, errors.New("slack: ask approval: an option has no value")
		case seen[o.Value]:
			return nil, fmt.Errorf("slack: ask approval: option %q is listed twice", o.Value)
		case len(optionActionPrefix+o.Value) > maxActionID || len(o.Value) > maxButtonValue:
			return nil, fmt.Errorf("slack: ask approval: option value %q is too long", truncate(o.Value, 40))
		}
		seen[o.Value] = true

		label := strings.TrimSpace(o.Label)
		if label == "" {
			label = o.Value
		}
		button := slackapi.NewButtonBlockElement(optionActionPrefix+o.Value, o.Value,
			slackapi.NewTextBlockObject(slackapi.PlainTextType, truncate(label, maxButtonText), true, false))
		switch o.Style {
		case "primary":
			button.WithStyle(slackapi.StylePrimary)
		case "danger":
			button.WithStyle(slackapi.StyleDanger)
		}
		elements = append(elements, button)
	}
	return slackapi.NewActionBlock(blockID, elements...), nil
}

// sectionBlocks wraps each text in a section block.
func sectionBlocks(texts []string) []slackapi.Block {
	blocks := make([]slackapi.Block, 0, len(texts))
	for _, t := range texts {
		blocks = append(blocks, slackapi.NewSectionBlock(
			slackapi.NewTextBlockObject(slackapi.MarkdownType, t, false, false), nil, nil))
	}
	return blocks
}

// groupSections spreads section texts over messages, maxSections apiece.
func groupSections(sections []string) [][]string {
	var messages [][]string
	for len(sections) > maxSections {
		messages = append(messages, sections[:maxSections])
		sections = sections[maxSections:]
	}
	if len(sections) > 0 {
		messages = append(messages, sections)
	}
	return messages
}

// fallbackText is the top-level text of a message that has blocks.
func fallbackText(parts []string) string {
	return truncate(strings.Join(parts, "\n"), maxFallback)
}
