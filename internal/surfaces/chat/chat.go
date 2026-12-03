// Package chat is the interface every chat surface implements: Slack,
// Microsoft Teams, Discord and Mattermost.
package chat

import (
	"context"
	"net/http"
)

// Thread is where a conversation lives.
type Thread struct {
	// Surface is the adapter's name: slack, teams, discord or mattermost.
	Surface string `json:"surface"`
	Channel string `json:"channel"`
	// ThreadID is the thread's root message (Slack: thread_ts). Empty means
	// a new top-level message.
	ThreadID string `json:"thread_id,omitempty"`
}

// Incoming is a message addressed to kōjō: a DM or a mention.
type Incoming struct {
	Thread Thread `json:"thread"`
	// MessageID is the message itself (Slack: ts).
	MessageID string `json:"message_id"`
	// UserID and UserName identify the sender on the chat surface.
	UserID   string `json:"user_id"`
	UserName string `json:"user_name,omitempty"`
	// UserEmail is used to map the sender onto a kōjō user and role.
	UserEmail string `json:"user_email,omitempty"`
	// Roles are kōjō roles the surface itself vouches for, for surfaces
	// that do not give a bot the sender's email (Discord: mapped from the
	// sender's server roles in kojo.yaml). They add to what the rbac
	// object gives the email.
	Roles []string `json:"roles,omitempty"`
	// Text is the message with the bot mention removed.
	Text string `json:"text"`
	// Direct is true for a DM.
	Direct bool `json:"direct,omitempty"`
	// ReplyTo is, on a surface without threads (Discord), the message the
	// conversation this one continues started from: the message a reply
	// answers, or the one kōjō's message it answers was a reply to. Empty
	// elsewhere, where Thread.ThreadID says it.
	ReplyTo string `json:"reply_to,omitempty"`
}

// Outgoing is a message kōjō posts. Text is Markdown; the adapter converts
// it to the surface's own syntax.
type Outgoing struct {
	Text string `json:"text"`
}

// MessageRef names a posted message, to update it later.
type MessageRef struct {
	Thread    Thread `json:"thread"`
	MessageID string `json:"message_id"`
}

// Approval asks a human to choose: "Open PR?", "Merge?".
type Approval struct {
	// ID comes back in the Action when a button is clicked.
	ID    string `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
	// Options are the buttons. Default: approve and deny.
	Options []Option `json:"options,omitempty"`
}

// Option is one button of an approval.
type Option struct {
	Value string `json:"value"` // approve, deny
	Label string `json:"label"`
	// Style is primary, danger or empty.
	Style string `json:"style,omitempty"`
}

// Action is a click on an approval button.
type Action struct {
	ApprovalID string `json:"approval_id"`
	Value      string `json:"value"`
	UserID     string `json:"user_id"`
	UserName   string `json:"user_name,omitempty"`
	UserEmail  string `json:"user_email,omitempty"`
	// Roles: see Incoming.Roles.
	Roles   []string   `json:"roles,omitempty"`
	Message MessageRef `json:"message"`
}

// Handler receives what users do on a chat surface. Both methods must return
// quickly: they enqueue work, they do not do it.
type Handler interface {
	OnMessage(ctx context.Context, m Incoming) error
	OnAction(ctx context.Context, a Action) error
}

// Adapter is one chat surface.
type Adapter interface {
	// Name is the surface name: slack, teams, discord or mattermost.
	Name() string
	// Routes returns the HTTP handlers the adapter needs mounted on the
	// public server, by path ("/slack/events"). Socket-mode adapters return
	// none.
	Routes(h Handler) map[string]http.Handler
	// Run holds the adapter's own connection (Slack Socket Mode) until ctx
	// ends. HTTP-only adapters block on ctx and return nil.
	Run(ctx context.Context, h Handler) error
	// Post sends a message to a thread.
	Post(ctx context.Context, t Thread, m Outgoing) (MessageRef, error)
	// Update replaces a posted message.
	Update(ctx context.Context, ref MessageRef, m Outgoing) error
	// AskApproval posts a message with buttons.
	AskApproval(ctx context.Context, t Thread, a Approval) (MessageRef, error)
	// ResolveApproval replaces the buttons with the outcome.
	ResolveApproval(ctx context.Context, ref MessageRef, a Approval, outcome string) error
	// Check verifies the tokens work. It is what kojo doctor runs.
	Check(ctx context.Context) error
}
