package teams

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	testAppID    = "c9e8c047-2a74-40a2-b28a-b162d5f5327c"
	testPassword = "s3cr3t-app-password"
	testTenant   = "72f988bf-86f1-41af-91ab-2d7cd011db47"
	testIssuer   = "https://api.botframework.com"

	botID     = "28:" + testAppID
	anaID     = "29:1XJKJMvc5GBtc2JwZq0oj8tHZmzrQgFmB39ATiQWA85g"
	anaAAD    = "7faf8ab2-3d56-4244-b585-20c8a42ed2b8"
	viID      = "29:1bSnHZ7Js2STWrgk6ScEErLk1Lp2zQuD5H2qQ960rtvs"
	teamID    = "19:693ecdb923ac4458a5c23661b505fc84@thread.tacv2"
	channelID = "19:aebd0ad4d6ab42c8b9ed19c251c2fc37@thread.tacv2"
	personal  = "a:17I0kl9EkpE1O9PH5TWrzrLNwnWWcfrU7QZjKR0WSfOpzbfcAg2IaydGElSo10tVr4C7"
)

// Signing keys are slow to make, so the tests share three: two the fake
// Bot Connector publishes at one time or another, and one it never does.
var (
	keyOne   = sync.OnceValue(func() *rsa.PrivateKey { return mustKey() })
	keyTwo   = sync.OnceValue(func() *rsa.PrivateKey { return mustKey() })
	keyRogue = sync.OnceValue(func() *rsa.PrivateKey { return mustKey() })
)

func mustKey() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}

// published is one entry of the fake key set.
type published struct {
	kid          string
	key          *rsa.PrivateKey
	endorsements []string
}

// sent is one call the adapter made to the fake Bot Connector.
type sent struct {
	Method       string
	Conversation string
	ActivityID   string // of an update
	Token        string
	Activity     map[string]any
	Raw          []byte
}

// world is the Microsoft side of the tests: the Entra ID token endpoint,
// the Bot Connector's OpenID metadata and key set, and the Bot Connector
// REST API, all in one process.
type world struct {
	t         *testing.T
	login     *httptest.Server
	connector *httptest.Server

	mu            sync.Mutex
	keys          []published
	algs          []string
	issuer        string
	keysDown      bool
	keyFetches    int
	tokenRequests int
	tokenForms    []url.Values
	tokenLife     int // expires_in of issued tokens
	tokenError    string
	validTokens   map[string]bool
	rejectTokens  bool                      // the connector refuses every token
	members       map[string]map[string]any // by user ID
	calls         []sent
	failures      []failure // answers the connector gives before it works again
	nextID        int
}

// failure is one scripted answer of the fake Bot Connector.
type failure struct {
	status     int
	retryAfter string
	body       string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{
		t:           t,
		algs:        []string{"RS256"},
		issuer:      testIssuer,
		tokenLife:   3600,
		validTokens: map[string]bool{},
		members:     map[string]map[string]any{},
		keys:        []published{{kid: "key-one", key: keyOne(), endorsements: []string{"msteams", "webchat"}}},
	}

	login := http.NewServeMux()
	login.HandleFunc("POST /{tenant}/oauth2/v2.0/token", w.serveToken)
	login.HandleFunc("GET /v1/.well-known/openidconfiguration", w.serveMetadata)
	login.HandleFunc("GET /v1/.well-known/keys", w.serveKeys)
	w.login = httptest.NewServer(login)
	t.Cleanup(w.login.Close)

	connector := http.NewServeMux()
	connector.HandleFunc("POST /v3/conversations/{conversation}/activities", w.serveSend)
	connector.HandleFunc("PUT /v3/conversations/{conversation}/activities/{activity}", w.serveUpdate)
	connector.HandleFunc("GET /v3/conversations/{conversation}/members/{user}", w.serveMember)
	w.connector = httptest.NewServer(connector)
	t.Cleanup(w.connector.Close)
	return w
}

func (w *world) serveToken(rw http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tokenRequests++
	form := r.PostForm
	form.Set("tenant", r.PathValue("tenant"))
	w.tokenForms = append(w.tokenForms, form)

	rw.Header().Set("Content-Type", "application/json")
	if w.tokenError != "" || form.Get("client_id") != testAppID || form.Get("client_secret") != testPassword || form.Get("grant_type") != "client_credentials" {
		code := w.tokenError
		if code == "" {
			code = "invalid_client"
		}
		rw.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"error":             code,
			"error_description": "AADSTS7000215: Invalid client secret provided.\r\nTrace ID: 0000\r\nCorrelation ID: 1111",
		})
		return
	}
	token := fmt.Sprintf("access-token-%d", w.tokenRequests)
	w.validTokens[token] = true
	_ = json.NewEncoder(rw).Encode(map[string]any{"token_type": "Bearer", "expires_in": w.tokenLife, "ext_expires_in": w.tokenLife, "access_token": token})
}

func (w *world) serveMetadata(rw http.ResponseWriter, _ *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.keysDown {
		http.Error(rw, "down", http.StatusServiceUnavailable)
		return
	}
	_ = json.NewEncoder(rw).Encode(map[string]any{
		"issuer":                                w.issuer,
		"authorization_endpoint":                "https://invalid.botframework.com",
		"jwks_uri":                              w.login.URL + "/v1/.well-known/keys",
		"id_token_signing_alg_values_supported": w.algs,
	})
}

func (w *world) serveKeys(rw http.ResponseWriter, _ *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.keysDown {
		http.Error(rw, "down", http.StatusServiceUnavailable)
		return
	}
	w.keyFetches++
	keys := make([]map[string]any, 0, len(w.keys))
	for _, k := range w.keys {
		pub := k.key.PublicKey
		keys = append(keys, map[string]any{
			"kty": "RSA", "use": "sig", "kid": k.kid, "x5t": k.kid,
			"n":            base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e":            base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
			"endorsements": k.endorsements,
		})
	}
	_ = json.NewEncoder(rw).Encode(map[string]any{"keys": keys})
}

// authorized checks the bearer token of a connector call and plays the next
// scripted failure. It reports whether the call may go on.
func (w *world) authorized(rw http.ResponseWriter, r *http.Request) (token string, ok bool) {
	token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !w.validTokens[token] || w.rejectTokens {
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(rw, `{"error":{"code":"Unauthorized","message":"Authorization has been denied for this request."}}`)
		return token, false
	}
	if len(w.failures) > 0 {
		f := w.failures[0]
		w.failures = w.failures[1:]
		if f.retryAfter != "" {
			rw.Header().Set("Retry-After", f.retryAfter)
		}
		rw.WriteHeader(f.status)
		_, _ = io.WriteString(rw, f.body)
		return token, false
	}
	return token, true
}

func (w *world) record(r *http.Request, token string) sent {
	raw, _ := io.ReadAll(r.Body)
	call := sent{Method: r.Method, Conversation: r.PathValue("conversation"), ActivityID: r.PathValue("activity"), Token: token, Raw: raw}
	_ = json.Unmarshal(raw, &call.Activity)
	w.calls = append(w.calls, call)
	return call
}

func (w *world) serveSend(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	token, ok := w.authorized(rw, r)
	if !ok {
		return
	}
	w.record(r, token)
	w.nextID++
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(rw).Encode(map[string]string{"id": fmt.Sprintf("18000000000%02d", w.nextID)})
}

func (w *world) serveUpdate(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	token, ok := w.authorized(rw, r)
	if !ok {
		return
	}
	call := w.record(r, token)
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(map[string]string{"id": call.ActivityID})
}

func (w *world) serveMember(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	token, ok := w.authorized(rw, r)
	if !ok {
		return
	}
	w.calls = append(w.calls, sent{Method: r.Method, Conversation: r.PathValue("conversation"), Token: token})
	m, found := w.members[r.PathValue("user")]
	if !found {
		rw.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(rw, `{"error":{"code":"MemberNotFoundInConversation","message":"The user is not a member of the conversation."}}`)
		return
	}
	_ = json.NewEncoder(rw).Encode(m)
}

// addMember puts a user on every roster.
func (w *world) addMember(id, name, email, upn string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := map[string]any{"id": id, "name": name, "tenantId": testTenant, "userRole": "user"}
	if email != "" {
		m["email"] = email
	}
	if upn != "" {
		m["userPrincipalName"] = upn
	}
	w.members[id] = m
}

func (w *world) fail(f ...failure) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failures = append(w.failures, f...)
}

func (w *world) set(change func(*world)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	change(w)
}

// sentCalls returns the calls with one of the methods, or all of them.
func (w *world) sentCalls(methods ...string) []sent {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []sent
	for _, c := range w.calls {
		if len(methods) == 0 || strings.Contains(strings.Join(methods, " "), c.Method) {
			out = append(out, c)
		}
	}
	return out
}

func (w *world) counts() (tokens, keyFetches int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tokenRequests, w.keyFetches
}

// config is the kojo.yaml section that points an adapter at this world.
func (w *world) config() config.Teams {
	return config.Teams{
		AppID:             testAppID,
		AppPassword:       testPassword,
		TenantID:          testTenant,
		ServiceURL:        w.connector.URL,
		LoginURL:          w.login.URL,
		OpenIDMetadataURL: w.login.URL + "/v1/.well-known/openidconfiguration",
	}
}

// syncBuffer collects log output from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// bot is an adapter wired to a world, with everything it logged.
type bot struct {
	*Adapter
	world *world
	logs  *syncBuffer
	rec   *recorder
	route http.Handler
}

// newBot builds an adapter against the world. change may adjust the config.
func newBot(t *testing.T, w *world, change ...func(*config.Teams)) *bot {
	t.Helper()
	cfg := w.config()
	for _, c := range change {
		c(&cfg)
	}
	logs := &syncBuffer{}
	a, err := New(cfg, WithLogger(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	require.NoError(t, err)
	a.retryDelay, a.maxPause = time.Millisecond, 20*time.Millisecond
	a.ackBudget = 5 * time.Second
	rec := &recorder{}
	return &bot{Adapter: a, world: w, logs: logs, rec: rec, route: a.Routes(rec)[MessagesPath]}
}

// tokenOptions change the token an activity is delivered with.
type tokenOptions struct {
	key      *rsa.PrivateKey
	kid      string
	method   jwt.SigningMethod
	claims   func(jwt.MapClaims)
	hmacKey  []byte
	noBearer bool
	raw      string // sent instead of a signed token
}

// signed makes the bearer token the Bot Connector would send with an
// activity for serviceURL.
func (b *bot) signed(serviceURL string, o tokenOptions) string {
	b.world.t.Helper()
	now := b.now()
	claims := jwt.MapClaims{
		"iss":        testIssuer,
		"aud":        testAppID,
		"serviceurl": serviceURL,
		"nbf":        now.Add(-time.Minute).Unix(),
		"exp":        now.Add(time.Hour).Unix(),
	}
	if o.claims != nil {
		o.claims(claims)
	}
	if o.key == nil {
		o.key = keyOne()
	}
	if o.kid == "" {
		o.kid = "key-one"
	}
	if o.method == nil {
		o.method = jwt.SigningMethodRS256
	}
	token := jwt.NewWithClaims(o.method, claims)
	token.Header["kid"] = o.kid
	var key any = o.key
	if o.hmacKey != nil {
		key = o.hmacKey
	}
	s, err := token.SignedString(key)
	require.NoError(b.world.t, err)
	return s
}

// deliver posts an activity to the adapter's messaging endpoint the way the
// Bot Connector does, and returns the response.
func (b *bot) deliver(act map[string]any, opts ...tokenOptions) *httptest.ResponseRecorder {
	b.world.t.Helper()
	var o tokenOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if _, ok := act["serviceUrl"]; !ok {
		act["serviceUrl"] = b.world.connector.URL + "/"
	}
	body, err := json.Marshal(act)
	require.NoError(b.world.t, err)
	req := httptest.NewRequest(http.MethodPost, MessagesPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	switch {
	case o.noBearer:
	case o.raw != "":
		req.Header.Set("Authorization", "Bearer "+o.raw)
	default:
		serviceURL, _ := act["serviceUrl"].(string)
		req.Header.Set("Authorization", "Bearer "+b.signed(serviceURL, o))
	}
	rr := httptest.NewRecorder()
	b.route.ServeHTTP(rr, req)
	return rr
}

// thread is the chat.Thread an activity of the conversation gives.
func (b *bot) thread(conversationID string) chat.Thread {
	t := chat.Thread{Surface: Surface, Channel: conversationID + "|" + b.world.connector.URL + "/"}
	if _, root, ok := strings.Cut(conversationID, ";messageid="); ok {
		t.ThreadID = root
	}
	return t
}

// channelMessage is a message in a channel thread, as Teams sends it.
func channelMessage(id, root, text string, entities ...map[string]any) map[string]any {
	if entities == nil {
		entities = []map[string]any{}
	}
	return map[string]any{
		"type":      "message",
		"id":        id,
		"timestamp": "2026-12-02T10:00:00.000Z",
		"channelId": "msteams",
		"from":      map[string]any{"id": anaID, "name": "Ana Ruiz", "aadObjectId": anaAAD},
		"conversation": map[string]any{
			"isGroup": true, "conversationType": "channel", "tenantId": testTenant,
			"id": channelID + ";messageid=" + root,
		},
		"recipient":  map[string]any{"id": botID, "name": "kojo"},
		"textFormat": "plain",
		"text":       text,
		"entities":   append(entities, map[string]any{"type": "clientInfo", "locale": "en-US", "platform": "Web"}),
		"channelData": map[string]any{
			"teamsChannelId": channelID, "teamsTeamId": teamID,
			"channel": map[string]any{"id": channelID}, "team": map[string]any{"id": teamID}, "tenant": map[string]any{"id": testTenant},
		},
		"locale": "en-US",
	}
}

// personalMessage is a message in the personal chat with the bot.
func personalMessage(id, text string) map[string]any {
	return map[string]any{
		"type":         "message",
		"id":           id,
		"channelId":    "msteams",
		"from":         map[string]any{"id": anaID, "name": "Ana Ruiz", "aadObjectId": anaAAD},
		"conversation": map[string]any{"conversationType": "personal", "tenantId": testTenant, "id": personal},
		"recipient":    map[string]any{"id": botID, "name": "kojo"},
		"textFormat":   "plain",
		"text":         text,
		"channelData":  map[string]any{"tenant": map[string]any{"id": testTenant}},
	}
}

// botMention is the entity Teams adds for "<at>kojo</at>".
func botMention() map[string]any {
	return map[string]any{"type": "mention", "mentioned": map[string]any{"id": botID, "name": "kojo"}, "text": "<at>kojo</at>"}
}

// recorder is a chat.Handler that keeps what it receives.
type recorder struct {
	mu       sync.Mutex
	messages []chat.Incoming
	actions  []chat.Action
	err      error // returned by both methods when set
}

func (r *recorder) OnMessage(_ context.Context, m chat.Incoming) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.messages = append(r.messages, m)
	return nil
}

func (r *recorder) OnAction(_ context.Context, a chat.Action) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.actions = append(r.actions, a)
	return nil
}

func (r *recorder) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *recorder) got() ([]chat.Incoming, []chat.Action) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chat.Incoming(nil), r.messages...), append([]chat.Action(nil), r.actions...)
}

// mustJSON is v as JSON text.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// newEvilServer is a host that is not Teams. It reports every Authorization
// header it is sent, and returns its URL.
func newEvilServer(t *testing.T, got func(authorization string)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got(r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"id":"1"}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
