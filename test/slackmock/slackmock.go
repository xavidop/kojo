// Package slackmock is a stand-in for Slack, for tests and the local dev
// stacks. It does three things:
//
//   - It serves the part of the Slack Web API the kōjō Slack adapter calls
//     (auth.test, chat.postMessage, chat.update, users.info,
//     conversations.open, apps.connections.open) under /api/, and records
//     every message kōjō posts.
//   - It plays the users: it sends mentions, direct messages and button
//     clicks to kōjō, as signed HTTP requests to /slack/events and
//     /slack/interactive, or over Socket Mode when the adapter has opened a
//     connection.
//   - It exposes a small control API under /mock/ so that shell scripts and
//     end-to-end tests can drive it over HTTP.
//
// Point the adapter at it with chat.slack.api_url: <mock URL>/api/.
package slackmock

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// The mock's fixed identities.
const (
	// BotUserID is the user ID of the kōjō bot, as auth.test reports it.
	BotUserID = "U0KOJOBOT"
	// BotID is the bot ID of the kōjō bot.
	BotID = "B0KOJOBOT"
	// TeamID is the workspace.
	TeamID = "T0SLACKMOCK"
	// AppID is the Slack app.
	AppID = "A0SLACKMOCK"
)

// Options configure a Mock. The zero value works: it accepts any token and
// can deliver events once SetKojoURL has been called or a Socket Mode
// connection is open.
type Options struct {
	// SigningSecret signs the requests sent to kōjō. It must be the adapter's
	// signing_secret.
	SigningSecret string
	// KojoURL is kōjō's base URL (http://localhost:8080). Events go to
	// KojoURL + /slack/events, clicks to KojoURL + /slack/interactive.
	KojoURL string
	// BotToken, when set, is the only bot token the Web API accepts.
	BotToken string
	// AppToken, when set, is the only app-level token apps.connections.open
	// accepts. Any xapp- token is accepted otherwise.
	AppToken string
	// Users are the people of the workspace. A user who sends a message
	// without being listed is added with a made-up name and email.
	Users []User
	// Logger receives one line per API call and delivery. Default: discard.
	Logger *slog.Logger
	// HTTPClient delivers events to kōjō. Default: a client with a 10 second
	// timeout.
	HTTPClient *http.Client
	// PingInterval is how often a Socket Mode connection is pinged.
	// Default: 5 seconds.
	PingInterval time.Duration
	// AckTimeout is how long a Socket Mode envelope may go unacknowledged
	// before the delivery fails. Default: 3 seconds, as Slack.
	AckTimeout time.Duration
}

// User is a member of the mock workspace.
type User struct {
	ID string `json:"id"`
	// Name is the handle; RealName the full name. users.info reports
	// RealName as the display name too.
	Name     string `json:"name"`
	RealName string `json:"real_name,omitempty"`
	Email    string `json:"email,omitempty"`
}

// Message is a message kōjō posted, in its current state: chat.update
// replaces Text and Blocks and counts in Updates.
type Message struct {
	Channel string `json:"channel"`
	TS      string `json:"ts"`
	// ThreadTS is the root of the thread the message is in; empty for a
	// top-level message.
	ThreadTS string `json:"thread_ts,omitempty"`
	// Text is the top-level text, mrkdwn.
	Text string `json:"text"`
	// Blocks is the Block Kit JSON as kōjō sent it.
	Blocks json.RawMessage `json:"blocks,omitempty"`
	// BlockText is the text of the header, section and context blocks, one
	// per line: what a person reads.
	BlockText string `json:"block_text,omitempty"`
	// Buttons are the buttons of the message's actions blocks.
	Buttons []Button `json:"buttons,omitempty"`
	// Updates counts the chat.update calls on the message.
	Updates int `json:"updates"`
}

// Button is a button on a message.
type Button struct {
	BlockID  string `json:"block_id"`
	ActionID string `json:"action_id"`
	Value    string `json:"value"`
	Label    string `json:"label"`
	Style    string `json:"style,omitempty"`
}

// Sent describes a message the mock sent to kōjō on behalf of a user.
type Sent struct {
	// EventID is the Events API event ID; Redeliver takes it.
	EventID string `json:"event_id"`
	Channel string `json:"channel"`
	// TS is the message's timestamp, which is also its ID.
	TS string `json:"ts"`
	// ThreadTS is set when the message was a reply in a thread.
	ThreadTS string `json:"thread_ts,omitempty"`
}

// Mock is the Slack mock. It is an http.Handler; Start serves it on a local
// port for tests.
type Mock struct {
	opts   Options
	log    *slog.Logger
	client *http.Client
	mux    *http.ServeMux

	mu       sync.Mutex
	kojoURL  string
	seq      int64
	users    map[string]User
	calls    map[string]int     // Web API method → number of calls
	posted   []*stored          // messages kōjō posted, in order
	byRef    map[string]*stored // channel + "/" + ts → every message, users' included
	events   map[string]event   // event ID → what was delivered
	tickets  map[string]bool    // unused Socket Mode tickets
	sockets  []*socket
	pending  map[string]chan struct{} // envelope ID → closed on ack
	server   *httptest.Server
	shutdown bool
}

// stored is a message in a conversation.
type stored struct {
	Message
	fromBot bool
	user    string
}

// event is a delivered Events API event, kept for Redeliver.
type event struct {
	body []byte
}

// New returns a mock with no messages.
func New(opts Options) *Mock {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = 5 * time.Second
	}
	if opts.AckTimeout <= 0 {
		opts.AckTimeout = 3 * time.Second
	}
	m := &Mock{
		opts:    opts,
		log:     opts.Logger,
		client:  opts.HTTPClient,
		kojoURL: strings.TrimRight(opts.KojoURL, "/"),
		users:   map[string]User{},
		calls:   map[string]int{},
		byRef:   map[string]*stored{},
		events:  map[string]event{},
		tickets: map[string]bool{},
		pending: map[string]chan struct{}{},
	}
	for _, u := range opts.Users {
		m.users[u.ID] = u
	}
	m.mux = http.NewServeMux()
	m.mux.HandleFunc("/api/{method}", m.serveAPI)
	m.mux.HandleFunc("GET /socket", m.serveSocket)
	m.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	m.registerControl()
	return m
}

// ServeHTTP serves the Web API (/api/), the Socket Mode endpoint (/socket),
// the control API (/mock/) and /healthz.
func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

// Start serves the mock on a local port and returns its base URL. Call Close
// when done.
func (m *Mock) Start() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.server == nil {
		m.server = httptest.NewServer(m)
	}
	return m.server.URL
}

// URL is the base URL of a started mock, empty before Start.
func (m *Mock) URL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.server == nil {
		return ""
	}
	return m.server.URL
}

// APIURL is the value for the adapter's api_url: URL() + "/api/".
func (m *Mock) APIURL() string {
	if u := m.URL(); u != "" {
		return u + "/api/"
	}
	return ""
}

// Close drops the Socket Mode connections and stops the server Start began.
func (m *Mock) Close() {
	m.mu.Lock()
	m.shutdown = true
	sockets, server := m.sockets, m.server
	m.sockets, m.server = nil, nil
	m.mu.Unlock()

	for _, s := range sockets {
		s.close()
	}
	if server != nil {
		server.Close()
	}
}

// SetKojoURL sets kōjō's base URL, for when it is not known at New.
func (m *Mock) SetKojoURL(u string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kojoURL = strings.TrimRight(u, "/")
}

// AddUser adds a user to the workspace, or replaces the one with the same ID.
func (m *Mock) AddUser(u User) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.users[u.ID] = u
}

// Messages returns the messages kōjō posted, oldest first, each in its
// current state.
func (m *Mock) Messages() []Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Message, 0, len(m.posted))
	for _, s := range m.posted {
		out = append(out, s.Message)
	}
	return out
}

// Message returns one message kōjō posted.
func (m *Mock) Message(channel, ts string) (Message, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byRef[refKey(channel, ts)]
	if !ok || !s.fromBot {
		return Message{}, false
	}
	return s.Message, true
}

// APICalls is how many times kōjō called a Web API method, such as
// "users.info".
func (m *Mock) APICalls(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[method]
}

// Reset forgets every message, event and call count. Users and connections
// stay.
func (m *Mock) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.posted = nil
	m.calls = map[string]int{}
	m.byRef = map[string]*stored{}
	m.events = map[string]event{}
}

// DMChannel is the ID of the direct message conversation between the bot and
// a user: SendDM posts there and conversations.open returns it.
func DMChannel(userID string) string {
	if len(userID) > 1 && (userID[0] == 'U' || userID[0] == 'W') {
		return "D" + userID[1:]
	}
	return "D" + userID
}

// Sign computes the X-Slack-Signature of a request body: "v0=" and the
// HMAC-SHA256 of "v0:<timestamp>:<body>" keyed with the signing secret.
func Sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + timestamp + ":"))
	mac.Write(body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// nextTS returns a new message timestamp, later than every earlier one. The
// caller holds the lock.
func (m *Mock) nextTS() string {
	m.seq++
	return fmt.Sprintf("%d.%06d", time.Now().Unix(), m.seq)
}

// user returns a user, adding a made-up one for an unknown ID. The caller
// holds the lock.
func (m *Mock) user(id string) User {
	if u, ok := m.users[id]; ok {
		return u
	}
	handle := strings.ToLower(id)
	u := User{ID: id, Name: handle, RealName: handle, Email: handle + "@slackmock.test"}
	m.users[id] = u
	return u
}

func refKey(channel, ts string) string { return channel + "/" + ts }

// randomID returns n random bytes in hex.
func randomID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}
