package mattermost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const approvalDefault = "Approval needed"

// defaultOptions are the buttons of an approval that names none.
var defaultOptions = []chat.Option{
	{Value: "approve", Label: "Approve", Style: "primary"},
	{Value: "deny", Label: "Deny", Style: "danger"},
}

// attachment is a message attachment: the box an approval is shown in.
type attachment struct {
	Fallback string   `json:"fallback,omitempty"`
	Title    string   `json:"title,omitempty"`
	Text     string   `json:"text,omitempty"`
	Actions  []action `json:"actions,omitempty"`
}

// action is a button of an attachment.
type action struct {
	// ID may only hold letters and digits.
	ID   string `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
	// Style is default, primary, success, good, warning or danger.
	Style       string      `json:"style,omitempty"`
	Integration integration `json:"integration"`
}

// integration is what the server does on a click: it posts the context to
// the URL. The server never shows either to a client.
type integration struct {
	URL     string            `json:"url"`
	Context map[string]string `json:"context"`
}

// Post sends a message to a thread. Mattermost renders the Markdown itself.
// A text too long for one post continues in further posts of the same
// thread (under the first post when t names no thread); the returned ref is
// the first post.
//
// t.Channel is a channel ID. For a message nobody asked for, such as a
// schedule's notification, it may also be team/channel by name
// (engineering/builds), a channel name alone when it exists in exactly one
// of the bot's teams, or @username for a direct message.
func (a *Adapter) Post(ctx context.Context, t chat.Thread, m chat.Outgoing) (chat.MessageRef, error) {
	parts := splitMarkdown(toMattermost(m.Text), maxPostRunes)
	if len(parts) == 0 {
		return chat.MessageRef{}, errors.New("mattermost: post: the message is empty")
	}
	channelID, err := a.channelFor(ctx, t.Channel)
	if err != nil {
		return chat.MessageRef{}, err
	}

	var first chat.MessageRef
	root := t.ThreadID
	for i, part := range parts {
		p, err := a.createPost(ctx, post{ChannelID: channelID, RootID: root, Message: part})
		if err != nil {
			return first, fmt.Errorf("mattermost: post message (part %d of %d): %w", i+1, len(parts), err)
		}
		if i == 0 {
			first = chat.MessageRef{
				Thread:    chat.Thread{Surface: Surface, Channel: channelID, ThreadID: t.ThreadID},
				MessageID: p.ID,
			}
			if root == "" {
				root = p.ID
			}
		}
	}
	return first, nil
}

// Update replaces the text of a posted message. A text too long for one
// post keeps its first part in the message and posts the rest as replies in
// the thread.
func (a *Adapter) Update(ctx context.Context, ref chat.MessageRef, m chat.Outgoing) error {
	if ref.Thread.Channel == "" || ref.MessageID == "" {
		return errors.New("mattermost: update: the message reference is incomplete")
	}
	parts := splitMarkdown(toMattermost(m.Text), maxPostRunes)
	if len(parts) == 0 {
		return errors.New("mattermost: update: the message is empty")
	}
	if err := a.patchPost(ctx, ref.MessageID, postPatch{Message: &parts[0]}); err != nil {
		return fmt.Errorf("mattermost: update message: %w", err)
	}
	root := ref.Thread.ThreadID
	if root == "" {
		root = ref.MessageID
	}
	for i, part := range parts[1:] {
		if _, err := a.createPost(ctx, post{ChannelID: ref.Thread.Channel, RootID: root, Message: part}); err != nil {
			return fmt.Errorf("mattermost: update message (part %d of %d): %w", i+2, len(parts), err)
		}
	}
	return nil
}

// AskApproval posts a message with one button per option: an attachment
// with the title, the text and the buttons. Without options it offers
// Approve and Deny. Each button's context names the approval and the option
// and is signed (see sign); a click comes back to /mattermost/actions.
func (a *Adapter) AskApproval(ctx context.Context, t chat.Thread, ap chat.Approval) (chat.MessageRef, error) {
	if ap.ID == "" {
		return chat.MessageRef{}, errors.New("mattermost: ask approval: the approval has no ID")
	}
	opts := ap.Options
	if len(opts) == 0 {
		opts = defaultOptions
	}
	if len(opts) > maxOptions {
		return chat.MessageRef{}, fmt.Errorf("mattermost: ask approval: %d options, at most %d fit", len(opts), maxOptions)
	}
	channelID, err := a.channelFor(ctx, t.Channel)
	if err != nil {
		return chat.MessageRef{}, err
	}

	box := approvalBox(ap)
	seen := make(map[string]bool, len(opts))
	for i, o := range opts {
		switch {
		case o.Value == "":
			return chat.MessageRef{}, errors.New("mattermost: ask approval: an option has no value")
		case seen[o.Value]:
			return chat.MessageRef{}, fmt.Errorf("mattermost: ask approval: option %q is listed twice", o.Value)
		}
		seen[o.Value] = true

		label := strings.TrimSpace(o.Label)
		if label == "" {
			label = o.Value
		}
		style := "default"
		if o.Style == "primary" || o.Style == "danger" {
			style = o.Style
		}
		box.Actions = append(box.Actions, action{
			ID:    "option" + strconv.Itoa(i),
			Type:  "button",
			Name:  truncate(label, maxButtonRunes),
			Style: style,
			Integration: integration{URL: a.actionURL, Context: map[string]string{
				ctxApproval:  ap.ID,
				ctxValue:     o.Value,
				ctxThread:    t.ThreadID,
				ctxSignature: a.sign(channelID, t.ThreadID, ap.ID, o.Value),
			}},
		})
	}

	p, err := a.createPost(ctx, post{
		ChannelID: channelID,
		RootID:    t.ThreadID,
		Props:     map[string]any{"attachments": []attachment{box}},
	})
	if err != nil {
		return chat.MessageRef{}, fmt.Errorf("mattermost: ask approval: %w", err)
	}
	return chat.MessageRef{
		Thread:    chat.Thread{Surface: Surface, Channel: channelID, ThreadID: t.ThreadID},
		MessageID: p.ID,
	}, nil
}

// ResolveApproval replaces the buttons of an approval message with the
// outcome, as a last paragraph: "Approved by Ana". The outcome is Markdown;
// an empty outcome only removes the buttons.
//
// When it is called while the click that decided the approval is still
// being answered, which is what the engine does, the resolved message
// travels in the answer to the click and the Mattermost server applies it.
// Otherwise the post is edited through the API, which a server that limits
// how long a post may be edited (ServiceSettings.PostEditTimeLimit) refuses
// once that time has passed.
func (a *Adapter) ResolveApproval(ctx context.Context, ref chat.MessageRef, ap chat.Approval, outcome string) error {
	if ref.MessageID == "" {
		return errors.New("mattermost: resolve approval: the message reference is incomplete")
	}
	box := approvalBox(ap)
	if line := strings.TrimSpace(toMattermost(outcome)); line != "" {
		line = truncate(line, maxAttachmentRunes/4)
		if box.Text == "" {
			box.Text = line
		} else {
			box.Text += "\n\n" + line
		}
	}
	props := map[string]any{"attachments": []attachment{box}}
	if a.offerUpdate(ref.MessageID, post{Props: props}) {
		return nil
	}
	if err := a.patchPost(ctx, ref.MessageID, postPatch{Props: props}); err != nil {
		return fmt.Errorf("mattermost: resolve approval: %w", err)
	}
	return nil
}

// approvalBox builds the attachment an approval has with and without its
// buttons: the title and the text.
func approvalBox(ap chat.Approval) attachment {
	title := strings.Join(strings.Fields(ap.Title), " ")
	text := truncate(toMattermost(ap.Text), maxAttachmentRunes)
	if title == "" && text == "" {
		title = approvalDefault
	}
	title = truncate(defuseMentions(title), maxTitleRunes)
	// The fallback is what notifications show, where nothing is rendered.
	fallback := title
	if fallback == "" {
		fallback = truncate(strings.Join(strings.Fields(text), " "), maxTitleRunes)
	}
	return attachment{Fallback: fallback, Title: title, Text: text}
}

// createPost creates a post and returns it as the server stored it.
func (a *Adapter) createPost(ctx context.Context, p post) (post, error) {
	var created post
	if err := a.call(ctx, http.MethodPost, "/posts", p, &created); err != nil {
		return post{}, err
	}
	if created.ID == "" {
		return post{}, errors.New("the server returned a post without an ID")
	}
	return created, nil
}

// patchPost changes the given fields of a post.
func (a *Adapter) patchPost(ctx context.Context, postID string, patch postPatch) error {
	return a.call(ctx, http.MethodPut, "/posts/"+url.PathEscape(postID)+"/patch", patch, nil)
}

// channelFor returns the ID of the channel to post in. An ID is used as it
// is; team/channel, a channel name and @username are looked up and the
// answer is cached.
func (a *Adapter) channelFor(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return "", errors.New("mattermost: the thread has no channel")
	case isID(name):
		return name, nil
	}
	if id, ok := a.channels.get(name); ok {
		return id, nil
	}
	var (
		id  string
		err error
	)
	if username, direct := strings.CutPrefix(name, "@"); direct {
		id, err = a.directChannel(ctx, username)
	} else {
		id, err = a.namedChannel(ctx, strings.TrimPrefix(name, "~"))
	}
	if err != nil {
		return "", err
	}
	a.channels.put(name, id)
	return id, nil
}

// directChannel returns the direct message channel between the bot and a
// user, creating it when the two have not talked yet.
func (a *Adapter) directChannel(ctx context.Context, username string) (string, error) {
	self, ok := a.self(ctx)
	if !ok {
		return "", fmt.Errorf("mattermost: open a direct message with @%s: the bot's own user ID is not known yet", username)
	}
	var u user
	if err := a.call(ctx, http.MethodGet, "/users/username/"+url.PathEscape(username), nil, &u); err != nil {
		return "", fmt.Errorf("mattermost: look up @%s: %w", username, err)
	}
	var ch channel
	if err := a.call(ctx, http.MethodPost, "/channels/direct", []string{self.userID, u.ID}, &ch); err != nil {
		return "", fmt.Errorf("mattermost: open a direct message with @%s: %w", username, err)
	}
	if ch.ID == "" {
		return "", fmt.Errorf("mattermost: open a direct message with @%s: the server returned no channel", username)
	}
	return ch.ID, nil
}

// namedChannel resolves team/channel, or a channel name alone, which must
// then exist in exactly one of the bot's teams.
func (a *Adapter) namedChannel(ctx context.Context, name string) (string, error) {
	if teamName, channelName, ok := strings.Cut(name, "/"); ok {
		var ch channel
		path := "/teams/name/" + url.PathEscape(teamName) + "/channels/name/" + url.PathEscape(strings.TrimPrefix(channelName, "~"))
		if err := a.call(ctx, http.MethodGet, path, nil, &ch); err != nil {
			return "", fmt.Errorf("mattermost: look up channel %s: %w", name, err)
		}
		return ch.ID, nil
	}

	var teams []team
	if err := a.call(ctx, http.MethodGet, "/users/me/teams", nil, &teams); err != nil {
		return "", fmt.Errorf("mattermost: list the bot's teams: %w", err)
	}
	var found []string
	var in []string
	for _, t := range teams {
		var ch channel
		err := a.call(ctx, http.MethodGet, "/teams/"+url.PathEscape(t.ID)+"/channels/name/"+url.PathEscape(name), nil, &ch)
		if e, ok := errors.AsType[*apiError](err); ok && (e.StatusCode == http.StatusNotFound || e.StatusCode == http.StatusForbidden) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("mattermost: look up channel %s in team %s: %w", name, t.Name, err)
		}
		found, in = append(found, ch.ID), append(in, t.Name)
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("mattermost: no channel named %q in the bot's teams: use a channel ID or team/channel, and add the bot to the channel", name)
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("mattermost: channel %q exists in several teams (%s): write it as team/channel", name, strings.Join(in, ", "))
	}
}

// isID reports whether s has the form of a Mattermost ID: 26 lowercase
// letters and digits.
func isID(s string) bool {
	if len(s) != 26 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
