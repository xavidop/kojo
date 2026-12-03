package jira

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// payload is a webhook delivery: "Every callback contains the webhookEvent
// ID, timestamp", and issue events carry the user who caused them, the
// issue and, for jira:issue_updated, the changelog.
type payload struct {
	WebhookEvent string   `json:"webhookEvent"`
	Timestamp    int64    `json:"timestamp"`
	User         *account `json:"user"`
	Issue        *struct {
		ID     string `json:"id"`
		Key    string `json:"key"`
		Fields struct {
			Labels   []string `json:"labels"`
			Assignee *account `json:"assignee"`
		} `json:"fields"`
	} `json:"issue"`
	Changelog *struct {
		ID    json.Number `json:"id"`
		Items []struct {
			Field      string  `json:"field"`
			FieldID    string  `json:"fieldId"`
			From       *string `json:"from"`
			To         *string `json:"to"`
			FromString *string `json:"fromString"`
			ToString   *string `json:"toString"`
		} `json:"items"`
	} `json:"changelog"`
	Comment *struct {
		ID     string   `json:"id"`
		Body   richText `json:"body"`
		Author *account `json:"author"`
	} `json:"comment"`
}

// ParseWebhook implements tracker.Tracker. It verifies X-Hub-Signature,
// "method=signature" with the HMAC of the raw body under the webhook's
// secret, and turns an issue assigned to kōjō's account, a configured label
// added to an issue, or a comment that mentions kōjō into an event.
// Deliveries without a valid signature are refused: a webhook without a
// secret is not signed at all.
func (t *Tracker) ParseWebhook(r *http.Request, body []byte) (*tracker.Delivery, error) {
	method, sig, _ := strings.Cut(r.Header.Get("X-Hub-Signature"), "=")
	if method != "sha256" || !tracker.ValidHMAC(t.cfg.WebhookSecret, body, sig) {
		return nil, tracker.ErrBadSignature
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("jira: %w", err)
	}
	if p.Issue == nil || (p.Issue.ID == "" && p.Issue.Key == "") {
		return nil, tracker.ErrIgnored
	}
	me, err := t.self(r.Context())
	if err != nil {
		return nil, err
	}
	// The identifier is the same across retries of one delivery.
	delivery := r.Header.Get("X-Atlassian-Webhook-Identifier")
	key := func(fallback string) string {
		if delivery != "" {
			return "delivery:" + delivery
		}
		return fallback
	}
	id := firstNonEmpty(p.Issue.ID, p.Issue.Key)
	var ev *tracker.Event
	switch p.WebhookEvent {
	case "jira:issue_created":
		if p.User != nil && p.User.AccountID == me.AccountID {
			return nil, tracker.ErrIgnored
		}
		if a := p.Issue.Fields.Assignee; a != nil && a.AccountID == me.AccountID {
			ev = &tracker.Event{Kind: tracker.EventAssigned, TicketID: id, Actor: t.person(p.User), DeliveryID: key("issue:" + id + ":created")}
		} else if l := t.trigger(p.Issue.Fields.Labels, nil); l != "" {
			ev = &tracker.Event{Kind: tracker.EventLabeled, TicketID: id, Actor: t.person(p.User), Label: l, DeliveryID: key("issue:" + id + ":created")}
		}
	case "jira:issue_updated":
		if p.Changelog == nil || (p.User != nil && p.User.AccountID == me.AccountID) {
			return nil, tracker.ErrIgnored
		}
		change := "issue:" + id + ":change:" + p.Changelog.ID.String()
		for _, it := range p.Changelog.Items {
			switch {
			case (it.FieldID == "assignee" || it.Field == "assignee") && it.To != nil && *it.To == me.AccountID:
				ev = &tracker.Event{Kind: tracker.EventAssigned, TicketID: id, Actor: t.person(p.User), DeliveryID: key(change)}
			case ev == nil && (it.FieldID == "labels" || it.Field == "labels"):
				if l := t.trigger(strings.Fields(deref(it.ToString)), strings.Fields(deref(it.FromString))); l != "" {
					ev = &tracker.Event{Kind: tracker.EventLabeled, TicketID: id, Actor: t.person(p.User), Label: l, DeliveryID: key(change)}
				}
			}
		}
	case "comment_created":
		c := p.Comment
		if c == nil || c.Author == nil || c.Author.AccountID == me.AccountID || !c.Body.mentions(me.AccountID) {
			return nil, tracker.ErrIgnored
		}
		u := ""
		if p.Issue.Key != "" {
			u = t.browse(p.Issue.Key) + "?focusedCommentId=" + c.ID
		}
		ev = &tracker.Event{Kind: tracker.EventMentioned, TicketID: id, Actor: t.person(c.Author), CommentID: c.ID,
			Text: c.Body.String(), URL: u, DeliveryID: key("comment:" + c.ID)}
	}
	if ev == nil {
		return nil, tracker.ErrIgnored
	}
	return &tracker.Delivery{Events: []tracker.Event{*ev}}, nil
}

// trigger returns the first configured label that is in now and not in
// before.
func (t *Tracker) trigger(now, before []string) string {
	for _, l := range now {
		if slices.Contains(before, l) {
			continue
		}
		if slices.ContainsFunc(t.cfg.Labels, func(c string) bool { return strings.EqualFold(c, l) }) {
			return l
		}
	}
	return ""
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
