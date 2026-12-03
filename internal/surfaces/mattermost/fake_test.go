package mattermost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// fakeServer is an in-process stand-in for a Mattermost server: the parts
// of API v4 the adapter calls, and the WebSocket with its hello, sequence
// numbers and resumable connections. It behaves the way a real server
// (12.1) was seen to behave; see the integration test for the real thing.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	token      string
	bot        user
	users      map[string]user    // by ID
	teams      []team             // the bot's teams
	channels   map[string]channel // by "team name/channel name"
	directs    map[string]string  // by "user__user"
	posts      map[string]*post   // by ID, as stored: integrations included
	order      []string           // post IDs, oldest first
	hideEmails bool
	nextID     int
	calls      []string         // "METHOD path" of every API call
	once       map[string][]int // "METHOD path" → statuses to answer with first
	streams    map[string]*fakeStream
	connects   []string // the query of every WebSocket upgrade
	silent     bool     // new connections get no hello
}

// fakeStream is one WebSocket connection as the server remembers it: every
// event it was sent, so that a client that comes back can be caught up.
type fakeStream struct {
	id     string
	events [][]byte // index is the sequence number
	conn   *fakeConn
}

type fakeConn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
}

func (c *fakeConn) write(kind int, data []byte) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = c.ws.WriteMessage(kind, data)
}

const fakeToken = "bot-token-for-tests"

var (
	fakeBot = user{ID: "botbotbotbotbotbotbotbot01", Username: "kojo", Email: "kojo@localhost", FirstName: "kojo", IsBot: true}
	ana     = user{ID: "anaanaanaanaanaanaanaana01", Username: "ana", Email: "ana@example.com", FirstName: "Ana", LastName: "Ruiz"}
	bo      = user{ID: "boboboboboboboboboboboob01", Username: "bo", Email: "bo@example.com", Nickname: "Bo"}

	teamEng = team{ID: "teamengteamengteamengtea01", Name: "eng"}
	teamOps = team{ID: "teamopsteamopsteamopstea01", Name: "ops"}

	chanFactory = channel{ID: "chanfactorychanfactorych01", Name: "factory"}
	chanBuilds  = channel{ID: "chanbuildsengchanbuildse01", Name: "builds"}
	chanBuilds2 = channel{ID: "chanbuildsopschanbuildso01", Name: "builds"}
)

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t:     t,
		token: fakeToken,
		bot:   fakeBot,
		users: map[string]user{fakeBot.ID: fakeBot, ana.ID: ana, bo.ID: bo},
		teams: []team{teamEng, teamOps},
		channels: map[string]channel{
			"eng/factory": chanFactory,
			"eng/builds":  chanBuilds,
			"ops/builds":  chanBuilds2,
		},
		directs: map[string]string{},
		posts:   map[string]*post{},
		once:    map[string][]int{},
		streams: map[string]*fakeStream{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/websocket", f.serveWebSocket)
	mux.HandleFunc("GET /api/v4/users/me", f.api(func(w http.ResponseWriter, _ *http.Request) { f.writeJSON(w, http.StatusOK, f.bot) }))
	mux.HandleFunc("GET /api/v4/users/me/teams", f.api(func(w http.ResponseWriter, _ *http.Request) { f.writeJSON(w, http.StatusOK, f.teams) }))
	mux.HandleFunc("GET /api/v4/users/{id}", f.api(f.getUser))
	mux.HandleFunc("GET /api/v4/users/username/{name}", f.api(f.getUserByName))
	mux.HandleFunc("GET /api/v4/teams/name/{team}/channels/name/{channel}", f.api(f.getChannelByNames))
	mux.HandleFunc("GET /api/v4/teams/{team}/channels/name/{channel}", f.api(f.getChannelByName))
	mux.HandleFunc("POST /api/v4/channels/direct", f.api(f.createDirect))
	mux.HandleFunc("POST /api/v4/posts", f.api(f.createPost))
	mux.HandleFunc("PUT /api/v4/posts/{id}/patch", f.api(f.patchPost))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.drop()
		f.srv.Close()
	})
	return f
}

func (f *fakeServer) url() string { return f.srv.URL }

// api wraps an API handler: it records the call, answers with a queued
// status when there is one, and checks the token. The handler runs with
// the lock held.
func (f *fakeServer) api(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v4")
		f.calls = append(f.calls, key)
		if queue := f.once[key]; len(queue) > 0 {
			f.once[key] = queue[1:]
			if queue[0] == http.StatusTooManyRequests {
				w.Header().Set("X-Ratelimit-Reset", "1")
			}
			f.fail(w, queue[0], "api.test.queued", "a failure the test asked for")
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			f.fail(w, http.StatusUnauthorized, "api.context.session_expired.app_error", "Invalid or expired session, please login again.")
			return
		}
		next(w, r)
	}
}

func (f *fakeServer) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeServer) fail(w http.ResponseWriter, status int, id, message string) {
	f.writeJSON(w, status, map[string]any{"id": id, "message": message, "status_code": status, "request_id": "req"})
}

func (f *fakeServer) newID(prefix string) string {
	f.nextID++
	id := prefix + strconv.Itoa(f.nextID)
	return id + strings.Repeat("x", 26-len(id))
}

func (f *fakeServer) getUser(w http.ResponseWriter, r *http.Request) {
	u, ok := f.users[r.PathValue("id")]
	if !ok {
		f.fail(w, http.StatusNotFound, "app.user.missing_account.const", "Unable to find the user.")
		return
	}
	if f.hideEmails {
		u.Email = ""
	}
	f.writeJSON(w, http.StatusOK, u)
}

func (f *fakeServer) getUserByName(w http.ResponseWriter, r *http.Request) {
	for _, u := range f.users {
		if u.Username == r.PathValue("name") {
			f.writeJSON(w, http.StatusOK, u)
			return
		}
	}
	f.fail(w, http.StatusNotFound, "app.user.get_by_username.app_error", "Unable to find an existing account matching your username.")
}

func (f *fakeServer) getChannelByNames(w http.ResponseWriter, r *http.Request) {
	ch, ok := f.channels[r.PathValue("team")+"/"+r.PathValue("channel")]
	if !ok {
		f.fail(w, http.StatusNotFound, "app.channel.get_by_name.missing.app_error", "Channel does not exist.")
		return
	}
	f.writeJSON(w, http.StatusOK, ch)
}

func (f *fakeServer) getChannelByName(w http.ResponseWriter, r *http.Request) {
	for _, t := range f.teams {
		if t.ID != r.PathValue("team") {
			continue
		}
		if ch, ok := f.channels[t.Name+"/"+r.PathValue("channel")]; ok {
			f.writeJSON(w, http.StatusOK, ch)
			return
		}
	}
	f.fail(w, http.StatusNotFound, "app.channel.get_by_name.missing.app_error", "Channel does not exist.")
}

func (f *fakeServer) createDirect(w http.ResponseWriter, r *http.Request) {
	var ids []string
	if err := json.NewDecoder(r.Body).Decode(&ids); err != nil || len(ids) != 2 {
		f.fail(w, http.StatusBadRequest, "api.context.invalid_body_param.app_error", "Invalid or missing user_ids in request body.")
		return
	}
	if ids[0] != f.bot.ID && ids[1] != f.bot.ID {
		f.fail(w, http.StatusForbidden, "api.context.permissions.app_error", "You do not have the appropriate permissions.")
		return
	}
	f.writeJSON(w, http.StatusCreated, channel{ID: f.directLocked(ids[0], ids[1])})
}

// directLocked returns the direct channel of two users.
func (f *fakeServer) directLocked(a, b string) string {
	if b < a {
		a, b = b, a
	}
	name := a + "__" + b
	if id, ok := f.directs[name]; ok {
		return id
	}
	id := f.newID("dm")
	f.directs[name] = id
	return id
}

func (f *fakeServer) createPost(w http.ResponseWriter, r *http.Request) {
	var p post
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ChannelID == "" {
		f.fail(w, http.StatusBadRequest, "api.context.invalid_body_param.app_error", "Invalid or missing post in request body.")
		return
	}
	if utf8.RuneCountInString(p.Message) > maxPostRunes {
		f.fail(w, http.StatusBadRequest, "api.post.create_post.message_too_long", "Post Message property is longer than the maximum permitted length.")
		return
	}
	if p.RootID != "" {
		if root, ok := f.posts[p.RootID]; !ok || root.RootID != "" || root.ChannelID != p.ChannelID {
			f.fail(w, http.StatusBadRequest, "api.post.create_post.root_id.app_error", "Invalid RootId parameter.")
			return
		}
	}
	p.UserID = f.bot.ID
	if p.Props == nil {
		p.Props = map[string]any{}
	}
	p.Props["from_bot"] = "true"
	stored := f.storeLocked(p)
	f.broadcastPostedLocked(*stored, "O", f.bot.Username, nil)
	f.writeJSON(w, http.StatusCreated, stripIntegrations(*stored))
}

func (f *fakeServer) patchPost(w http.ResponseWriter, r *http.Request) {
	p, ok := f.posts[r.PathValue("id")]
	if !ok {
		f.fail(w, http.StatusNotFound, "app.post.get.app_error", "Unable to get the post.")
		return
	}
	var patch struct {
		Message *string        `json:"message"`
		Props   map[string]any `json:"props"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		f.fail(w, http.StatusBadRequest, "api.context.invalid_body_param.app_error", "Invalid or missing post in request body.")
		return
	}
	if patch.Message != nil {
		if utf8.RuneCountInString(*patch.Message) > maxPostRunes {
			f.fail(w, http.StatusBadRequest, "api.post.create_post.message_too_long", "Post Message property is longer than the maximum permitted length.")
			return
		}
		p.Message = *patch.Message
	}
	if patch.Props != nil {
		// A patch replaces the props; the server puts its own flag back.
		patch.Props["from_bot"] = "true"
		p.Props = patch.Props
	}
	f.writeJSON(w, http.StatusOK, stripIntegrations(*p))
}

func (f *fakeServer) storeLocked(p post) *post {
	p.ID = f.newID("post")
	f.posts[p.ID] = &p
	f.order = append(f.order, p.ID)
	return &p
}

// stripIntegrations returns a post the way the server shows it to a client:
// without the URL and context of its buttons.
func stripIntegrations(p post) post {
	raw, _ := json.Marshal(p)
	var out post
	_ = json.Unmarshal(raw, &out)
	atts, _ := out.Props["attachments"].([]any)
	for _, att := range atts {
		m, _ := att.(map[string]any)
		acts, _ := m["actions"].([]any)
		for _, act := range acts {
			if am, ok := act.(map[string]any); ok {
				delete(am, "integration")
			}
		}
	}
	return out
}

// --- what a test does to the server -------------------------------------

// say posts a message as a user and broadcasts the posted event. The
// channel type is O (public) unless the channel is a direct one.
func (f *fakeServer) say(u user, channelID, text, rootID string) post {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	stored := f.storeLocked(post{UserID: u.ID, ChannelID: channelID, RootID: rootID, Message: text, Props: map[string]any{}})
	kind := "O"
	for _, id := range f.directs {
		if id == channelID {
			kind = channelDirect
		}
	}
	f.broadcastPostedLocked(*stored, kind, u.Username, nil)
	return *stored
}

// direct returns the direct channel between the bot and a user.
func (f *fakeServer) direct(u user) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.directLocked(f.bot.ID, u.ID)
}

// sayRaw broadcasts a posted event for a post built by the test, with extra
// event data.
func (f *fakeServer) sayRaw(p post, channelType, sender string, extra map[string]any) post {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	stored := f.storeLocked(p)
	f.broadcastPostedLocked(*stored, channelType, sender, extra)
	return *stored
}

// rebroadcast sends the posted event of an existing post again.
func (f *fakeServer) rebroadcast(p post) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcastPostedLocked(p, "O", "someone", nil)
}

func (f *fakeServer) broadcastPostedLocked(p post, channelType, sender string, extra map[string]any) {
	inner, _ := json.Marshal(stripIntegrations(p))
	data := map[string]any{
		"post":         string(inner),
		"channel_type": channelType,
		"sender_name":  "@" + sender,
		"set_online":   true,
		// The real server lists the bot here for @channel as well.
		"mentions": `["` + f.bot.ID + `"]`,
	}
	for k, v := range extra {
		data[k] = v
	}
	f.broadcastLocked(eventPosted, data)
}

// broadcast sends an event to every connection, live or not: a connection
// that is down finds it when it resumes.
func (f *fakeServer) broadcast(event string, data map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcastLocked(event, data)
}

func (f *fakeServer) broadcastLocked(event string, data map[string]any) {
	for _, s := range f.streams {
		f.sendLocked(s, event, data)
	}
}

func (f *fakeServer) sendLocked(s *fakeStream, event string, data map[string]any) {
	raw, _ := json.Marshal(map[string]any{
		"event":     event,
		"data":      data,
		"broadcast": map[string]any{"omit_users": nil, "user_id": "", "channel_id": "", "team_id": ""},
		"seq":       len(s.events),
	})
	s.events = append(s.events, raw)
	if s.conn != nil {
		s.conn.write(websocket.TextMessage, raw)
	}
}

// skipEvent makes every stream lose one sequence number: the next event is
// numbered one too high, as if an event had been dropped on the way. The
// lost event is delivered when the client resumes.
func (f *fakeServer) skipEvent(event string, data map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.streams {
		conn := s.conn
		s.conn = nil // recorded, not written
		f.sendLocked(s, event, data)
		s.conn = conn
	}
}

// drop cuts every WebSocket without a closing handshake.
func (f *fakeServer) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.streams {
		if s.conn != nil {
			_ = s.conn.ws.UnderlyingConn().Close()
			s.conn = nil
		}
	}
}

// forget makes the server lose its connections' queues, as a restart does:
// a client that comes back gets a new connection.
func (f *fakeServer) forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, s := range f.streams {
		if s.conn != nil {
			_ = s.conn.ws.UnderlyingConn().Close()
		}
		delete(f.streams, id)
	}
}

// ping sends a WebSocket ping on every connection.
func (f *fakeServer) ping() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.streams {
		if s.conn != nil {
			s.conn.write(websocket.PingMessage, []byte("ping"))
		}
	}
}

func (f *fakeServer) setToken(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token = token
}

func (f *fakeServer) setHideEmails(hide bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hideEmails = hide
}

func (f *fakeServer) setSilent(silent bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.silent = silent
}

// failOnce makes the next calls of "METHOD path" answer with the statuses.
func (f *fakeServer) failOnce(key string, statuses ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.once[key] = append(f.once[key], statuses...)
}

// called counts the API calls of "METHOD path".
func (f *fakeServer) called(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == key {
			n++
		}
	}
	return n
}

// live counts the open WebSockets.
func (f *fakeServer) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.streams {
		if s.conn != nil {
			n++
		}
	}
	return n
}

// upgrades returns the query string of every WebSocket upgrade so far.
func (f *fakeServer) upgrades() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.connects...)
}

// stored returns a post as the server has it, integrations included.
func (f *fakeServer) stored(id string) post {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.posts[id]
	require.True(f.t, ok, "post %s does not exist", id)
	raw, _ := json.Marshal(p)
	var out post
	require.NoError(f.t, json.Unmarshal(raw, &out))
	return out
}

// botPosts returns the posts the bot made, oldest first.
func (f *fakeServer) botPosts() []post {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []post
	for _, id := range f.order {
		if p := f.posts[id]; p.UserID == f.bot.ID {
			out = append(out, *p)
		}
	}
	return out
}

// attachmentOf decodes the attachment of a stored post.
func attachmentOf(t *testing.T, p post) attachment {
	t.Helper()
	raw, err := json.Marshal(p.Props["attachments"])
	require.NoError(t, err)
	var atts []attachment
	require.NoError(t, json.Unmarshal(raw, &atts))
	require.Len(t, atts, 1, "the post has one attachment")
	return atts[0]
}

// click does what the server does when a user clicks a button: it posts the
// button's context, with who clicked and where, to the button's URL. The
// mutate function may change the request first, to forge one.
func (f *fakeServer) click(postID, actionID string, u user, mutate func(req map[string]any)) (status int, body string) {
	f.t.Helper()
	p := f.stored(postID)
	var target *action
	att := attachmentOf(f.t, p)
	for i := range att.Actions {
		if att.Actions[i].ID == actionID {
			target = &att.Actions[i]
		}
	}
	require.NotNil(f.t, target, "post %s has no action %s", postID, actionID)

	ctx := map[string]any{}
	for k, v := range target.Integration.Context {
		ctx[k] = v
	}
	req := map[string]any{
		"user_id":      u.ID,
		"user_name":    u.Username,
		"channel_id":   p.ChannelID,
		"channel_name": "factory",
		"team_id":      teamEng.ID,
		"team_domain":  teamEng.Name,
		"post_id":      p.ID,
		"trigger_id":   "trigger",
		"type":         "button",
		"data_source":  "",
		"context":      ctx,
	}
	if mutate != nil {
		mutate(req)
	}
	status, body = postJSON(f.t, target.Integration.URL, req)
	if status != http.StatusOK {
		return status, body
	}
	// The server applies an update the integration answers with, whatever
	// the post's edit time limit says, and keeps its own flag.
	var resp struct {
		Update *post `json:"update"`
	}
	require.NoError(f.t, json.Unmarshal([]byte(body), &resp), "the answer to a click is JSON")
	if resp.Update != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		stored := f.posts[postID]
		stored.Message = resp.Update.Message
		stored.Props = resp.Update.Props
		if stored.Props == nil {
			stored.Props = map[string]any{}
		}
		stored.Props["from_bot"] = "true"
	}
	return status, body
}

func postJSON(t *testing.T, url string, v any) (status int, body string) {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	resp, err := http.Post(url, "application/json", bytes.NewReader(raw))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

// --- the WebSocket --------------------------------------------------------

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func (f *fakeServer) serveWebSocket(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn := &fakeConn{ws: ws}
	defer func() { _ = ws.Close() }()

	f.mu.Lock()
	f.connects = append(f.connects, r.URL.RawQuery)
	authed := r.Header.Get("Authorization") == "Bearer "+f.token
	var stream *fakeStream
	if authed {
		stream = f.attachLocked(conn, r.URL.Query().Get("connection_id"), r.URL.Query().Get("sequence_number"))
	}
	f.mu.Unlock()

	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			break
		}
		var req struct {
			Seq    int64  `json:"seq"`
			Action string `json:"action"`
			Data   struct {
				Token string `json:"token"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &req) != nil || req.Action != "authentication_challenge" {
			continue
		}
		f.mu.Lock()
		// An authenticated connection ignores the challenge, and a wrong
		// token gets no answer at all.
		if stream == nil && req.Data.Token == f.token {
			stream = f.attachLocked(conn, "", "")
			conn.write(websocket.TextMessage, fmt.Appendf(nil, `{"status":"OK","seq_reply":%d}`, req.Seq))
		}
		f.mu.Unlock()
	}

	f.mu.Lock()
	if stream != nil && stream.conn == conn {
		stream.conn = nil
	}
	f.mu.Unlock()
}

// attachLocked binds a connection to its stream: the one it asks to resume
// when the server still has it, which is then caught up without a hello, or
// a new one, which starts with hello as event 0.
func (f *fakeServer) attachLocked(conn *fakeConn, connID, sequence string) *fakeStream {
	if s, ok := f.streams[connID]; ok && connID != "" {
		from, _ := strconv.Atoi(sequence)
		s.conn = conn
		for i := from; i < len(s.events); i++ {
			conn.write(websocket.TextMessage, s.events[i])
		}
		return s
	}
	s := &fakeStream{id: f.newID("conn"), conn: conn}
	f.streams[s.id] = s
	if !f.silent {
		f.sendLocked(s, eventHello, map[string]any{"connection_id": s.id, "server_version": "12.1.1.fake"})
	}
	return s
}
