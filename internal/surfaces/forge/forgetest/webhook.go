package forgetest

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	// SecretHeader carries the shared secret of a delivery.
	SecretHeader = "X-Forgetest-Secret"
	// DeliveryHeader carries the delivery ID, for an event without one.
	DeliveryHeader = "X-Forgetest-Delivery"
)

// ParseWebhook reads a delivery made of a JSON-encoded forge.Event in the
// body and the forge's secret in SecretHeader.
//
// It returns forge.ErrBadSignature when the secret is missing or wrong, and
// forge.ErrIgnored for an event without a known kind, for a review without
// text and for an event whose Actor is the bot, except a failed check, a
// closed pull request and a push to a branch that is not kojo/*. Repo.Forge defaults to the forge's name and DeliveryID to
// DeliveryHeader.
func (f *Fake) ParseWebhook(r *http.Request, body []byte) (*forge.Event, error) {
	f.mu.Lock()
	secret, bot, failure := f.secret, f.botLogin, f.failure("ParseWebhook")
	f.mu.Unlock()

	// Both sides are hashed so that the comparison takes the same time
	// whatever the lengths.
	want, got := sha256.Sum256([]byte(secret)), sha256.Sum256([]byte(r.Header.Get(SecretHeader)))
	if secret == "" || !hmac.Equal(got[:], want[:]) {
		return nil, forge.ErrBadSignature
	}
	if failure != nil {
		return nil, failure
	}
	var ev forge.Event
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("forgetest: decoding the event: %w", err)
	}
	switch ev.Kind {
	case forge.EventMention, forge.EventIssueOpened, forge.EventPROpened, forge.EventPRUpdated,
		forge.EventPRComment, forge.EventPRReview, forge.EventPRReviewComment:
		if strings.EqualFold(ev.Actor, bot) {
			return nil, fmt.Errorf("%w: caused by the bot", forge.ErrIgnored)
		}
		if ev.Kind == forge.EventPRReview && strings.TrimSpace(ev.Text) == "" {
			return nil, fmt.Errorf("%w: a review without a body", forge.ErrIgnored)
		}
		if ev.Kind.IsFeedback() {
			ev.IsPR = true
		}
	case forge.EventCheckFailed:
	case forge.EventPRClosed:
		ev.IsPR = true
	case forge.EventPush:
		if strings.EqualFold(ev.Actor, bot) && strings.HasPrefix(ev.Ref, branchPrefix) {
			return nil, fmt.Errorf("%w: the bot's own push", forge.ErrIgnored)
		}
	default:
		return nil, fmt.Errorf("%w: event kind %q", forge.ErrIgnored, ev.Kind)
	}
	if ev.Repo.Forge == "" {
		ev.Repo.Forge = f.name
	}
	if ev.DeliveryID == "" {
		ev.DeliveryID = r.Header.Get(DeliveryHeader)
	}
	return &ev, nil
}

// WebhookRequest builds the delivery of ev: a POST to /webhooks/<name> with
// the JSON event as body and the forge's current secret. It returns the body
// as well, the way a server hands both to ParseWebhook.
func (f *Fake) WebhookRequest(ev forge.Event) (*http.Request, []byte) {
	f.mu.Lock()
	secret := f.secret
	f.mu.Unlock()
	body, err := json.Marshal(ev)
	if err != nil {
		panic("forgetest: encoding an event: " + err.Error())
	}
	r := httptest.NewRequest(http.MethodPost, "/webhooks/"+f.name, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(SecretHeader, secret)
	return r, body
}
