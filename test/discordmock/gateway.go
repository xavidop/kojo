package discordmock

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

const (
	gatewayPath = "/gateway"
	// resumePath is the path of the resume_gateway_url.
	resumePath = "/gateway/resume"

	// replayLimit is how many events a session keeps for a resume.
	replayLimit = 500
	writeWait   = 2 * time.Second
)

// Gateway opcodes.
const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opResume         = 6
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatACK   = 11
)

// ErrNotConnected is returned when an event is sent while the bot has no
// gateway session.
var ErrNotConnected = errors.New("discordmock: the bot has no gateway session")

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// gatewayState is the gateway side of the mock. The Mock's lock guards it,
// and every write to the connection happens under that lock, which keeps
// events in order.
type gatewayState struct {
	conn *gatewayConn    // the live connection, nil when there is none
	sess *gatewaySession // the session; it outlives a dropped connection

	connections       int
	resumeConnections int
	identifies        int
	resumes           int
	heartbeats        int
	lastHeartbeat     *int64
	lastIdentify      Identify
	ackHeartbeats     bool

	changed chan struct{} // closed and replaced whenever the state changes
}

type gatewayConn struct {
	ws    *websocket.Conn
	ready bool // identified or resumed
}

type gatewaySession struct {
	id   string
	seq  int64
	sent []sentEvent
}

type sentEvent struct {
	seq   int64
	frame []byte
}

// Stats is a snapshot of the gateway side.
type Stats struct {
	// Connected is true while a connection is identified or resumed.
	Connected bool
	// Connections counts WebSocket connections; ResumeConnections those
	// made to the resume URL.
	Connections       int
	ResumeConnections int
	Identifies        int
	Resumes           int
	Heartbeats        int
	// LastHeartbeat is the sequence number of the last heartbeat, nil
	// when it carried none.
	LastHeartbeat *int64
	// Sequence is the sequence number of the last event sent.
	Sequence int64
}

// Stats returns the gateway counters.
func (m *Mock) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statsLocked()
}

func (m *Mock) statsLocked() Stats {
	g := &m.gw
	s := Stats{
		Connected:         g.conn != nil && g.conn.ready,
		Connections:       g.connections,
		ResumeConnections: g.resumeConnections,
		Identifies:        g.identifies,
		Resumes:           g.resumes,
		Heartbeats:        g.heartbeats,
		LastHeartbeat:     g.lastHeartbeat,
	}
	if g.sess != nil {
		s.Sequence = g.sess.seq
	}
	return s
}

// LastIdentify returns what the bot last identified with.
func (m *Mock) LastIdentify() Identify {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gw.lastIdentify
}

// WaitFor blocks until cond holds for the gateway counters or ctx ends.
func (m *Mock) WaitFor(ctx context.Context, cond func(Stats) bool) error {
	for {
		m.mu.Lock()
		ok, changed := cond(m.statsLocked()), m.gw.changed
		m.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// WaitConnected blocks until the bot has identified or resumed.
func (m *Mock) WaitConnected(ctx context.Context) error {
	return m.WaitFor(ctx, func(s Stats) bool { return s.Connected })
}

// changedLocked wakes the waiters. The caller holds the lock.
func (m *Mock) changedLocked() {
	close(m.gw.changed)
	m.gw.changed = make(chan struct{})
}

// AckHeartbeats turns the acknowledgement of heartbeats on or off. Off, the
// connection looks dead to the bot.
func (m *Mock) AckHeartbeats(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gw.ackHeartbeats = on
}

// Drop cuts the gateway connection without a close frame, as a network
// failure does. The session stays, so the bot can resume.
func (m *Mock) Drop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.gw.conn; c != nil {
		m.closeLocked(c, 0, "")
	}
}

// CloseGateway closes the gateway connection with a close code. The session
// is forgotten for the codes after which Discord does not let a bot resume.
func (m *Mock) CloseGateway(code int, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch code {
	case websocket.CloseNormalClosure, websocket.CloseGoingAway, 4003, 4004, 4007, 4009, 4010, 4011, 4012, 4013, 4014:
		m.gw.sess = nil
	}
	if c := m.gw.conn; c != nil {
		m.closeLocked(c, code, reason)
	}
}

// closeLocked takes c out of the gateway state and then closes it, with a
// close frame carrying code, or with none when code is 0. Taking it out first
// means that once the bot sees the connection end, or the caller returns, the
// mock has no connection: a send gets ErrNotConnected and an event waits for
// the resume, instead of a write to a closing connection. The caller holds
// the lock.
func (m *Mock) closeLocked(c *gatewayConn, code int, reason string) {
	if m.gw.conn == c {
		m.gw.conn = nil
		m.changedLocked()
	}
	if code != 0 {
		_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(writeWait))
	}
	_ = c.ws.Close()
}

// RequestReconnect sends Reconnect (opcode 7): the bot should connect again
// and resume.
func (m *Mock) RequestReconnect() error { return m.sendOp(opReconnect, nil) }

// RequestHeartbeat sends Heartbeat (opcode 1): the bot should answer with a
// heartbeat at once.
func (m *Mock) RequestHeartbeat() error { return m.sendOp(opHeartbeat, nil) }

// InvalidateSession sends Invalid Session (opcode 9). When resumable is
// false the session is forgotten and the bot must identify again.
func (m *Mock) InvalidateSession(resumable bool) error {
	if err := m.sendOp(opInvalidSession, resumable); err != nil {
		return err
	}
	if !resumable {
		m.ExpireSession()
	}
	return nil
}

// ExpireSession forgets the session without telling the bot, as when a
// session times out while the bot is away. Its next Resume is refused.
func (m *Mock) ExpireSession() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gw.sess = nil
}

func (m *Mock) sendOp(op int, d any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.gw.conn
	if c == nil {
		return ErrNotConnected
	}
	return writeFrame(c.ws, map[string]any{"op": op, "d": d})
}

// Dispatch sends an event to the bot: it gets the next sequence number, is
// kept for a resume, and goes out when a connection is live. Use it for
// events the Send helpers do not build.
func (m *Mock) Dispatch(eventType string, data any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dispatchLocked(eventType, data)
}

func (m *Mock) dispatchLocked(eventType string, data any) error {
	sess := m.gw.sess
	if sess == nil {
		return ErrNotConnected
	}
	sess.seq++
	frame, err := json.Marshal(map[string]any{"op": opDispatch, "t": eventType, "s": sess.seq, "d": data})
	if err != nil {
		return err
	}
	sess.sent = append(sess.sent, sentEvent{seq: sess.seq, frame: frame})
	if len(sess.sent) > replayLimit {
		sess.sent = sess.sent[len(sess.sent)-replayLimit:]
	}
	if c := m.gw.conn; c != nil && c.ready {
		// A failed write means the connection is going away: the event
		// is replayed when the bot resumes.
		_ = writeRaw(c.ws, frame)
	}
	m.log.Debug("discordmock: event", "type", eventType, "seq", sess.seq)
	m.changedLocked()
	return nil
}

// serveGateway is the gateway WebSocket.
func (m *Mock) serveGateway(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &gatewayConn{ws: ws}
	resumeURL := "ws://" + r.Host + resumePath

	m.mu.Lock()
	old := m.gw.conn
	m.gw.conn = c
	m.gw.connections++
	if r.URL.Path == resumePath {
		m.gw.resumeConnections++
	}
	m.changedLocked()
	m.mu.Unlock()
	if old != nil {
		_ = old.ws.Close() // one connection at a time
	}
	defer func() {
		_ = ws.Close()
		m.mu.Lock()
		if m.gw.conn == c {
			m.gw.conn = nil
		}
		m.changedLocked()
		m.mu.Unlock()
	}()

	if q := r.URL.Query(); q.Get("v") != "10" || q.Get("encoding") != "json" {
		m.closeConn(c, 4012, "Invalid API version")
		return
	}
	m.mu.Lock()
	err = writeFrame(ws, map[string]any{"op": opHello, "d": map[string]any{
		"heartbeat_interval": m.opts.HeartbeatInterval.Milliseconds(),
	}})
	m.mu.Unlock()
	if err != nil {
		return
	}

	for {
		var p struct {
			Op int             `json:"op"`
			D  json.RawMessage `json:"d"`
		}
		if err := ws.ReadJSON(&p); err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				// A normal closure ends the session.
				m.mu.Lock()
				if m.gw.conn == c && c.ready {
					m.gw.sess = nil
				}
				m.mu.Unlock()
			}
			return
		}
		var code int
		var reason string
		switch p.Op {
		case opHeartbeat:
			m.heartbeat(c, p.D)
		case opIdentify:
			code, reason = m.identify(c, p.D, resumeURL)
		case opResume:
			code, reason = m.resume(c, p.D)
		default:
			code, reason = 4001, "Unknown opcode"
		}
		if code != 0 {
			m.closeConn(c, code, reason)
			return
		}
	}
}

// closeConn is closeLocked for a caller that does not hold the lock.
func (m *Mock) closeConn(c *gatewayConn, code int, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeLocked(c, code, reason)
}

func (m *Mock) heartbeat(c *gatewayConn, d json.RawMessage) {
	var seq *int64
	_ = json.Unmarshal(d, &seq)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gw.heartbeats++
	m.gw.lastHeartbeat = seq
	if m.gw.ackHeartbeats {
		_ = writeFrame(c.ws, map[string]any{"op": opHeartbeatACK})
	}
	m.changedLocked()
}

// identify starts a new session and sends Ready. It returns a close code
// when the Identify is refused.
func (m *Mock) identify(c *gatewayConn, d json.RawMessage, resumeURL string) (int, string) {
	var id struct {
		Token      string            `json:"token"`
		Intents    *int              `json:"intents"`
		Properties map[string]string `json:"properties"`
	}
	if err := json.Unmarshal(d, &id); err != nil || id.Intents == nil {
		return 4002, "Decode error"
	}
	const known = 1<<26 - 1
	privileged := *id.Intents & (IntentGuildMembers | IntentGuildPresences | IntentMessageContent)
	switch {
	case c.ready:
		return 4005, "Already authenticated"
	case !m.tokenOK(id.Token):
		return 4004, "Authentication failed"
	case *id.Intents&^known != 0:
		return 4013, "Invalid intent(s)"
	case privileged&^m.opts.AllowedIntents != 0:
		return 4014, "Disallowed intent(s)"
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.gw.sess = &gatewaySession{id: randomID(16)}
	m.gw.identifies++
	m.gw.lastIdentify = Identify{Intents: *id.Intents, Properties: id.Properties}
	c.ready = true
	_ = m.dispatchLocked("READY", map[string]any{
		"v":                  10,
		"user":               userObject(botUser()),
		"guilds":             []any{map[string]any{"id": m.opts.Guild.ID, "unavailable": true}},
		"session_id":         m.gw.sess.id,
		"resume_gateway_url": resumeURL,
		"application":        map[string]any{"id": ApplicationID, "flags": 0},
	})
	return 0, ""
}

// resume continues the session: the events the bot missed, then Resumed.
// A session that is gone, or a sequence number from the future, gets
// Invalid Session with d false.
func (m *Mock) resume(c *gatewayConn, d json.RawMessage) (int, string) {
	var res struct {
		Token     string `json:"token"`
		SessionID string `json:"session_id"`
		Seq       int64  `json:"seq"`
	}
	if err := json.Unmarshal(d, &res); err != nil {
		return 4002, "Decode error"
	}
	if !m.tokenOK(res.Token) {
		return 4004, "Authentication failed"
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	sess := m.gw.sess
	if sess == nil || sess.id != res.SessionID || res.Seq > sess.seq {
		m.gw.sess = nil
		_ = writeFrame(c.ws, map[string]any{"op": opInvalidSession, "d": false})
		return 0, ""
	}
	m.gw.resumes++
	for _, ev := range sess.sent {
		if ev.seq > res.Seq {
			_ = writeRaw(c.ws, ev.frame)
		}
	}
	c.ready = true
	_ = m.dispatchLocked("RESUMED", map[string]any{})
	return 0, ""
}

func writeFrame(ws *websocket.Conn, v any) error {
	frame, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeRaw(ws, frame)
}

func writeRaw(ws *websocket.Conn, frame []byte) error {
	_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
	return ws.WriteMessage(websocket.TextMessage, frame)
}
