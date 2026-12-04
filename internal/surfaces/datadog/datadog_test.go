package datadog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/datadog"
)

const (
	secret   = "6b2f0c1e9d8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c"
	apiKey   = "dd-api-key-0123456789abcdef0123"
	appKey   = "dd-app-key-0123456789abcdef0123456789ab"
	issueID  = "c1726a66-1f64-11ee-b338-da7ad0900002"
	scopeTag = "issue.id:" + issueID + ", service:email-api-py, env:prod"
)

func newSource(t *testing.T, baseURL string, opts ...datadog.Option) *datadog.Source {
	t.Helper()
	opts = append([]datadog.Option{datadog.WithHTTPClient(&http.Client{Timeout: 5 * time.Second})}, opts...)
	s, err := datadog.New(config.Datadog{Site: "datadoghq.eu", BaseURL: baseURL, APIKey: apiKey, AppKey: appKey, WebhookSecret: secret}, opts...)
	require.NoError(t, err)
	return s
}

// filled is the documented payload as Datadog fills it in, with vars
// replacing the example's values.
func filled(t *testing.T, vars map[string]string) []byte {
	t.Helper()
	v := map[string]string{"$ID": "7412589630", "$EVENT_TYPE": "error_tracking_alert", "$ALERT_ID": "1234567",
		"$ALERT_TRANSITION": "Triggered", "$ALERT_CYCLE_KEY": "9bd4ac313a4d1e8fae2482df7b77628", "$ALERT_SCOPE": scopeTag,
		"$ORG_ID": "11023", "$DATE": "1406662672000"}
	for k, val := range vars {
		v[k] = val
	}
	var pairs []string
	for k, val := range v {
		pairs = append(pairs, k, val)
	}
	body := []byte(strings.NewReplacer(pairs...).Replace(datadog.Payload))
	require.True(t, json.Valid(body), "the payload is JSON once filled in: %s", body)
	return body
}

func deliver(t *testing.T, s *datadog.Source, body []byte, secretHeader string) (*alerts.Delivery, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/webhooks/datadog", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if secretHeader != "" {
		r.Header.Set("X-Kojo-Webhook-Secret", secretHeader)
	}
	return s.ParseWebhook(r, body)
}

// An Error Tracking monitor's triggered notification is one alert: the
// issue, service and environment of the group that fired, the monitor, and
// the event's ID as the delivery's.
func TestParseWebhook(t *testing.T) {
	s := newSource(t, "")
	assert.Equal(t, "datadog", s.Name())
	assert.Equal(t, `{"id":"$ID","event_type":"$EVENT_TYPE","alert_id":"$ALERT_ID","transition":"$ALERT_TRANSITION","cycle_key":"$ALERT_CYCLE_KEY",`+
		`"scope":"$ALERT_SCOPE","org_id":"$ORG_ID","date":"$DATE"}`, datadog.Payload, "the payload the spec and the docs give")

	d, err := deliver(t, s, filled(t, nil), secret)
	require.NoError(t, err)
	assert.Equal(t, "7412589630", d.DeliveryID)
	require.Len(t, d.Alerts, 1)
	assert.Equal(t, alerts.Alert{Source: "datadog", IssueID: issueID, Project: "email-api-py", Environment: "prod",
		Rule: "monitor 1234567", URL: "https://app.datadoghq.eu/monitors/1234567"}, d.Alerts[0], "the site's web app")

	d, err = deliver(t, s, filled(t, map[string]string{"$ALERT_TRANSITION": "Re-Triggered"}), secret)
	require.NoError(t, err, "a group that fires again")
	assert.Equal(t, issueID, d.Alerts[0].IssueID)

	// IDs a template left unquoted are numbers.
	body := []byte(`{"id":7412589631,"event_type":"error_tracking_alert","alert_id":1234567,"transition":"Triggered","scope":"` + scopeTag + `"}`)
	d, err = deliver(t, s, body, secret)
	require.NoError(t, err)
	assert.Equal(t, "7412589631", d.DeliveryID)
	assert.Equal(t, "monitor 1234567", d.Alerts[0].Rule)
}

func TestParseScope(t *testing.T) {
	s := newSource(t, "")
	for scope, want := range map[string][3]string{
		// Spaces after commas, as the docs' example has them, or none.
		"issue.id:" + issueID + ",service:email-api-py,env:prod": {issueID, "email-api-py", "prod"},
		// Any order, other tags beside, values that hold colons.
		"env:prod:eu, team:mail, service:team/mail:api, issue.id:" + issueID: {issueID, "team/mail:api", "prod:eu"},
		// Keys as facets, with @.
		"@issue.id:" + issueID + ", @service:email-api-py": {issueID, "email-api-py", ""},
		// The same tag twice with one value.
		"issue.id:" + issueID + ", service:a, service:a": {issueID, "a", ""},
		// Space around a tag, and an empty part.
		"  issue.id:" + issueID + " ,, service:a  ": {issueID, "a", ""},
	} {
		d, err := deliver(t, s, filled(t, map[string]string{"$ALERT_SCOPE": scope}), secret)
		require.NoError(t, err, scope)
		a := d.Alerts[0]
		assert.Equal(t, want, [3]string{a.IssueID, a.Project, a.Environment}, scope)
	}

	_, err := deliver(t, s, filled(t, map[string]string{"$ALERT_SCOPE": "issue.id:" + issueID + ", service:a, service:b"}), secret)
	require.Error(t, err, "two services is not one group")
	assert.NotErrorIs(t, err, alerts.ErrIgnored)
	_, err = deliver(t, s, filled(t, map[string]string{"$ALERT_SCOPE": "issue.id:../../v1/x, service:a"}), secret)
	require.ErrorContains(t, err, "is not an issue ID", "the ID goes into an API path")
}

// The delivery's ID, and the service and environment of its scope, are
// checked for their shape before they become the delivery's ID, the
// alert's actor and what the audit log names: an ID is letters, digits, _
// and -; a service or environment is a tag value (a letter, then letters,
// digits and _ - : . /, at most 200), so no space, control or format
// character.
func TestParseRejectsBadFields(t *testing.T) {
	s := newSource(t, "")
	scope := func(service, env string) map[string]string {
		return map[string]string{"$ALERT_SCOPE": "issue.id:" + issueID + ", service:" + service + ", env:" + env}
	}
	for name, vars := range map[string]map[string]string{
		"an ID with a space":                     {"$ID": "74125 89630"},
		"an ID that is a path":                   {"$ID": "../7412589630"},
		"an ID with a dot":                       {"$ID": "7412589630.1"},
		"an ID of 65 characters":                 {"$ID": strings.Repeat("7", 65)},
		"an env with a control character":        scope("email-api-py", `prod\u0007`),
		"an env with a zero-width space":         scope("email-api-py", "pro\u200bd"),
		"an env with a right-to-left override":   scope("email-api-py", "prod\u202e"),
		"an env with a space":                    scope("email-api-py", "prod eu"),
		"an env of 201 characters":               scope("email-api-py", "p"+strings.Repeat("r", 200)),
		"an env that starts with a punctuation":  scope("email-api-py", "-prod"),
		"a service with a zero-width joiner":     scope("email\u200d-api", "prod"),
		"a service with a newline":               scope(`email\napi`, "prod"),
		"a service of 201 characters":            scope("e"+strings.Repeat("m", 200), "prod"),
		"a service that starts with a backslash": scope(`\\email`, "prod"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deliver(t, s, filled(t, vars), secret)
			require.Error(t, err)
			assert.NotErrorIs(t, err, alerts.ErrIgnored)
			assert.NotErrorIs(t, err, alerts.ErrBadSignature)
		})
	}

	for name, vars := range map[string]map[string]string{
		"an ID of letters, digits, _ and -": {"$ID": "AQAAAZ_x-7412589630"},
		"an ID of 64 characters":            {"$ID": strings.Repeat("7", 64)},
		"an env of 200 characters":          scope("email-api-py", "p"+strings.Repeat("r", 199)),
		"a service with : . and /":          scope("team/mail:api.v2", "prod"),
	} {
		_, err := deliver(t, s, filled(t, vars), secret)
		require.NoError(t, err, name)
	}
}

// The secret is the webhook's only proof: Datadog signs nothing.
func TestParseRejectsBadSecret(t *testing.T) {
	s := newSource(t, "")
	body := filled(t, nil)
	wrong := []byte(secret)
	wrong[0] ^= 1
	for name, header := range map[string]string{
		"none":                 "",
		"wrong, same length":   string(wrong),
		"a prefix":             secret[:32],
		"longer":               secret + "x",
		"the secret's case":    strings.ToUpper(secret),
		"the variable's name ": "$KOJO_WEBHOOK_SECRET",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deliver(t, s, body, header)
			require.ErrorIs(t, err, alerts.ErrBadSignature)
		})
	}
	// The secret is checked before the body is read.
	_, err := deliver(t, s, []byte("{"), "")
	require.ErrorIs(t, err, alerts.ErrBadSignature)
	// In the query or the body it counts for nothing.
	r := httptest.NewRequest(http.MethodPost, "/webhooks/datadog?secret="+secret, bytes.NewReader(body))
	_, err = s.ParseWebhook(r, body)
	require.ErrorIs(t, err, alerts.ErrBadSignature)
}

func TestParseIgnores(t *testing.T) {
	logs := &bytes.Buffer{}
	s := newSource(t, "", datadog.WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
	for name, vars := range map[string]map[string]string{
		"a recovery":            {"$ALERT_TRANSITION": "Recovered"},
		"a renotification":      {"$ALERT_TRANSITION": "Renotify"},
		"no data":               {"$ALERT_TRANSITION": "No Data"},
		"a warning":             {"$ALERT_TRANSITION": "Warn"},
		"a log monitor":         {"$EVENT_TYPE": "log_alert"},
		"a metric monitor":      {"$EVENT_TYPE": "query_alert_monitor"},
		"an APM monitor":        {"$EVENT_TYPE": "trace_analytics_alert"},
		"no issue in the scope": {"$ALERT_SCOPE": "service:email-api-py, env:prod"},
		"no service":            {"$ALERT_SCOPE": "issue.id:" + issueID + ", env:prod"},
		"no scope":              {"$ALERT_SCOPE": ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deliver(t, s, filled(t, vars), secret)
			require.ErrorIs(t, err, alerts.ErrIgnored)
		})
	}
	// A monitor that does not group by issue and service is logged once,
	// with what it must group by.
	assert.Equal(t, 1, strings.Count(logs.String(), "set the monitor's group by, in its editor, to issue.id and service"), logs.String())
	assert.Contains(t, logs.String(), "monitor=1234567")
	_, err := deliver(t, s, filled(t, map[string]string{"$ALERT_SCOPE": "env:prod", "$ALERT_ID": "7654321"}), secret)
	require.ErrorIs(t, err, alerts.ErrIgnored)
	assert.Equal(t, 2, strings.Count(logs.String(), "set the monitor's group by, in its editor, to issue.id and service"), "another monitor is logged too")
	assert.NotContains(t, logs.String(), secret)

	// A delivery kōjō cannot read is an error, not an ignored event: the
	// template is wrong, and the route's 400 and log say so.
	for name, body := range map[string][]byte{
		"not JSON":         []byte("{"),
		"no event type":    []byte(`{"id":"1","alert_id":"1","transition":"Triggered","scope":"` + scopeTag + `"}`),
		"no transition":    []byte(`{"id":"1","event_type":"error_tracking_alert","alert_id":"1","scope":"` + scopeTag + `"}`),
		"no id":            filled(t, map[string]string{"$ID": ""}),
		"no monitor":       filled(t, map[string]string{"$ALERT_ID": ""}),
		"a monitor ID URL": filled(t, map[string]string{"$ALERT_ID": "1/../../x"}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deliver(t, s, body, secret)
			require.Error(t, err)
			assert.NotErrorIs(t, err, alerts.ErrIgnored)
			assert.NotErrorIs(t, err, alerts.ErrBadSignature)
		})
	}
}

// fakeAPI serves the endpoints kōjō calls, as Datadog's OpenAPI
// descriptions specify them: GetIssue (v2), SearchIssues (v2) and Validate
// (v1).
type fakeAPI struct {
	t      *testing.T
	issue  []byte
	status int // answers every call when set
	// searchStatus answers the search when set: 403 is a key without
	// error_tracking_read.
	searchStatus int
	mu           sync.Mutex
	calls        []string
	search       map[string]any
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fail := func(status int, msg string) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errors":["` + msg + `"]}`))
	}
	// Validate needs the API key only (security: apiKeyAuth); the others
	// both keys (apiKeyAuth and appKeyAuth).
	if r.Header.Get("DD-API-KEY") != apiKey {
		fail(http.StatusForbidden, "Forbidden")
		return
	}
	if f.status != 0 {
		fail(f.status, http.StatusText(f.status))
		return
	}
	if r.URL.Path == "/api/v1/validate" && r.Method == http.MethodGet {
		_, _ = w.Write([]byte(`{"valid":true}`))
		return
	}
	if r.Header.Get("DD-APPLICATION-KEY") != appKey {
		fail(http.StatusForbidden, "Forbidden")
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v2/error-tracking/issues/"+issueID:
		_, _ = w.Write(f.issue)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/error-tracking/issues/search":
		var req map[string]any
		require.NoError(f.t, json.NewDecoder(r.Body).Decode(&req))
		f.mu.Lock()
		f.search = req
		f.mu.Unlock()
		// IssuesSearchRequest: data.type search_request; query, from and
		// to are required; track or persona must be given (400 otherwise).
		data, _ := req["data"].(map[string]any)
		attrs, _ := data["attributes"].(map[string]any)
		if data["type"] != "search_request" || attrs["query"] == nil || attrs["from"] == nil || attrs["to"] == nil ||
			(attrs["track"] == nil && attrs["persona"] == nil) {
			fail(http.StatusBadRequest, "Bad Request")
			return
		}
		if f.searchStatus != 0 {
			fail(f.searchStatus, http.StatusText(f.searchStatus))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	default:
		fail(http.StatusNotFound, "Not found")
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return b
}

// editedIssue is testdata/issue.json with changes made to its decoded form.
func editedIssue(t *testing.T, change func(attrs map[string]any, doc map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(fixture(t, "issue.json"), &doc))
	change(doc["data"].(map[string]any)["attributes"].(map[string]any), doc)
	b, err := json.Marshal(doc)
	require.NoError(t, err)
	return b
}

func newAlert() alerts.Alert {
	return alerts.Alert{Source: "datadog", IssueID: issueID, Project: "email-api-py", Environment: "prod", Rule: "monitor 1234567",
		URL: "https://app.datadoghq.eu/monitors/1234567"}
}

func TestEnrich(t *testing.T) {
	api := &fakeAPI{t: t, issue: fixture(t, "issue.json")}
	srv := httptest.NewServer(api)
	defer srv.Close()
	s := newSource(t, srv.URL+"/")
	ctx := context.Background()

	a := newAlert()
	require.NoError(t, s.Enrich(ctx, &a))
	assert.Equal(t, []string{"GET /api/v2/error-tracking/issues/" + issueID + "?filter%5Bsamples.biases%5D=git_metadata%2Clatest&include=samples"},
		api.calls, "the issue with its samples, git_metadata and latest only")
	assert.Equal(t, "c1726a66", a.ShortID, "the start of the ID: Datadog has no short name")
	assert.Equal(t, "builtins.TypeError: object of type 'NoneType' has no len()", a.Title)
	assert.Equal(t, "filter_forbidden_tags in /django-email/conduit/apps/core/utils.py", a.Culprit)
	assert.Equal(t, "b6199f80", a.Release, "the version it was last seen in")
	assert.Equal(t, alerts.StatusUnresolved, a.Status)
	assert.Equal(t, time.UnixMilli(1671612804001).UTC(), a.FirstSeen)
	assert.Equal(t, time.UnixMilli(1671620003100).UTC(), a.LastSeen)
	assert.Equal(t, "https://app.datadoghq.eu/monitors/1234567", a.URL, "the monitor's page stays: Datadog documents no issue page")
	assert.Equal(t, "prod", a.Environment)
	assert.Zero(t, a.Count, "the impact is another endpoint")

	require.Len(t, a.Exceptions, 1)
	ex := a.Exceptions[0]
	assert.Equal(t, "builtins.TypeError", ex.Type)
	assert.Equal(t, "object of type 'NoneType' has no len()", ex.Value)
	// The git_metadata sample's frames, oldest first: Datadog lists them
	// from the top of the stack.
	require.Len(t, ex.Frames, 3)
	assert.Equal(t, alerts.Frame{File: "/usr/local/lib/python3.12/site-packages/django/core/handlers/base.py", Function: "_get_response",
		Line: 197, ContextLine: -1}, ex.Frames[0], "a library frame, read from its text")
	assert.Equal(t, alerts.Frame{File: "conduit/apps/articles/views.py", Function: "list", Line: 88, InApp: true, ContextLine: 2,
		Context: []string{"    def list(self, request):", "        tags = request.data.get('tags')", "        return filter_forbidden_tags(tags)"}},
		ex.Frames[1], "located through the sample's links")
	assert.Equal(t, alerts.Frame{File: "conduit/apps/core/utils.py", Function: "filter_forbidden_tags", Line: 42, InApp: true, ContextLine: 2,
		Context: []string{"", "def filter_forbidden_tags(tags):", "    return len(tags)", "", ""}}, ex.Frames[2], "the frame that raised")

	// Nothing about who saw the error is copied: not the RUM application,
	// session, view, replay or device, the trace, or the raw event.
	b, err := json.Marshal(a)
	require.NoError(t, err)
	for _, s := range []string{"40d8ca4b", "72d11fa0", "rum/replay", "c5c02423", "iOS", "3906394766563720946", "6730183925457637287",
		"ana@acme.test", "bo@acme.test", "203.0.113.7", "s3cr3t", "Mozilla", "github.com/company", "1.2.3", "aaf65cd0"} {
		assert.NotContains(t, string(b), s)
	}
}

func TestEnrichStates(t *testing.T) {
	for state, want := range map[string]string{"OPEN": alerts.StatusUnresolved, "ACKNOWLEDGED": alerts.StatusUnresolved,
		"RESOLVED": alerts.StatusResolved, "IGNORED": alerts.StatusIgnored, "EXCLUDED": alerts.StatusUnresolved} {
		api := &fakeAPI{t: t, issue: editedIssue(t, func(attrs, _ map[string]any) { attrs["state"] = state })}
		srv := httptest.NewServer(api)
		a := newAlert()
		require.NoError(t, newSource(t, srv.URL).Enrich(context.Background(), &a))
		assert.Equal(t, want, a.Status, state)
		srv.Close()
	}
}

// Without a sample that has frames, the alert still has the issue's error
// and where it happened.
func TestEnrichWithoutFrames(t *testing.T) {
	ctx := context.Background()
	for name, issue := range map[string][]byte{
		"no samples": editedIssue(t, func(_, doc map[string]any) { delete(doc, "included") }),
		"a sample without error_stack": editedIssue(t, func(_, doc map[string]any) {
			doc["included"] = doc["included"].([]any)[:1]
			delete(doc["included"].([]any)[0].(map[string]any)["attributes"].(map[string]any), "error_stack")
		}),
		"a sample of another type": editedIssue(t, func(_, doc map[string]any) {
			for _, it := range doc["included"].([]any) {
				it.(map[string]any)["type"] = "error_tracking_sample"
			}
		}),
	} {
		t.Run(name, func(t *testing.T) {
			api := &fakeAPI{t: t, issue: issue}
			srv := httptest.NewServer(api)
			defer srv.Close()
			a := newAlert()
			require.NoError(t, newSource(t, srv.URL).Enrich(ctx, &a))
			assert.Equal(t, "builtins.TypeError: object of type 'NoneType' has no len()", a.Title)
			assert.Equal(t, "filter_forbidden_tags in /django-email/conduit/apps/core/utils.py", a.Culprit)
			require.Len(t, a.Exceptions, 1)
			assert.Equal(t, "builtins.TypeError", a.Exceptions[0].Type)
			assert.Empty(t, a.Exceptions[0].Frames)
		})
	}

	// An issue with neither type nor message nor frames has no exception.
	api := &fakeAPI{t: t, issue: editedIssue(t, func(attrs, doc map[string]any) {
		delete(attrs, "error_type")
		delete(attrs, "error_message")
		delete(doc, "included")
	})}
	srv := httptest.NewServer(api)
	defer srv.Close()
	a := newAlert()
	require.NoError(t, newSource(t, srv.URL).Enrich(ctx, &a))
	assert.Empty(t, a.Exceptions)
	assert.Empty(t, a.Title)
}

// A scope cannot send one service's issue to another service's repository:
// the issue's own service must be the scope's.
func TestEnrichServiceMismatch(t *testing.T) {
	api := &fakeAPI{t: t, issue: fixture(t, "issue.json")}
	srv := httptest.NewServer(api)
	defer srv.Close()
	s := newSource(t, srv.URL)
	a := newAlert()
	a.Project = "billing-api"
	err := s.Enrich(context.Background(), &a)
	require.ErrorIs(t, err, alerts.ErrIgnored)
	assert.ErrorContains(t, err, `belongs to service "email-api-py", not to "billing-api"`)

	a = newAlert()
	a.Project = "Email-API-py"
	require.NoError(t, s.Enrich(context.Background(), &a), "compared without case")
}

// The answer must be about the issue kōjō asked for: an answer about
// another issue, or about none, fills nothing in and is an error the core
// reads as an issue it could not read.
func TestEnrichAnswerForAnotherIssue(t *testing.T) {
	for name, id := range map[string]any{"another issue": "00000000-0000-0000-0000-000000000009", "no ID": nil} {
		t.Run(name, func(t *testing.T) {
			api := &fakeAPI{t: t, issue: editedIssue(t, func(_ map[string]any, doc map[string]any) {
				doc["data"].(map[string]any)["id"] = id
			})}
			srv := httptest.NewServer(api)
			defer srv.Close()
			a := newAlert()
			err := newSource(t, srv.URL).Enrich(context.Background(), &a)
			require.ErrorIs(t, err, alerts.ErrOtherIssue)
			assert.NotErrorIs(t, err, alerts.ErrIgnored)
			assert.Empty(t, a.Title)
			assert.Empty(t, a.Exceptions)
			assert.Equal(t, "issue could not be read: the API answered about another issue", alerts.Unread(err))
		})
	}
	// The same ID in capitals is the same issue.
	api := &fakeAPI{t: t, issue: editedIssue(t, func(_ map[string]any, doc map[string]any) {
		doc["data"].(map[string]any)["id"] = strings.ToUpper(issueID)
	})}
	srv := httptest.NewServer(api)
	defer srv.Close()
	a := newAlert()
	require.NoError(t, newSource(t, srv.URL).Enrich(context.Background(), &a))
}

func TestEnrichErrors(t *testing.T) {
	api := &fakeAPI{t: t, issue: fixture(t, "issue.json")}
	srv := httptest.NewServer(api)
	defer srv.Close()
	ctx := context.Background()

	api.status = http.StatusForbidden
	a := newAlert()
	err := newSource(t, srv.URL).Enrich(ctx, &a)
	require.ErrorContains(t, err, "error_tracking_read")
	assert.NotErrorIs(t, err, alerts.ErrIgnored)
	assert.NotContains(t, err.Error(), appKey)
	assert.NotContains(t, err.Error(), apiKey)

	api.status = 0
	other := newAlert()
	other.IssueID = "00000000-0000-0000-0000-000000000009"
	require.ErrorContains(t, newSource(t, srv.URL).Enrich(ctx, &other), "404")

	odd := newAlert()
	odd.IssueID = "../../v1/validate"
	require.ErrorContains(t, newSource(t, srv.URL).Enrich(ctx, &odd), "is not an issue ID")

	api.status = http.StatusInternalServerError
	a = newAlert()
	require.ErrorContains(t, newSource(t, srv.URL).Enrich(ctx, &a), "500")
	assert.Empty(t, a.Title, "nothing is filled in from a failed call")

	api.status = 0
	api.issue = []byte("{")
	require.Error(t, newSource(t, srv.URL).Enrich(ctx, &a))
}

func TestFrameTexts(t *testing.T) {
	// The frames of one sample in several languages, as stack traces print
	// them, without a location in the repository.
	frames := []map[string]any{
		{"text": "main.handler(0xc000123456)\n\t/go/src/app/main.go:42 +0x1d"},
		{"text": "at com.acme.cart.Cart.total(Cart.java:42)"},
		{"text": "at total (/app/src/cart.js:42:13)"},
		{"text": "at /app/src/cart.js:7:1"},
		{"text": "/app/models/cart.rb:42:in 'total'"},
		{"text": "at Foo.bar(Native Method)"},
		{"text": strings.Repeat("x", 2000)},
	}
	api := &fakeAPI{t: t, issue: editedIssue(t, func(_, doc map[string]any) {
		sm := doc["included"].([]any)[1].(map[string]any)["attributes"].(map[string]any)
		sm["error_stack"].(map[string]any)["frames"] = frames
		delete(sm, "links")
	})}
	srv := httptest.NewServer(api)
	defer srv.Close()
	a := newAlert()
	require.NoError(t, newSource(t, srv.URL).Enrich(context.Background(), &a))
	got := a.Exceptions[0].Frames
	require.Len(t, got, len(frames))
	// Oldest first: the last of Datadog's list comes first.
	want := []alerts.Frame{
		{Function: strings.Repeat("x", 500) + "…", ContextLine: -1},
		{Function: "at Foo.bar(Native Method)", ContextLine: -1},
		{File: "/app/models/cart.rb", Function: "total", Line: 42, ContextLine: -1},
		{File: "/app/src/cart.js", Line: 7, ContextLine: -1},
		{File: "/app/src/cart.js", Function: "total", Line: 42, ContextLine: -1},
		{File: "Cart.java", Function: "com.acme.cart.Cart.total", Line: 42, ContextLine: -1},
		{File: "/go/src/app/main.go", Function: "main.handler", Line: 42, ContextLine: -1},
	}
	assert.Equal(t, want, got)
}

// A long stack keeps the frames that raised, and long source lines are cut.
func TestFrameBounds(t *testing.T) {
	var frames []map[string]any
	for i := range 150 {
		frames = append(frames, map[string]any{"text": "at f (/app/x.js:" + strings.Repeat("1", 1) + ":1)",
			"git_file_location": map[string]any{"filepath": "src/f.js", "first_line": i + 1},
			"code_snippet":      map[string]any{"lines": []string{strings.Repeat("y", 900)}, "offset": i + 1}})
	}
	api := &fakeAPI{t: t, issue: editedIssue(t, func(_, doc map[string]any) {
		doc["included"].([]any)[1].(map[string]any)["attributes"].(map[string]any)["error_stack"].(map[string]any)["frames"] = frames
	})}
	srv := httptest.NewServer(api)
	defer srv.Close()
	a := newAlert()
	require.NoError(t, newSource(t, srv.URL).Enrich(context.Background(), &a))
	got := a.Exceptions[0].Frames
	require.Len(t, got, 100)
	assert.Equal(t, 1, got[99].Line, "the top of the stack is kept, last")
	assert.Equal(t, 100, got[0].Line)
	assert.Equal(t, 0, got[0].ContextLine)
	assert.Len(t, got[0].Context[0], 500+len("…"))
}

func TestCheck(t *testing.T) {
	api := &fakeAPI{t: t}
	srv := httptest.NewServer(api)
	defer srv.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	s := newSource(t, srv.URL, datadog.WithClock(func() time.Time { return now }))
	require.NoError(t, s.Check(ctx))
	assert.Equal(t, []string{"GET /api/v1/validate", "POST /api/v2/error-tracking/issues/search"}, api.calls)
	assert.Equal(t, map[string]any{"data": map[string]any{"type": "search_request", "attributes": map[string]any{
		"query": "service:kojo-doctor-probe", "from": float64(now.Add(-time.Minute).UnixMilli()), "to": float64(now.UnixMilli()),
		"persona": "ALL"}}}, api.search, "a search that finds nothing")

	t.Run("a key without error_tracking_read", func(t *testing.T) {
		api.searchStatus = http.StatusForbidden
		defer func() { api.searchStatus = 0 }()
		err := s.Check(ctx)
		require.ErrorContains(t, err, "the application key cannot read Error Tracking (HTTP 403)")
		assert.ErrorContains(t, err, "error_tracking_read")
	})

	t.Run("a wrong application key", func(t *testing.T) {
		bad, err := datadog.New(config.Datadog{BaseURL: srv.URL, APIKey: apiKey, AppKey: "wrong", WebhookSecret: secret})
		require.NoError(t, err)
		require.ErrorContains(t, bad.Check(ctx), "error_tracking_read")
	})

	t.Run("a wrong API key", func(t *testing.T) {
		bad, err := datadog.New(config.Datadog{BaseURL: srv.URL, APIKey: "wrong", AppKey: appKey, WebhookSecret: secret})
		require.NoError(t, err)
		err = bad.Check(ctx)
		require.ErrorContains(t, err, "the API key was refused (HTTP 403)")
		assert.NotContains(t, err.Error(), "wrong")
	})

	t.Run("Datadog is down", func(t *testing.T) {
		api.status = http.StatusServiceUnavailable
		defer func() { api.status = 0 }()
		require.ErrorContains(t, s.Check(ctx), "HTTP 503")
	})

	_, err := datadog.New(config.Datadog{APIKey: apiKey, AppKey: appKey})
	require.Error(t, err, "a webhook secret is required")
}

// The keys go to the API's address, in headers, and nowhere else.
// A redirect is not followed: Go's client would send DD-API-KEY and
// DD-APPLICATION-KEY on to the address the redirect names, whatever its
// host. The other host gets no request at all, and the answer is an error,
// with the client the tests pass in as with New's own.
func TestRedirectsAreNotFollowed(t *testing.T) {
	var mu sync.Mutex
	var got []http.Header
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Clone())
		mu.Unlock()
		_, _ = w.Write([]byte(`{"valid":true,"data":[]}`))
	}))
	defer other.Close()
	// The other server under another host name than the redirecting one.
	elsewhere := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere+r.URL.RequestURI(), status)
		}))
		ctx := context.Background()
		for _, s := range []*datadog.Source{
			newSource(t, redirect.URL),
			func() *datadog.Source {
				s, err := datadog.New(config.Datadog{BaseURL: redirect.URL, APIKey: apiKey, AppKey: appKey, WebhookSecret: secret})
				require.NoError(t, err)
				return s
			}(),
		} {
			a := newAlert()
			err := s.Enrich(ctx, &a)
			require.ErrorContains(t, err, strconv.Itoa(status), "a redirect is an answer kōjō does not take")
			require.ErrorContains(t, s.Check(ctx), strconv.Itoa(status))
		}
		redirect.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, got, "the redirect's target got no request, so no key")
}

func TestKeysStayInHeaders(t *testing.T) {
	var seen []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.URL.String(), string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	s := newSource(t, srv.URL)
	a := newAlert()
	_ = s.Enrich(context.Background(), &a)
	_ = s.Check(context.Background())
	for _, v := range seen {
		assert.NotContains(t, v, apiKey)
		assert.NotContains(t, v, appKey)
		assert.NotContains(t, v, secret)
	}
}
