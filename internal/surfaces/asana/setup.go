package asana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Webhook is a webhook CreateWebhook made.
type Webhook struct {
	GID     string
	Project string
	// Secret signs the webhook's deliveries. Asana returns it once, when
	// the webhook is created, and never again.
	Secret string
}

// Filters are the events kōjō's webhooks ask for: a task's assignee
// changing, and a comment added. Fields are only valid with action changed.
var Filters = []map[string]any{
	{"resource_type": "task", "action": "changed", "fields": []string{"assignee"}},
	{"resource_type": "story", "resource_subtype": "comment_added", "action": "added"},
}

// CreateWebhook creates a webhook on an Asana project that delivers to
// target. Asana sends the handshake to target while this request is open,
// so kōjō must already be serving there with trackers.asana configured.
// apiURL empty means Asana's.
func CreateWebhook(ctx context.Context, apiURL, token, project, target string) (*Webhook, error) {
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	c := &http.Client{Timeout: 2 * time.Minute}
	var created struct {
		GID string `json:"gid"`
	}
	raw, err := callRaw(ctx, c, strings.TrimRight(apiURL, "/"), token, http.MethodPost, "/webhooks",
		map[string]any{"resource": project, "target": target, "filters": Filters}, &created)
	if err != nil {
		return nil, err
	}
	// "The secret to be used to verify future webhook event signatures"
	// is a field of its own beside data.
	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("asana: %w", err)
	}
	var secret string
	if s, ok := env[HookSecretHeader]; ok {
		_ = json.Unmarshal(s, &secret)
	}
	if secret == "" {
		return nil, errors.New("asana: the webhook was created, but Asana's answer carries no X-Hook-Secret")
	}
	return &Webhook{GID: created.GID, Project: project, Secret: secret}, nil
}
