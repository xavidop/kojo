// Package discordmock is a stand-in for Discord, for tests. It does three
// things:
//
//   - It serves the part of the Discord HTTP API the kōjō Discord adapter
//     calls, under /api/v10: the bot's user and application, the gateway
//     URL, a server with its roles and members, messages (create, edit),
//     DM channels and the interaction endpoints. It records every message
//     kōjō posts and can answer a route with 429 on request.
//   - It is the gateway: a WebSocket at /gateway that says Hello, takes
//     Identify, Resume and heartbeats, numbers and replays events, and can
//     drop the connection, ask for a reconnect or invalidate the session.
//   - It plays the users: it sends mentions, replies, direct messages and
//     button clicks as gateway events, and checks that a click is
//     acknowledged within Discord's deadline.
//
// Point the adapter at it with chat.discord.api_url: <mock URL>/api.
package discordmock

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The mock's fixed identities.
const (
	// BotUserID is the user ID of the kōjō bot.
	BotUserID = "900000000000000001"
	// BotUsername is the bot's username.
	BotUsername = "kojo"
	// ApplicationID is the application the bot belongs to.
	ApplicationID = "900000000000000002"
	// GuildID is the server, unless Options.Guild names another.
	GuildID = "100000000000000001"
)

// Gateway intents the mock knows about.
const (
	IntentGuildMembers   = 1 << 1 // privileged
	IntentGuildPresences = 1 << 8 // privileged
	IntentGuildMessages  = 1 << 9
	IntentDirectMessages = 1 << 12
	IntentMessageContent = 1 << 15 // privileged
)

// Options configure a Mock. The zero value works: one server without roles
// or members, any bot token accepted.
type Options struct {
	// BotToken, when set, is the only bot token the API and the gateway
	// accept.
	BotToken string
	// Guild is the server. Its ID defaults to GuildID.
	Guild Guild
	// Users are the people the mock knows. A user sends messages and
	// clicks; one with Outside set is not a member of the server.
	Users []User
	// HeartbeatInterval is what Hello announces. Default: 45 seconds, as
	// Discord.
	HeartbeatInterval time.Duration
	// InteractionDeadline is how long a click may go unanswered before
	// ClickButton fails. Default: 3 seconds, as Discord.
	InteractionDeadline time.Duration
	// AllowedIntents are the privileged intents the bot may identify
	// with. Default: none, as for an application that enabled none.
	AllowedIntents int
	// Logger receives one line per API call and gateway event. Default:
	// discard.
	Logger *slog.Logger
}

// Guild is a server.
type Guild struct {
	ID    string
	Name  string
	Roles []Role
}

// Role is a role of the server.
type Role struct {
	ID   string
	Name string
}

// User is a Discord user and, unless Outside is set, a member of the server.
type User struct {
	ID         string
	Username   string
	GlobalName string
	// Nick is the member's nickname in the server.
	Nick string
	// Roles are the IDs of the member's roles.
	Roles []string
	// Outside marks a user who is not a member of the server.
	Outside bool
	// Bot marks a bot account.
	Bot bool
}

// Button is a button of a posted message.
type Button struct {
	Label    string
	CustomID string
	Style    int
}

// Message is a message kōjō posted, as it is now (after edits).
type Message struct {
	ID        string
	ChannelID string
	Content   string
	// ReplyTo is the message this one answers, when it was posted as a
	// reply to a message that exists.
	ReplyTo string
	// PingsReply is true when the reply notifies the author it answers.
	PingsReply bool
	// AllowedParse is allowed_mentions.parse as sent; nil when the
	// request carried no allowed_mentions.
	AllowedParse []string
	Buttons      []Button
	Flags        int
	// Edits counts how often the message was edited.
	Edits int
}

// Followup is a message sent for an interaction after it was acknowledged.
type Followup struct {
	InteractionID string
	Content       string
	Flags         int
}

// Identify is what the bot identified with.
type Identify struct {
	Intents int
	// Properties are the connection properties: os, browser, device.
	Properties map[string]string
}

// stored is a message of any author.
type stored struct {
	Message
	authorID string
	guildID  string // empty in a direct message
	// event is the gateway event of a user's message, kept to send it again.
	event map[string]any
}

// limit is a rate limit a test put on a route.
type limit struct {
	remaining  int // 429 answers left to give
	retryAfter time.Duration
	global     bool
}

// Mock is a fake Discord. Create it with New, start it with Start.
type Mock struct {
	opts Options
	log  *slog.Logger
	mux  *http.ServeMux
	srv  *httptest.Server

	mu        sync.Mutex
	users     map[string]User
	messages  []*stored
	byID      map[string]*stored
	dms       map[string]string // user ID → DM channel ID
	dmUsers   map[string]string // DM channel ID → user ID
	noHistory map[string]bool   // channels where replies are refused
	nextID    int64

	calls    map[string]int
	limits   map[string]*limit
	limited  map[string]int       // 429 answers given, per route
	exhaust  map[string]time.Time // route → closed until
	exhaustD map[string]time.Duration
	agents   []string // User-Agent headers seen

	sessionStarts     int // remaining; -1 means plenty
	sessionResetAfter time.Duration

	gw gatewayState

	pending   map[string]*pendingClick
	followups []Followup
}

// New creates a mock. Call Start to serve it, or mount it as an http.Handler.
func New(opts Options) *Mock {
	if opts.Guild.ID == "" {
		opts.Guild.ID = GuildID
	}
	if opts.Guild.Name == "" {
		opts.Guild.Name = "kojo test server"
	}
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = 45 * time.Second
	}
	if opts.InteractionDeadline <= 0 {
		opts.InteractionDeadline = 3 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	m := &Mock{
		opts:          opts,
		log:           opts.Logger,
		mux:           http.NewServeMux(),
		users:         map[string]User{},
		byID:          map[string]*stored{},
		dms:           map[string]string{},
		dmUsers:       map[string]string{},
		noHistory:     map[string]bool{},
		nextID:        200000000000000000,
		calls:         map[string]int{},
		limits:        map[string]*limit{},
		limited:       map[string]int{},
		exhaust:       map[string]time.Time{},
		exhaustD:      map[string]time.Duration{},
		sessionStarts: -1,
		pending:       map[string]*pendingClick{},
	}
	m.gw.ackHeartbeats = true
	m.gw.changed = make(chan struct{})
	for _, u := range opts.Users {
		m.users[u.ID] = u
	}
	m.registerAPI()
	m.mux.HandleFunc(gatewayPath, m.serveGateway)
	m.mux.HandleFunc(resumePath, m.serveGateway)
	return m
}

// ServeHTTP makes the mock an http.Handler.
func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

// Start serves the mock on a local port and returns its base URL.
func (m *Mock) Start() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.srv == nil {
		m.srv = httptest.NewServer(m)
	}
	return m.srv.URL
}

// URL is the mock's base URL, once started.
func (m *Mock) URL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.srv == nil {
		return ""
	}
	return m.srv.URL
}

// APIURL is the value for chat.discord.api_url.
func (m *Mock) APIURL() string { return m.URL() + "/api" }

// GatewayURL is the WebSocket URL GET /gateway/bot answers with.
func (m *Mock) GatewayURL() string {
	return "ws" + strings.TrimPrefix(m.URL(), "http") + gatewayPath
}

// ResumeURL is the resume_gateway_url of the Ready event. It differs from
// GatewayURL so that a test can tell which one a connection used.
func (m *Mock) ResumeURL() string {
	return "ws" + strings.TrimPrefix(m.URL(), "http") + resumePath
}

// Close stops the server and drops the gateway connection.
func (m *Mock) Close() {
	m.Drop()
	m.mu.Lock()
	srv := m.srv
	m.srv = nil
	m.mu.Unlock()
	if srv != nil {
		srv.CloseClientConnections()
		srv.Close()
	}
}

// Guild returns the server.
func (m *Mock) Guild() Guild { return m.opts.Guild }

// AddUser adds or replaces a user.
func (m *Mock) AddUser(u User) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.users[u.ID] = u
}

// DMChannel returns the ID of the direct message channel between the bot
// and a user, creating it when needed.
func (m *Mock) DMChannel(userID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dmChannel(userID)
}

func (m *Mock) dmChannel(userID string) string {
	if ch, ok := m.dms[userID]; ok {
		return ch
	}
	ch := m.newID()
	m.dms[userID], m.dmUsers[ch] = ch, userID
	return ch
}

// DenyReplies makes the mock refuse replies in a channel, as Discord does
// where the bot lacks Read Message History.
func (m *Mock) DenyReplies(channelID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.noHistory[channelID] = true
}

// Messages returns the messages kōjō posted, oldest first.
func (m *Mock) Messages() []Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Message
	for _, s := range m.messages {
		if s.authorID == BotUserID {
			out = append(out, s.Message)
		}
	}
	return out
}

// Message returns one message kōjō posted.
func (m *Mock) Message(id string) (Message, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok || s.authorID != BotUserID {
		return Message{}, false
	}
	return s.Message, true
}

// Followups returns the follow-up messages sent for interactions.
func (m *Mock) Followups() []Followup {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Followup(nil), m.followups...)
}

// APICalls returns how many times a route was called. A route is the method
// and the path with :id for every ID: "POST /channels/:id/messages".
func (m *Mock) APICalls(route string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[route]
}

// UserAgents returns the distinct User-Agent headers of the API calls.
func (m *Mock) UserAgents() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.agents...)
}

// RateLimit makes the next `times` calls of a route answer 429 with
// retry_after. With global set the answer is the global rate limit's.
func (m *Mock) RateLimit(route string, times int, retryAfter time.Duration, global bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limits[route] = &limit{remaining: times, retryAfter: retryAfter, global: global}
}

// ExhaustBucket makes the next successful call of a route report that its
// bucket is used up (X-RateLimit-Remaining: 0) and resets after d. A call
// that comes before that is answered with 429.
func (m *Mock) ExhaustBucket(route string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exhaustD[route] = d
}

// RateLimited returns how many 429 answers a route gave.
func (m *Mock) RateLimited(route string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.limited[route]
}

// SetSessionStarts sets what GET /gateway/bot reports as the remaining
// session starts and the time until they reset.
func (m *Mock) SetSessionStarts(remaining int, resetAfter time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionStarts, m.sessionResetAfter = remaining, resetAfter
}

// newID returns the next snowflake. The caller holds the lock.
func (m *Mock) newID() string {
	m.nextID++
	return strconv.FormatInt(m.nextID, 10)
}

// user returns a user, making one up for an unknown ID. The caller holds
// the lock.
func (m *Mock) user(id string) User {
	if u, ok := m.users[id]; ok {
		return u
	}
	u := User{ID: id, Username: "user" + id}
	m.users[id] = u
	return u
}

func userObject(u User) map[string]any {
	out := map[string]any{"id": u.ID, "username": u.Username, "discriminator": "0", "global_name": nil}
	if u.GlobalName != "" {
		out["global_name"] = u.GlobalName
	}
	if u.Bot {
		out["bot"] = true
	}
	return out
}

func botUser() User { return User{ID: BotUserID, Username: BotUsername, Bot: true} }

// memberObject is a guild member without its user.
func memberObject(u User) map[string]any {
	roles := u.Roles
	if roles == nil {
		roles = []string{}
	}
	out := map[string]any{"roles": roles, "nick": nil, "joined_at": "2026-01-01T00:00:00+00:00"}
	if u.Nick != "" {
		out["nick"] = u.Nick
	}
	return out
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("discordmock: %v", err))
	}
	return hex.EncodeToString(b)
}
