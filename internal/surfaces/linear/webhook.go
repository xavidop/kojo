package linear

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// maxWebhookAge is how far a delivery's webhookTimestamp may be from now.
// Linear: "We recommend that you verify it's within a minute of the time
// your system sees it to guard against replay attacks."
const maxWebhookAge = time.Minute

// payload is a data change event: "action", "type", "actor", "data",
// "updatedFrom", "url", "organizationId" and "webhookTimestamp" are present
// on all of them.
type payload struct {
	Action string `json:"action"`
	Type   string `json:"type"`
	Actor  *struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"actor"`
	Data json.RawMessage `json:"data"`
	// UpdatedFrom holds the previous values of the properties an update
	// changed: a key that is present (even null) was changed.
	UpdatedFrom      map[string]json.RawMessage `json:"updatedFrom"`
	URL              string                     `json:"url"`
	OrganizationID   string                     `json:"organizationId"`
	WebhookTimestamp float64                    `json:"webhookTimestamp"`
}

type issueData struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier"`
	AssigneeID string `json:"assigneeId"`
	Labels     []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"labels"`
	UpdatedAt string `json:"updatedAt"`
}

type commentData struct {
	ID      string `json:"id"`
	Body    string `json:"body"`
	IssueID string `json:"issueId"`
	UserID  string `json:"userId"`
	User    *struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"user"`
}

// ParseWebhook implements tracker.Tracker. It verifies Linear-Signature
// (the hex HMAC-SHA256 of the raw body under the webhook's signing secret)
// and that the delivery is fresh, and turns an issue assigned to kōjō's
// user, a configured label added to an issue, or a comment that mentions
// kōjō into an event.
func (t *Tracker) ParseWebhook(r *http.Request, body []byte) (*tracker.Delivery, error) {
	if !tracker.ValidHMAC(t.cfg.WebhookSecret, body, r.Header.Get("Linear-Signature")) {
		return nil, tracker.ErrBadSignature
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("linear: %w", err)
	}
	// Only the timestamp in the signed body establishes freshness.
	sent := time.UnixMilli(int64(p.WebhookTimestamp))
	if p.WebhookTimestamp == 0 || math.Abs(float64(t.now().Sub(sent))) > float64(maxWebhookAge) {
		return nil, fmt.Errorf("%w: the delivery was sent at %s, more than a minute away", tracker.ErrBadSignature, sent.UTC().Format(time.RFC3339))
	}
	if p.Type != "Issue" && p.Type != "Comment" {
		return nil, tracker.ErrIgnored
	}
	me, err := t.self(r.Context())
	if err != nil {
		return nil, err
	}
	if p.OrganizationID != "" && me.Org.ID != "" && p.OrganizationID != me.Org.ID {
		// A webhook of another workspace: kōjō's API key cannot act there.
		return nil, fmt.Errorf("%w: the delivery is from another Linear workspace", tracker.ErrIgnored)
	}
	var actor tracker.Person
	if a := p.Actor; a != nil {
		if a.ID == me.ID {
			return nil, tracker.ErrIgnored // kōjō's own change
		}
		// Only a user actor carries an email; an OAuth client or an
		// integration has none, and so no role.
		email := ""
		if a.Type == "user" {
			email = a.Email
		}
		actor = t.person(a.ID, a.Name, email)
	}
	var ev *tracker.Event
	switch p.Type {
	case "Issue":
		ev, err = t.issueEvent(&p, me, actor)
	case "Comment":
		ev, err = t.commentEvent(&p, me, actor)
	}
	if err != nil {
		return nil, err
	}
	if ev == nil {
		return nil, tracker.ErrIgnored
	}
	return &tracker.Delivery{Events: []tracker.Event{*ev}}, nil
}

// issueEvent is an issue created with, or changed to, kōjō as its assignee
// or with one of the labels kojo.yaml names.
func (t *Tracker) issueEvent(p *payload, me *viewer, actor tracker.Person) (*tracker.Event, error) {
	if p.Action != "create" && p.Action != "update" {
		return nil, nil
	}
	var d issueData
	if err := json.Unmarshal(p.Data, &d); err != nil {
		return nil, fmt.Errorf("linear: issue: %w", err)
	}
	_, assigneeChanged := p.UpdatedFrom["assigneeId"]
	if d.AssigneeID == me.ID && (p.Action == "create" || assigneeChanged) {
		return &tracker.Event{Kind: tracker.EventAssigned, TicketID: d.ID, Actor: actor,
			DeliveryID: "issue:" + d.ID + ":assigned:" + d.UpdatedAt}, nil
	}
	var before []string
	if raw, ok := p.UpdatedFrom["labelIds"]; ok {
		_ = json.Unmarshal(raw, &before)
	} else if p.Action == "update" {
		return nil, nil
	}
	for _, l := range d.Labels {
		if slices.Contains(before, l.ID) || !slices.ContainsFunc(t.cfg.Labels, func(c string) bool { return strings.EqualFold(c, l.Name) }) {
			continue
		}
		return &tracker.Event{Kind: tracker.EventLabeled, TicketID: d.ID, Actor: actor, Label: l.Name,
			DeliveryID: "issue:" + d.ID + ":labeled:" + l.ID + ":" + d.UpdatedAt}, nil
	}
	return nil, nil
}

// commentEvent is a new comment on an issue that mentions kōjō's user.
func (t *Tracker) commentEvent(p *payload, me *viewer, actor tracker.Person) (*tracker.Event, error) {
	if p.Action != "create" {
		return nil, nil
	}
	var d commentData
	if err := json.Unmarshal(p.Data, &d); err != nil {
		return nil, fmt.Errorf("linear: comment: %w", err)
	}
	if d.IssueID == "" || d.UserID == me.ID || !mentions(d.Body, me) {
		return nil, nil
	}
	if u := d.User; u != nil && u.ID != "" {
		actor = t.person(u.ID, u.Name, u.Email)
	}
	return &tracker.Event{Kind: tracker.EventMentioned, TicketID: d.IssueID, Actor: actor, CommentID: d.ID,
		Text: d.Body, URL: p.URL, DeliveryID: "comment:" + d.ID}, nil
}

// mentions reports whether a comment's Markdown mentions kōjō's user: by
// its profile URL, which is how Linear writes a mention in Markdown, or as
// @name.
func mentions(body string, me *viewer) bool {
	if me.URL != "" && strings.Contains(body, strings.TrimSuffix(me.URL, "/")) {
		return true
	}
	for _, name := range []string{me.DisplayName, me.Name} {
		if name == "" {
			continue
		}
		re := regexp.MustCompile(`(?i)(^|[^\w@])@` + regexp.QuoteMeta(name) + `\b`)
		if re.MatchString(body) {
			return true
		}
	}
	return false
}
