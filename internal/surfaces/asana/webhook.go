package asana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// HookSecretHeader carries the secret of a new webhook in Asana's
// handshake; the answer must carry it back. HookSignatureHeader carries
// each later delivery's signature.
const (
	HookSecretHeader    = "X-Hook-Secret"
	HookSignatureHeader = "X-Hook-Signature"
)

// event is one compact event: "events are compact and contain only some
// basic details of the change", so a comment's text is read from the API.
type event struct {
	User     *user  `json:"user"`
	Action   string `json:"action"`
	Resource struct {
		GID             string `json:"gid"`
		ResourceType    string `json:"resource_type"`
		ResourceSubtype string `json:"resource_subtype"`
	} `json:"resource"`
	Parent *struct {
		GID          string `json:"gid"`
		ResourceType string `json:"resource_type"`
	} `json:"parent"`
	CreatedAt string `json:"created_at"`
	Change    *struct {
		Field    string `json:"field"`
		Action   string `json:"action"`
		NewValue *struct {
			GID          string `json:"gid"`
			ResourceType string `json:"resource_type"`
		} `json:"new_value"`
	} `json:"change"`
}

// ParseWebhook implements tracker.Tracker.
//
// A request with X-Hook-Secret is the handshake of a webhook being created:
// it is answered with the same header, which is what Asana needs to create
// it. The secret is not kept: Asana also returns it to whoever created the
// webhook (kojo setup asana), and kōjō verifies deliveries only with the
// secrets kojo.yaml lists. Every other request must carry X-Hook-Signature,
// the hex HMAC-SHA256 of the raw body under one of those secrets.
//
// An event is a task assigned to kōjō's user, or a comment that mentions
// it. A delivery with no events is a heartbeat.
func (t *Tracker) ParseWebhook(r *http.Request, body []byte) (*tracker.Delivery, error) {
	if secret := r.Header.Get(HookSecretHeader); secret != "" {
		reply := http.Header{}
		reply.Set(HookSecretHeader, secret)
		t.log.Info("answered an Asana webhook handshake: its deliveries are accepted once trackers.asana.webhook_secrets lists the webhook's secret")
		return &tracker.Delivery{Reply: reply}, nil
	}
	sig := r.Header.Get(HookSignatureHeader)
	valid := false
	for _, s := range t.cfg.WebhookSecrets {
		// Every secret is tried, so the time taken does not say which one
		// matched.
		if tracker.ValidHMAC(s, body, sig) {
			valid = true
		}
	}
	if !valid {
		return nil, tracker.ErrBadSignature
	}
	var p struct {
		Events []event `json:"events"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("asana: %w", err)
	}
	if len(p.Events) == 0 {
		return nil, tracker.ErrIgnored // a heartbeat
	}
	me, err := t.self(r.Context())
	if err != nil {
		return nil, err
	}
	var out []tracker.Event
	for _, e := range p.Events {
		ev, err := t.event(r.Context(), me, e)
		if err != nil {
			return nil, err
		}
		if ev != nil {
			out = append(out, *ev)
		}
	}
	if len(out) == 0 {
		return nil, tracker.ErrIgnored
	}
	return &tracker.Delivery{Events: out}, nil
}

// event turns one Asana event into kōjō's, or nil.
func (t *Tracker) event(ctx context.Context, me *user, e event) (*tracker.Event, error) {
	if e.User != nil && e.User.GID == me.GID {
		return nil, nil // kōjō's own change
	}
	switch {
	case e.Resource.ResourceType == "task" && e.Action == "changed" && e.Change != nil && e.Change.Field == "assignee":
		// "When an assignee is set on the task, ... new_value will be an
		// object with the user's id and type."
		if nv := e.Change.NewValue; nv == nil || nv.GID != me.GID {
			return nil, nil
		}
		return &tracker.Event{Kind: tracker.EventAssigned, TicketID: e.Resource.GID, Actor: t.person(e.User),
			DeliveryID: "task:" + e.Resource.GID + ":assigned:" + e.CreatedAt}, nil
	case e.Resource.ResourceType == "story" && e.Action == "added" && (e.Resource.ResourceSubtype == "" || e.Resource.ResourceSubtype == "comment_added"):
		return t.commentEvent(ctx, me, e)
	}
	return nil, nil
}

// story is GET /stories/{story_gid}.
type story struct {
	GID             string `json:"gid"`
	ResourceSubtype string `json:"resource_subtype"`
	Text            string `json:"text"`
	HTMLText        string `json:"html_text"`
	CreatedBy       *user  `json:"created_by"`
	Target          *struct {
		GID          string `json:"gid"`
		ResourceType string `json:"resource_type"`
	} `json:"target"`
}

// commentEvent reads a new story and returns an event when it is a comment
// on a task that mentions kōjō's user.
func (t *Tracker) commentEvent(ctx context.Context, me *user, e event) (*tracker.Event, error) {
	var s story
	err := call(ctx, t.http, t.api, t.cfg.Token, http.MethodGet,
		"/stories/"+e.Resource.GID+"?opt_fields=resource_subtype,text,html_text,created_by.name,target", nil, &s)
	if errors.Is(err, tracker.ErrNotFound) {
		// Asana consolidates stories: one may be gone by the time it is
		// read.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task := ""
	if s.Target != nil && s.Target.ResourceType == "task" {
		task = s.Target.GID
	} else if e.Parent != nil && e.Parent.ResourceType == "task" {
		task = e.Parent.GID
	}
	if s.ResourceSubtype != "comment_added" || task == "" || (s.CreatedBy != nil && s.CreatedBy.GID == me.GID) || !mentions(s.HTMLText, me.GID) {
		return nil, nil
	}
	return &tracker.Event{Kind: tracker.EventMentioned, TicketID: task, Actor: t.person(s.CreatedBy), CommentID: s.GID,
		Text: s.Text, DeliveryID: "story:" + s.GID}, nil
}

var (
	anchorRE = regexp.MustCompile(`<a\b[^>]*>`)
	gidRE    = regexp.MustCompile(`\bdata-asana-gid="([0-9]+)"`)
	typeRE   = regexp.MustCompile(`\bdata-asana-type="([a-z_]+)"`)
)

// mentions reports whether a comment's rich text mentions a user: Asana
// writes a mention as <a data-asana-type="user" data-asana-gid="...">.
func mentions(html, gid string) bool {
	for _, a := range anchorRE.FindAllString(html, -1) {
		g := gidRE.FindStringSubmatch(a)
		if g == nil || g[1] != gid {
			continue
		}
		if ty := typeRE.FindStringSubmatch(a); ty == nil || ty[1] == "user" {
			return true
		}
	}
	return false
}
