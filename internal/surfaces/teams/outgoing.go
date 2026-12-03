package teams

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// channelSeparator joins the conversation ID and the service URL in
	// chat.Thread.Channel. Neither holds a "|".
	channelSeparator = "|"
	// maxAttempts is how often a throttled call is made in all.
	maxAttempts = 3
	// maxPause caps the pause before a retry, whatever Retry-After asks.
	maxPause = 10 * time.Second
	// maxErrorBody bounds what is read of an error answer.
	maxErrorBody = 1 << 14
	// maxAnswerBody bounds what is read of any other answer.
	maxAnswerBody = 1 << 20
)

// joinChannel builds chat.Thread.Channel for a conversation reached at a
// service URL.
func joinChannel(conversationID, serviceURL string) string {
	if serviceURL == "" {
		return conversationID
	}
	return conversationID + channelSeparator + serviceURL
}

// splitChannel reads chat.Thread.Channel: "<conversation ID>|<service URL>",
// or a conversation ID alone.
func splitChannel(channel string) (conversationID, serviceURL string) {
	if i := strings.LastIndex(channel, channelSeparator); i >= 0 {
		return strings.TrimSpace(channel[:i]), strings.TrimSpace(channel[i+1:])
	}
	return strings.TrimSpace(channel), ""
}

// isChannel reports whether a conversation ID is a channel of a team. Only
// channels have threads that a conversation ID can name.
func isChannel(conversationID string) bool {
	id, _, _ := strings.Cut(conversationID, messageIDMarker)
	return strings.HasPrefix(id, "19:") && (strings.HasSuffix(id, "@thread.tacv2") || strings.HasSuffix(id, "@thread.skype"))
}

// destination is where an activity is sent.
type destination struct {
	serviceURL   string
	conversation string
}

// under is the thread below a message of the destination, when the
// destination is a channel and not a thread already. Anywhere else messages
// simply follow each other.
func (d destination) under(messageID string) destination {
	if messageID != "" && isChannel(d.conversation) && !strings.Contains(d.conversation, messageIDMarker) {
		d.conversation += messageIDMarker + messageID
	}
	return d
}

// destination resolves a thread. The conversation ID of an incoming activity
// is used as Teams sent it. A channel's own ID with a ThreadID addresses the
// thread under that message; without one, a message starts a new post.
func (a *Adapter) destination(t chat.Thread) (destination, error) {
	conv, service := splitChannel(t.Channel)
	if conv == "" {
		return destination{}, errors.New("teams: the thread has no conversation")
	}
	if service == "" {
		service = a.serviceURL
	}
	service, err := a.trusted(service)
	if err != nil {
		return destination{}, err
	}
	return destination{serviceURL: service, conversation: conv}.under(t.ThreadID), nil
}

// Post sends a message to a thread. The Markdown text is prepared for Teams.
// A text too long for one message continues in further messages of the same
// thread (under the first message when that one started a post in a
// channel); the returned ref is the first message.
//
// t.Channel is the Channel of an incoming message's thread, or the ID of a
// conversation the bot is in, such as a channel's 19:…@thread.tacv2.
func (a *Adapter) Post(ctx context.Context, t chat.Thread, m chat.Outgoing) (chat.MessageRef, error) {
	parts := splitMarkdown(toTeams(m.Text, a.extended), maxMessageText)
	if len(parts) == 0 {
		return chat.MessageRef{}, errors.New("teams: post: the message is empty")
	}
	dst, err := a.destination(t)
	if err != nil {
		return chat.MessageRef{}, err
	}

	var first chat.MessageRef
	for i, part := range parts {
		id, err := a.send(ctx, dst, a.textActivity(part))
		if err != nil {
			return first, fmt.Errorf("teams: post message (part %d of %d): %w", i+1, len(parts), err)
		}
		if i == 0 {
			first = chat.MessageRef{Thread: chat.Thread{Surface: Surface, Channel: t.Channel, ThreadID: t.ThreadID}, MessageID: id}
			dst = dst.under(id)
		}
	}
	return first, nil
}

// Update replaces a posted message. A text too long for one message keeps
// its first part in the message and posts the rest after it.
func (a *Adapter) Update(ctx context.Context, ref chat.MessageRef, m chat.Outgoing) error {
	if ref.MessageID == "" {
		return errors.New("teams: update: the message reference is incomplete")
	}
	parts := splitMarkdown(toTeams(m.Text, a.extended), maxMessageText)
	if len(parts) == 0 {
		return errors.New("teams: update: the message is empty")
	}
	dst, err := a.destination(ref.Thread)
	if err != nil {
		return err
	}
	if err := a.replace(ctx, dst, ref.MessageID, a.textActivity(parts[0])); err != nil {
		return fmt.Errorf("teams: update message: %w", err)
	}
	dst = dst.under(ref.MessageID)
	for i, part := range parts[1:] {
		if _, err := a.send(ctx, dst, a.textActivity(part)); err != nil {
			return fmt.Errorf("teams: update message (part %d of %d): %w", i+2, len(parts), err)
		}
	}
	return nil
}

// AskApproval posts an Adaptive Card with one button per option: the title,
// the text below it, then the buttons. Without options it offers Approve and
// Deny. The approval ID travels in the data of each button, so a click comes
// back as a chat.Action carrying it.
func (a *Adapter) AskApproval(ctx context.Context, t chat.Thread, ap chat.Approval) (chat.MessageRef, error) {
	card, err := approvalCard(ap, true, "")
	if err != nil {
		return chat.MessageRef{}, err
	}
	dst, err := a.destination(t)
	if err != nil {
		return chat.MessageRef{}, err
	}
	id, err := a.send(ctx, dst, cardActivity(ap, card))
	if err != nil {
		return chat.MessageRef{}, fmt.Errorf("teams: ask approval: %w", err)
	}
	return chat.MessageRef{Thread: chat.Thread{Surface: Surface, Channel: t.Channel, ThreadID: t.ThreadID}, MessageID: id}, nil
}

// ResolveApproval replaces the card of an approval with one that has no
// buttons and shows the outcome under the text: "Approved by Ana". The
// outcome is Markdown; an empty outcome only removes the buttons.
func (a *Adapter) ResolveApproval(ctx context.Context, ref chat.MessageRef, ap chat.Approval, outcome string) error {
	if ref.MessageID == "" {
		return errors.New("teams: resolve approval: the message reference is incomplete")
	}
	card, err := approvalCard(ap, false, outcome)
	if err != nil {
		return err
	}
	dst, err := a.destination(ref.Thread)
	if err != nil {
		return err
	}
	if err := a.replace(ctx, dst, ref.MessageID, cardActivity(ap, card)); err != nil {
		return fmt.Errorf("teams: resolve approval: %w", err)
	}
	return nil
}

// textActivity is a message activity with Markdown text.
func (a *Adapter) textActivity(text string) activity {
	format := FormatMarkdown
	if a.extended {
		format = FormatExtended
	}
	return activity{Type: typeMessage, Text: text, TextFormat: format}
}

// cardActivity is a message activity that carries one Adaptive Card. It has
// no text: Teams splits an activity with both into two messages and then
// returns no ID to update the card by.
func cardActivity(ap chat.Approval, card map[string]any) activity {
	summary := strings.TrimSpace(ap.Title)
	if summary == "" {
		summary = approvalDefault
	}
	return activity{
		Type:        typeMessage,
		Summary:     truncate(summary, maxSummary),
		Attachments: []attachment{{ContentType: contentTypeCard, Content: card}},
	}
}

// send posts an activity to a conversation and returns its ID.
func (a *Adapter) send(ctx context.Context, dst destination, act activity) (string, error) {
	var out resourceResponse
	path := "/v3/conversations/" + url.PathEscape(dst.conversation) + "/activities"
	if err := a.call(ctx, http.MethodPost, dst.serviceURL, path, act, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("the Bot Connector returned no activity ID")
	}
	return out.ID, nil
}

// replace updates an activity in place.
func (a *Adapter) replace(ctx context.Context, dst destination, activityID string, act activity) error {
	act.ID = activityID
	path := "/v3/conversations/" + url.PathEscape(dst.conversation) + "/activities/" + url.PathEscape(activityID)
	return a.call(ctx, http.MethodPut, dst.serviceURL, path, act, nil)
}

// apiError is an error answer of the Bot Connector.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	s := strconv.Itoa(e.Status) + " " + http.StatusText(e.Status)
	if e.Code != "" {
		s += ": " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// call makes one Bot Connector request with the bot's token. The token only
// goes to a trusted service URL. A call the service throttles or could not
// serve for a moment (429, 412, 502, 504) is tried again with a growing
// pause, and a refused token (401) is replaced once.
func (a *Adapter) call(ctx context.Context, method, serviceURL, path string, in, out any) error {
	base, err := a.trusted(serviceURL)
	if err != nil {
		return err
	}
	var payload []byte
	if in != nil {
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}

	renewed := false
	for attempt := 1; ; attempt++ {
		token, err := a.token(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if in != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		resp, err := a.http.Do(req)
		if err != nil {
			// *url.Error names the URL and the cause, never a header.
			return err
		}
		retryAfter, apiErr := readAnswer(resp, out)
		if apiErr == nil {
			return nil
		}
		status := 0
		if e, ok := errors.AsType[*apiError](apiErr); ok {
			status = e.Status
		}
		switch {
		case status == http.StatusUnauthorized && !renewed:
			renewed = true
			a.dropToken(token)
			attempt--
			continue
		case attempt < maxAttempts && (status == http.StatusTooManyRequests || status == http.StatusPreconditionFailed ||
			status == http.StatusBadGateway || status == http.StatusGatewayTimeout):
			if err := sleep(ctx, a.backoff(attempt, retryAfter)); err != nil {
				return apiErr
			}
			continue
		}
		return apiErr
	}
}

// readAnswer consumes a response. It decodes a successful one into out and
// turns any other into an apiError, with the pause a Retry-After header asks
// for.
func readAnswer(resp *http.Response, out any) (retryAfter time.Duration, err error) {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswerBody))
			return 0, nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBody))
		if err != nil {
			return 0, err
		}
		if err := json.Unmarshal(body, out); err != nil {
			return 0, fmt.Errorf("the Bot Connector's answer is not JSON (%s)", resp.Status)
		}
		return 0, nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	e := &apiError{Status: resp.StatusCode}
	var doc struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &doc) == nil {
		e.Code = doc.Error.Code
		e.Message = truncate(firstNonEmpty(doc.Error.Message, doc.Message), 300)
	}
	if s, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && s > 0 {
		retryAfter = time.Duration(s) * time.Second
	}
	return retryAfter, e
}

// backoff is the pause before attempt+1: the delay doubles with each attempt
// and is spread by up to a half, or it is what the service asked for, within
// a limit.
func (a *Adapter) backoff(attempt int, retryAfter time.Duration) time.Duration {
	d := a.retryDelay << (attempt - 1)
	if d > 0 {
		d += rand.N(d/2 + 1)
	}
	if retryAfter > d {
		d = retryAfter
	}
	return min(d, a.maxPause)
}

// sleep waits for d unless ctx ends first.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
