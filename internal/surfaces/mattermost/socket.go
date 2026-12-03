package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// maxEvent bounds one WebSocket message. A posted event carries the whole
// post, and servers allow posts of a few hundred thousand characters.
const maxEvent = 8 << 20

// errRefused is returned by Run when the server does not accept the token.
var errRefused = errors.New("the server does not accept the token")

// stream is the state of the WebSocket that outlives one connection: the
// connection's ID and the sequence number of the next event. Given both
// when it reconnects, the server continues where the connection broke off.
type stream struct {
	connID string
	next   int64
}

// Run holds the WebSocket to the Mattermost server until ctx ends, then
// returns nil. It turns posted events into Handler.OnMessage calls for
// direct messages to the bot and for posts that mention it.
//
// When the connection drops, Run connects again after a pause that grows
// from a second to a minute, and asks the server to resume the stream so
// that the events of the gap are replayed. It returns an error only when
// the server refuses the token, which no retry fixes.
func (a *Adapter) Run(ctx context.Context, h chat.Handler) error {
	if h == nil {
		return errors.New("mattermost: Run needs a handler")
	}
	var (
		wg       sync.WaitGroup
		s        stream
		failures int
	)
	defer wg.Wait()
	for {
		healthy, err := a.runSocket(ctx, h, &s, &wg)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errRefused) {
			return fmt.Errorf("mattermost: %s: %w", a.base, err)
		}
		if healthy {
			failures = 0
		}
		delay := a.backoff(failures)
		failures++
		a.log.Warn("mattermost: the WebSocket is down, connecting again", "error", err, "in", delay.Round(time.Millisecond).String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}

// backoff is the pause before reconnecting after a number of failures in a
// row: backoffMin doubled each time up to backoffMax, minus up to a quarter
// so that several replicas do not reconnect in step.
func (a *Adapter) backoff(failures int) time.Duration {
	d := a.backoffMin
	for i := 0; i < failures && d < a.backoffMax; i++ {
		d *= 2
	}
	d = min(d, a.backoffMax)
	if quarter := int64(d / 4); quarter > 0 {
		d -= time.Duration(rand.Int64N(quarter))
	}
	return d
}

// runSocket holds one connection until it breaks or ctx ends. healthy says
// whether the connection worked, which resets the reconnect pause.
func (a *Adapter) runSocket(ctx context.Context, h chat.Handler, s *stream, wg *sync.WaitGroup) (healthy bool, err error) {
	// The server takes a WebSocket with a bad token and then says nothing
	// on it, so the token is checked with an API call first.
	id, err := a.whoAmI(ctx)
	if err != nil {
		if refused(err) {
			return false, fmt.Errorf("%w: %w", errRefused, err)
		}
		return false, fmt.Errorf("users/me: %w", err)
	}
	a.setIdentity(id)

	target := a.wsURL
	resuming := s.connID != ""
	if resuming {
		target += "?" + url.Values{
			"connection_id":   {s.connID},
			"sequence_number": {strconv.FormatInt(s.next, 10)},
		}.Encode()
	}
	// The server only resumes a connection that is authenticated by this
	// header.
	conn, resp, err := a.dialer.DialContext(ctx, target, http.Header{"Authorization": {"Bearer " + a.cfg.Token}})
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return false, fmt.Errorf("open the WebSocket: HTTP %d: %w", resp.StatusCode, err)
		}
		return false, fmt.Errorf("open the WebSocket: %w", err)
	}
	started := a.now()

	// Closing the connection is what ends the read below when ctx ends.
	done := make(chan struct{})
	var closer sync.WaitGroup
	closer.Go(func() {
		select {
		case <-ctx.Done():
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		case <-done:
		}
		_ = conn.Close()
	})
	defer func() {
		close(done)
		closer.Wait()
		healthy = healthy || a.now().Sub(started) > a.helloWait
	}()

	conn.SetReadLimit(maxEvent)
	conn.SetPingHandler(func(data string) error {
		_ = conn.SetReadDeadline(time.Now().Add(a.pongWait))
		err := conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeWait))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})

	// The challenge is for a proxy that drops the Authorization header of
	// the upgrade request. A connection that is already authenticated
	// ignores it.
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	challenge := map[string]any{"seq": 1, "action": "authentication_challenge", "data": map[string]string{"token": a.cfg.Token}}
	if err := conn.WriteJSON(challenge); err != nil {
		return false, fmt.Errorf("send the authentication challenge: %w", err)
	}

	// A new connection says hello at once. A resumed one says nothing
	// until there is an event.
	wait := a.pongWait
	if !resuming {
		wait = a.helloWait
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return healthy, fmt.Errorf("read: %w", err)
		}
		wait = a.pongWait

		var msg wsMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			a.log.Debug("mattermost: a WebSocket message that is not JSON was ignored", "error", err)
			continue
		}
		if msg.Event == "" {
			if msg.Status != "" && msg.Status != "OK" && msg.SeqReply == 1 {
				return healthy, fmt.Errorf("the authentication challenge failed: %s", describe(msg.Error))
			}
			continue
		}

		if msg.Event == eventHello {
			var hello helloData
			_ = json.Unmarshal(msg.Data, &hello)
			if !resuming || hello.ConnectionID != s.connID {
				if resuming {
					a.log.Warn("mattermost: the server could not resume the connection: messages sent while kōjō was disconnected were not delivered")
				}
				s.connID, s.next = hello.ConnectionID, msg.Seq+1
				resuming, healthy = false, true
				a.log.Info("mattermost: connected", "server", a.base, "server_version", hello.ServerVersion, "username", id.username)
				if !id.isBot {
					a.log.Warn("mattermost: the token belongs to a user account, not to a bot account: every direct message to that person is taken for a request to kōjō", "username", id.username)
				}
				continue
			}
		}
		if msg.Seq != s.next {
			// An event is missing. Reconnecting with the expected sequence
			// number makes the server send it again.
			return healthy, fmt.Errorf("event %d arrived where event %d was expected", msg.Seq, s.next)
		}
		s.next = msg.Seq + 1
		if resuming {
			resuming = false
			a.log.Info("mattermost: connection resumed", "server", a.base)
		}
		healthy = true

		if msg.Event != eventPosted {
			continue
		}
		work, err := a.preparePosted(msg.Data, h)
		if err != nil {
			a.log.Warn("mattermost: a posted event was ignored", "error", err)
			continue
		}
		if work == nil {
			continue
		}
		// On its own goroutine, so that a slow user lookup or handler does
		// not hold up the events behind it or the answer to a ping.
		wg.Go(func() {
			wctx, cancel := context.WithTimeout(ctx, workTimeout)
			defer cancel()
			defer func() {
				if p := recover(); p != nil {
					a.log.Error("mattermost: the handler panicked", "panic", fmt.Sprint(p))
				}
			}()
			if err := work(wctx); err != nil && ctx.Err() == nil {
				a.log.Error("mattermost: a message was not delivered", "error", err)
			}
		})
	}
}

// describe renders the error of a WebSocket reply.
func describe(e *apiError) string {
	if e == nil {
		return "no reason given"
	}
	return e.Error()
}
