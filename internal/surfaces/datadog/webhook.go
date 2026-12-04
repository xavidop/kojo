package datadog

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

// HeaderSecret carries the webhook's secret: the webhook's custom headers
// are {"X-Kojo-Webhook-Secret": "$KOJO_WEBHOOK_SECRET"}, a custom variable
// hidden from view.
const HeaderSecret = "X-Kojo-Webhook-Secret"

// Payload is the webhook's payload, as kōjō documents it and `kojo setup
// datadog` prints it: Datadog's variables and nothing else, so no text of
// the error or the monitor's message reaches kōjō through the webhook.
const Payload = `{"id":"$ID","event_type":"$EVENT_TYPE","alert_id":"$ALERT_ID","transition":"$ALERT_TRANSITION",` +
	`"cycle_key":"$ALERT_CYCLE_KEY","scope":"$ALERT_SCOPE","org_id":"$ORG_ID","date":"$DATE"}`

// eventErrorTracking is $EVENT_TYPE for an Error Tracking monitor.
const eventErrorTracking = "error_tracking_alert"

// payload is Payload once Datadog has filled it in. cycle_key, org_id and
// date are not read: the delivery's ID is what tells repeats apart, the
// keys belong to one organization (an issue of another cannot be read, and
// then nothing starts), and kōjō takes the times from the issue.
type payload struct {
	ID         flexString `json:"id"`
	EventType  string     `json:"event_type"`
	AlertID    flexString `json:"alert_id"`
	Transition string     `json:"transition"`
	Scope      string     `json:"scope"`
}

// issueIDRE is what kōjō takes as an issue ID: Datadog's are UUIDs, and
// the ID goes into an API path.
var issueIDRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// deliveryIDRE is what kōjō takes as the event's ID ($ID), which becomes
// the delivery's: Datadog's are numbers.
var deliveryIDRE = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)

// monitorIDRE is a monitor ID, a number.
var monitorIDRE = regexp.MustCompile(`^[0-9]{1,20}$`)

// maxWarned bounds the monitors whose missing grouping is remembered as
// logged.
const maxWarned = 1000

// maxBody bounds a delivery's body: the payload, filled in, is under 1 KiB.
const maxBody = 64 << 10

var (
	_ alerts.Gate    = (*Source)(nil)
	_ alerts.IDsOnly = (*Source)(nil)
)

// IDsOnly implements alerts.IDsOnly: the payload carries the monitor's and
// the issue's IDs and tags, no error, so an alert whose issue cannot be
// read starts nothing.
func (s *Source) IDsOnly() {}

// Admit implements alerts.Gate: the request carries the webhook's secret.
// The route calls it before it reads the body.
func (s *Source) Admit(r *http.Request) error {
	if !s.validSecret(r.Header.Get(HeaderSecret)) {
		return alerts.ErrBadSignature
	}
	return nil
}

// MaxBody implements alerts.Gate.
func (s *Source) MaxBody() int64 { return maxBody }

// ParseWebhook implements alerts.Source. It checks the secret again, as
// Admit did before the route read the body, then decodes the payload. Only
// an Error Tracking monitor's Triggered and Re-Triggered notifications are
// alerts; the issue, the service and the environment come from the tags of
// the group that fired ($ALERT_SCOPE).
func (s *Source) ParseWebhook(r *http.Request, body []byte) (*alerts.Delivery, error) {
	if err := s.Admit(r); err != nil {
		return nil, err
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("datadog: %w", err)
	}
	if p.EventType == "" || p.Transition == "" {
		return nil, errors.New("datadog: the payload has no event_type or transition: use the payload kojo setup datadog prints")
	}
	if p.EventType != eventErrorTracking {
		return nil, fmt.Errorf("%w: event type %q", alerts.ErrIgnored, oneLine(p.EventType, 64))
	}
	if !strings.EqualFold(p.Transition, "Triggered") && !strings.EqualFold(p.Transition, "Re-Triggered") {
		return nil, fmt.Errorf("%w: transition %q", alerts.ErrIgnored, oneLine(p.Transition, 64))
	}
	if p.ID == "" {
		return nil, errors.New("datadog: the payload has no id: use the payload kojo setup datadog prints")
	}
	if !deliveryIDRE.MatchString(string(p.ID)) {
		return nil, fmt.Errorf("datadog: id %q is not an event ID", oneLine(string(p.ID), 80))
	}
	monitor := string(p.AlertID)
	if !monitorIDRE.MatchString(monitor) {
		return nil, fmt.Errorf("datadog: alert_id %q is not a monitor ID", oneLine(monitor, 64))
	}
	tags, err := scopeTags(p.Scope)
	if err != nil {
		return nil, err
	}
	issue, service := tags["issue.id"], tags["service"]
	if issue == "" || service == "" {
		s.warnGrouping(monitor, p.Scope)
		return nil, fmt.Errorf("%w: monitor %s's scope names no issue.id or no service", alerts.ErrIgnored, monitor)
	}
	if !issueIDRE.MatchString(issue) {
		return nil, fmt.Errorf("datadog: the scope's issue.id %q is not an issue ID", oneLine(issue, 80))
	}
	// The service and the environment name the alert in the request and
	// the audit log: a tag's value, no space, control or format character.
	env := tags["env"]
	if !config.DatadogTag(service) {
		return nil, fmt.Errorf("datadog: the scope's service %q is not a service name", oneLine(service, 80))
	}
	if env != "" && !config.DatadogTag(env) {
		return nil, fmt.Errorf("datadog: the scope's env %q is not an environment's name", oneLine(env, 80))
	}
	a := alerts.Alert{
		Source: s.Name(), IssueID: issue, Project: service, Environment: env,
		Rule: "monitor " + monitor,
		URL:  s.cfg.AppURL() + "/monitors/" + monitor,
	}
	return &alerts.Delivery{Alerts: []alerts.Alert{a}, DeliveryID: string(p.ID)}, nil
}

// validSecret compares the header with the secret in constant time. Both
// are hashed first, so the comparison takes as long whatever the header's
// length.
func (s *Source) validSecret(got string) bool {
	if got == "" {
		return false
	}
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(s.cfg.WebhookSecret))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// warnGrouping logs, once per monitor, that its deliveries cannot start
// work: a monitor must group by issue.id and service.
func (s *Source) warnGrouping(monitor, scope string) {
	s.mu.Lock()
	seen := s.warned[monitor]
	if !seen && len(s.warned) < maxWarned {
		s.warned[monitor] = true
	}
	s.mu.Unlock()
	if seen {
		return
	}
	s.log.Warn(`datadog: a monitor's alerts name no issue or service and start nothing: group the monitor by issue.id and service (and env when a mapping names an environment), as in .by("issue.id,service,env")`,
		"monitor", monitor, "scope", oneLine(scope, 300))
}

// scopeTags reads $ALERT_SCOPE, the tags of the group that fired: tags
// separated by commas, each key:value. A value may hold colons; the key is
// what comes before the first. Keys are read without a leading @. A key
// given two different values is an error: the group is ambiguous.
func scopeTags(scope string) (map[string]string, error) {
	out := map[string]string{}
	for part := range strings.SplitSeq(scope, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok {
			continue
		}
		k = strings.TrimPrefix(strings.TrimSpace(k), "@")
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		if old, dup := out[k]; dup && old != v {
			return nil, fmt.Errorf("datadog: the scope names two values of %s", oneLine(k, 64))
		}
		out[k] = v
	}
	return out, nil
}

// flexString is a JSON string or number: a template may leave a variable
// unquoted.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case bytes.Equal(b, []byte("null")):
		*f = ""
	case len(b) > 0 && b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
	default:
		var n json.Number
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*f = flexString(n.String())
	}
	return nil
}

// oneLine is s on one line, cut to max bytes.
func oneLine(s string, max int) string {
	return clip(strings.Join(strings.Fields(s), " "), max)
}

// clip cuts s to max bytes at a character boundary, marking the cut.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
