package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// Gateway opcodes
// (https://discord.com/developers/docs/topics/opcodes-and-status-codes#gateway).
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

// Gateway close codes the adapter treats specially. After any other code,
// and after a connection that ends without one, it resumes.
const (
	closeNotAuthenticated  = 4003 // the session was invalidated: identify again
	closeAuthFailed        = 4004 // the token is wrong: stop
	closeInvalidSeq        = 4007 // start a new session
	closeSessionTimedOut   = 4009 // start a new session
	closeInvalidShard      = 4010 // stop
	closeShardingRequired  = 4011 // stop
	closeInvalidAPIVersion = 4012 // stop
	closeInvalidIntents    = 4013 // stop
	closeDisallowedIntents = 4014 // stop

	// closeResumable is what the adapter closes a connection with when it
	// means to resume. Discord keeps the session after any code but 1000
	// and 1001.
	closeResumable = 4000
)

// maxGatewayPayload bounds one gateway event.
const maxGatewayPayload = 16 << 20

// gatewayTuning are the timings of the gateway connection. Tests shorten
// them.
type gatewayTuning struct {
	// backoffMin and backoffMax bound the pause before a new connection.
	// It doubles with every connection that did not get as far as Ready or
	// Resumed.
	backoffMin, backoffMax time.Duration
	dialTimeout            time.Duration
	// helloTimeout is how long a new connection waits for Hello.
	helloTimeout time.Duration
	writeTimeout time.Duration
	// invalidWait is the pause after Invalid Session.
	invalidWait func() time.Duration
	// jitter returns a number in [0, 1): the share of the heartbeat
	// interval to wait before the first heartbeat.
	jitter func() float64
	// resumeDials is how many times in a row the resume URL may fail to
	// connect before the session is given up and a new one is started.
	resumeDials int
}

func defaultGatewayTuning() gatewayTuning {
	return gatewayTuning{
		backoffMin:   time.Second,
		backoffMax:   time.Minute,
		dialTimeout:  20 * time.Second,
		helloTimeout: 20 * time.Second,
		writeTimeout: 10 * time.Second,
		invalidWait:  func() time.Duration { return time.Second + rand.N(4*time.Second) },
		jitter:       rand.Float64,
		resumeDials:  5,
	}
}

// gatewayPayload is the envelope of every gateway message.
type gatewayPayload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

// session is what resuming a gateway session needs.
type session struct {
	id        string
	resumeURL string
	// seq is the sequence number of the last event received, -1 before
	// the first one. The heartbeat reads it from its own goroutine.
	seq atomic.Int64
}

func (s *session) reset() {
	s.id, s.resumeURL = "", ""
	s.seq.Store(-1)
}

// fatalError is a gateway failure no reconnect fixes.
type fatalError struct{ msg string }

func (e *fatalError) Error() string { return e.msg }

// connEnd is how one gateway connection ended.
type connEnd struct {
	// established is true when the connection reached Ready or Resumed.
	established bool
	// dialFailed is true when no connection could be opened.
	dialFailed bool
	// wait is a pause Discord's protocol asks for before the next connection.
	wait time.Duration
	err  error
}

// Run holds the gateway connection until ctx ends, then returns nil.
//
// It identifies with the GUILD_MESSAGES and DIRECT_MESSAGES intents, sends
// heartbeats, and when the connection drops opens a new one: it resumes the
// session when Discord allows it, so that events sent in between are
// replayed, and starts a new session otherwise. Reconnecting backs off from
// one second to one minute.
//
// It returns an error only for what no reconnect fixes: Discord refuses the
// token, or closes the connection because of the intents or the API version.
func (a *Adapter) Run(ctx context.Context, h chat.Handler) error {
	if h == nil {
		return errors.New("discord: Run needs a handler")
	}
	// Events being handled finish, or are cancelled with ctx, before Run
	// returns.
	defer a.work.Wait()

	sess := &session{}
	sess.reset()
	var failures, resumeDials int

	for {
		if ctx.Err() != nil {
			return nil
		}
		target := sess.resumeURL
		if sess.id == "" {
			// A new session: ask where to connect, and whether the daily
			// allowance of new sessions has run out.
			info, err := a.rest.gatewayBot(ctx)
			switch {
			case ctx.Err() != nil:
				return nil
			case isStatus(err, http.StatusUnauthorized):
				return errors.New("discord: Discord refused bot_token (reset the token in the developer portal, Bot page)")
			case err != nil:
				failures++
				wait := a.backoff(failures)
				a.log.Warn("discord: cannot get the gateway URL, trying again", "error", err, "in", wait)
				if sleepCtx(ctx, wait) != nil {
					return nil
				}
				continue
			}
			if l := info.SessionStartLimit; l.Total > 0 && l.Remaining <= 0 {
				wait := time.Duration(l.ResetAfter) * time.Millisecond
				a.log.Error("discord: no session starts are left for today, waiting for the limit to reset", "in", wait)
				if sleepCtx(ctx, wait) != nil {
					return nil
				}
				continue
			}
			target = info.URL
		}

		end := a.connect(ctx, target, sess, h)
		if ctx.Err() != nil {
			return nil
		}
		if fatal, ok := errors.AsType[*fatalError](end.err); ok {
			return fmt.Errorf("discord: gateway: %w", fatal)
		}

		if end.established {
			failures = 0
		} else {
			failures++
		}
		if end.dialFailed && sess.id != "" {
			if resumeDials++; resumeDials >= a.gw.resumeDials {
				// The resume URL does not answer: start over.
				sess.reset()
				resumeDials = 0
			}
		} else {
			resumeDials = 0
		}

		wait := max(end.wait, a.backoff(failures))
		a.log.Warn("discord: the gateway connection ended, connecting again",
			"reason", end.err, "resume", sess.id != "", "in", wait)
		if sleepCtx(ctx, wait) != nil {
			return nil
		}
	}
}

// backoff is the pause before the next connection: backoffMin after a
// connection that worked, doubling with each failure up to backoffMax, less
// up to half of it at random.
func (a *Adapter) backoff(failures int) time.Duration {
	d := a.gw.backoffMin
	for i := 1; i < failures && d < a.gw.backoffMax; i++ {
		d *= 2
	}
	d = min(d, a.gw.backoffMax)
	return d - time.Duration(a.gw.jitter()*float64(d)/2)
}

// gatewayConn is one WebSocket connection to the gateway.
type gatewayConn struct {
	a    *Adapter
	ws   *websocket.Conn
	sess *session

	wmu sync.Mutex // one writer at a time
	// acked is false between a heartbeat and its acknowledgement.
	acked       atomic.Bool
	established bool
}

// connect opens one connection and serves it until it ends. It updates sess:
// with the new session after Ready, and by clearing it when the session
// cannot be resumed.
func (a *Adapter) connect(ctx context.Context, rawURL string, sess *session, h chat.Handler) connEnd {
	target, err := gatewayURL(rawURL)
	if err != nil {
		return connEnd{dialFailed: true, err: err}
	}
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: a.gw.dialTimeout}
	dctx, cancel := context.WithTimeout(ctx, a.gw.dialTimeout)
	ws, resp, err := dialer.DialContext(dctx, target, http.Header{"User-Agent": {userAgent()}})
	cancel()
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return connEnd{dialFailed: true, err: fmt.Errorf("connect to the gateway: %w", err)}
	}
	ws.SetReadLimit(maxGatewayPayload)

	c := &gatewayConn{a: a, ws: ws, sess: sess}
	c.acked.Store(true)

	cctx, stop := context.WithCancel(ctx)
	var bg sync.WaitGroup
	defer func() {
		stop()
		_ = ws.Close()
		bg.Wait()
	}()
	// A read does not see ctx: closing the connection is what ends it.
	bg.Go(func() {
		<-cctx.Done()
		if ctx.Err() != nil {
			// Shutting down. A normal closure ends the session, and the
			// bot shows as offline at once.
			c.close(websocket.CloseNormalClosure, "")
		}
		_ = ws.Close()
	})

	// Hello must come first, and soon.
	_ = ws.SetReadDeadline(time.Now().Add(a.gw.helloTimeout))
	for {
		var p gatewayPayload
		if err := ws.ReadJSON(&p); err != nil {
			return c.ended(err)
		}

		switch p.Op {
		case opHello:
			var hello struct {
				HeartbeatInterval int64 `json:"heartbeat_interval"` // milliseconds
			}
			if err := json.Unmarshal(p.D, &hello); err != nil || hello.HeartbeatInterval <= 0 {
				c.close(closeResumable, "bad hello")
				return connEnd{err: errors.New("the gateway sent a Hello without a heartbeat interval")}
			}
			_ = ws.SetReadDeadline(time.Time{})
			interval := time.Duration(hello.HeartbeatInterval) * time.Millisecond
			bg.Go(func() { c.heartbeats(cctx, interval) })

			if err := c.identifyOrResume(); err != nil {
				return connEnd{err: fmt.Errorf("send identify or resume: %w", err)}
			}

		case opHeartbeatACK:
			c.acked.Store(true)

		case opHeartbeat:
			// Discord asks for a heartbeat now.
			if err := c.sendHeartbeat(); err != nil {
				return connEnd{established: c.established, err: fmt.Errorf("send heartbeat: %w", err)}
			}

		case opReconnect:
			c.close(closeResumable, "reconnect requested")
			return connEnd{established: c.established, err: errors.New("the gateway asked to reconnect")}

		case opInvalidSession:
			var resumable bool
			_ = json.Unmarshal(p.D, &resumable)
			if resumable {
				c.close(closeResumable, "invalid session")
			} else {
				sess.reset()
				c.close(websocket.CloseNormalClosure, "")
			}
			return connEnd{wait: a.gw.invalidWait(), err: fmt.Errorf("the gateway invalidated the session (resumable: %t)", resumable)}

		case opDispatch:
			if p.S != nil {
				sess.seq.Store(*p.S)
			}
			c.dispatch(ctx, p.T, p.D, h)
		}
	}
}

// dispatch handles one event. ctx is Run's: the handling of a message
// outlives the connection it came over.
func (c *gatewayConn) dispatch(ctx context.Context, kind string, data json.RawMessage, h chat.Handler) {
	a := c.a
	switch kind {
	case "READY":
		var ready struct {
			SessionID        string  `json:"session_id"`
			ResumeGatewayURL string  `json:"resume_gateway_url"`
			User             apiUser `json:"user"`
		}
		if err := json.Unmarshal(data, &ready); err != nil {
			a.log.Warn("discord: unreadable Ready event", "error", err)
			return
		}
		c.sess.id, c.sess.resumeURL = ready.SessionID, ready.ResumeGatewayURL
		c.established = true
		a.setIdentity(identity{userID: ready.User.ID, username: ready.User.Username})
		a.log.Info("discord: gateway connected", "bot", ready.User.Username, "bot_id", ready.User.ID)

	case "RESUMED":
		c.established = true
		a.log.Info("discord: gateway session resumed")

	case "MESSAGE_CREATE":
		a.handle(ctx, func(ctx context.Context) { a.handleMessage(ctx, data, h) })

	case "INTERACTION_CREATE":
		a.handle(ctx, func(ctx context.Context) { a.handleInteraction(ctx, data, h) })
	}
}

// handle runs the handling of one event on its own goroutine, so that a slow
// lookup does not hold back the events behind it.
func (a *Adapter) handle(ctx context.Context, work func(context.Context)) {
	a.work.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, workTimeout)
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				a.log.Error("discord: handling an event panicked", "panic", fmt.Sprint(p))
			}
		}()
		work(ctx)
	})
}

// ended turns the error that ended the read loop into what Run does next.
func (c *gatewayConn) ended(err error) connEnd {
	end := connEnd{established: c.established, err: err}
	ce, ok := errors.AsType[*websocket.CloseError](err)
	if !ok {
		// No close code: the connection dropped. The session can be resumed.
		return end
	}
	end.err = fmt.Errorf("the gateway closed the connection: %d %s", ce.Code, ce.Text)
	switch ce.Code {
	case closeAuthFailed:
		end.err = &fatalError{"the bot token was refused (close code 4004); reset it in the developer portal, Bot page"}
	case closeInvalidShard, closeShardingRequired:
		end.err = &fatalError{fmt.Sprintf("the bot is in too many servers for one connection, and kōjō does not shard (close code %d)", ce.Code)}
	case closeInvalidAPIVersion:
		end.err = &fatalError{"gateway version " + apiVersion + " is no longer accepted (close code 4012)"}
	case closeInvalidIntents, closeDisallowedIntents:
		end.err = &fatalError{fmt.Sprintf("the gateway intents were refused (close code %d)", ce.Code)}
	case closeNotAuthenticated, closeInvalidSeq, closeSessionTimedOut,
		websocket.CloseNormalClosure, websocket.CloseGoingAway:
		// The session is gone: identify again.
		c.sess.reset()
	}
	return end
}

// identifyOrResume sends Resume when there is a session to resume and
// Identify otherwise.
func (c *gatewayConn) identifyOrResume() error {
	if c.sess.id != "" {
		return c.send(opResume, map[string]any{
			"token":      c.a.cfg.BotToken,
			"session_id": c.sess.id,
			"seq":        c.sess.seq.Load(),
		})
	}
	return c.send(opIdentify, map[string]any{
		"token":   c.a.cfg.BotToken,
		"intents": Intents,
		"properties": map[string]string{
			"os":      runtime.GOOS,
			"browser": "kojo",
			"device":  "kojo",
		},
	})
}

// heartbeats sends a heartbeat every interval, the first one after a random
// share of it. When a heartbeat was not acknowledged by the time the next is
// due the connection is dead: it is closed so that Run resumes on a new one.
func (c *gatewayConn) heartbeats(ctx context.Context, interval time.Duration) {
	t := time.NewTimer(time.Duration(c.a.gw.jitter() * float64(interval)))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !c.acked.Swap(false) {
			c.a.log.Warn("discord: the gateway did not acknowledge a heartbeat, connecting again")
			c.close(closeResumable, "heartbeat not acknowledged")
			_ = c.ws.Close()
			return
		}
		if err := c.sendHeartbeat(); err != nil {
			_ = c.ws.Close()
			return
		}
		t.Reset(interval)
	}
}

// sendHeartbeat sends the last sequence number, or null before any event.
func (c *gatewayConn) sendHeartbeat() error {
	var seq any
	if s := c.sess.seq.Load(); s >= 0 {
		seq = s
	}
	return c.send(opHeartbeat, seq)
}

func (c *gatewayConn) send(op int, d any) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(c.a.gw.writeTimeout))
	// Not gatewayPayload: a heartbeat's d must be sent even when it is null.
	return c.ws.WriteJSON(struct {
		Op int `json:"op"`
		D  any `json:"d"`
	}{op, d})
}

// close sends a close frame. The connection itself is closed by the caller.
func (c *gatewayConn) close(code int, reason string) {
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason),
		time.Now().Add(c.a.gw.writeTimeout))
}

// gatewayURL adds the API version and the encoding to a gateway URL.
func gatewayURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "wss" && u.Scheme != "ws") {
		return "", fmt.Errorf("%q is not a gateway URL", raw)
	}
	q := u.Query()
	q.Set("v", apiVersion)
	q.Set("encoding", "json")
	u.RawQuery = q.Encode()
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}
