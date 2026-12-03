package teams

import (
	"encoding/json"
	"strings"
)

// Activity types and names of the Bot Framework protocol the adapter uses.
const (
	typeMessage = "message"
	typeInvoke  = "invoke"

	// invokeCardAction is the name of the invoke activity an Action.Execute
	// button sends.
	invokeCardAction = "adaptiveCard/action"

	conversationPersonal = "personal"
	entityMention        = "mention"
	roleBot              = "bot"

	contentTypeCard = "application/vnd.microsoft.card.adaptive"
	// Invoke response types of the universal action model.
	invokeMessage = "application/vnd.microsoft.activity.message"
	invokeError   = "application/vnd.microsoft.error"
)

// activity is the part of a Bot Framework activity the adapter reads and
// writes. Unknown properties are ignored.
type activity struct {
	Type         string          `json:"type"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	ServiceURL   string          `json:"serviceUrl,omitempty"`
	ChannelID    string          `json:"channelId,omitempty"`
	From         *account        `json:"from,omitempty"`
	Recipient    *account        `json:"recipient,omitempty"`
	Conversation *conversation   `json:"conversation,omitempty"`
	ReplyToID    string          `json:"replyToId,omitempty"`
	Text         string          `json:"text,omitempty"`
	TextFormat   string          `json:"textFormat,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	Entities     []entity        `json:"entities,omitempty"`
	Attachments  []attachment    `json:"attachments,omitempty"`
	Value        json.RawMessage `json:"value,omitempty"`
	ChannelData  *channelData    `json:"channelData,omitempty"`
}

// account is a user or the bot (ChannelAccount).
type account struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name,omitempty"`
	AADObjectID string `json:"aadObjectId,omitempty"`
	Role        string `json:"role,omitempty"`
}

// conversation is where an activity belongs (ConversationAccount).
type conversation struct {
	ID string `json:"id,omitempty"`
	// ConversationType is personal, groupChat or channel.
	ConversationType string `json:"conversationType,omitempty"`
	IsGroup          bool   `json:"isGroup,omitempty"`
	TenantID         string `json:"tenantId,omitempty"`
}

// entity is one entry of an activity's entities. Only mentions are read.
type entity struct {
	Type      string   `json:"type"`
	Mentioned *account `json:"mentioned,omitempty"`
	// Text is the mention as it appears in the activity's text:
	// "<at>kojo</at>".
	Text string `json:"text,omitempty"`
}

type attachment struct {
	ContentType string `json:"contentType"`
	Content     any    `json:"content,omitempty"`
}

// channelData is what Teams adds to an activity.
type channelData struct {
	Tenant  *idRef `json:"tenant,omitempty"`
	Team    *idRef `json:"team,omitempty"`
	Channel *idRef `json:"channel,omitempty"`
}

type idRef struct {
	ID string `json:"id,omitempty"`
}

// fromID, recipientID and conversationID read through pointers that an
// activity may leave out.
func (a *activity) fromID() string {
	if a.From == nil {
		return ""
	}
	return a.From.ID
}

func (a *activity) recipientID() string {
	if a.Recipient == nil {
		return ""
	}
	return a.Recipient.ID
}

func (a *activity) conversationID() string {
	if a.Conversation == nil {
		return ""
	}
	return a.Conversation.ID
}

// tenant is the Microsoft Entra tenant the activity comes from. Teams names
// it in the channel data and on the conversation; when the two disagree the
// activity has no tenant.
func (a *activity) tenant() string {
	var fromData, fromConversation string
	if a.ChannelData != nil && a.ChannelData.Tenant != nil {
		fromData = a.ChannelData.Tenant.ID
	}
	if a.Conversation != nil {
		fromConversation = a.Conversation.TenantID
	}
	switch {
	case fromData == "":
		return fromConversation
	case fromConversation == "" || strings.EqualFold(fromData, fromConversation):
		return fromData
	default:
		return ""
	}
}

// direct reports whether the activity belongs to a personal chat with the
// bot.
func (a *activity) direct() bool {
	if a.Conversation == nil {
		return false
	}
	if a.Conversation.ConversationType != "" {
		return a.Conversation.ConversationType == conversationPersonal
	}
	return !a.Conversation.IsGroup
}

// rosterID is the conversation whose member list holds the sender: the team
// for a channel message, the chat itself otherwise.
func (a *activity) rosterID() string {
	if a.ChannelData != nil && a.ChannelData.Team != nil && a.ChannelData.Team.ID != "" {
		return a.ChannelData.Team.ID
	}
	return a.conversationID()
}

// resourceResponse is what the Bot Connector answers to a sent activity.
type resourceResponse struct {
	ID string `json:"id"`
}

// memberResponse is a conversation member as Teams describes it
// (TeamsChannelAccount).
type memberResponse struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Email             string `json:"email"`
	UserPrincipalName string `json:"userPrincipalName"`
	AADObjectID       string `json:"aadObjectId"`
	ObjectID          string `json:"objectId"`
}
