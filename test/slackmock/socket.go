package slackmock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// socket is one Socket Mode connection from the adapter.
type socket struct {
	conn *websocket.Conn
	wmu  sync.Mutex // gorilla allows one writer at a time
	done chan struct{}
	once sync.Once
}

func (s *socket) writeJSON(v any) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return s.conn.WriteJSON(v)
}

func (s *socket) close() {
	s.once.Do(func() {
		close(s.done)
		_ = s.conn.Close()
	})
}

var upgrader = websocket.Upgrader{
	// The adapter is not a browser; slack-go sends Origin: https://api.slack.com.
	CheckOrigin: func(*http.Request) bool { return true },
}

// serveSocket is the WebSocket endpoint apps.connections.open points to. It
// greets the client with hello, pings it, and reads its acknowledgements.
func (m *Mock) serveSocket(w http.ResponseWriter, r *http.Request) {
	ticket := r.URL.Query().Get("ticket")
	m.mu.Lock()
	valid := m.tickets[ticket] && !m.shutdown
	delete(m.tickets, ticket)
	m.mu.Unlock()
	if !valid {
		http.Error(w, "unknown ticket", http.StatusForbidden)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has answered
	}
	s := &socket{conn: conn, done: make(chan struct{})}

	m.mu.Lock()
	if m.shutdown {
		m.mu.Unlock()
		s.close()
		return
	}
	m.sockets = append(m.sockets, s)
	count := len(m.sockets)
	m.mu.Unlock()
	m.log.Info("slackmock: socket mode connected", "connections", count)

	defer func() {
		s.close()
		m.mu.Lock()
		for i, other := range m.sockets {
			if other == s {
				m.sockets = append(m.sockets[:i], m.sockets[i+1:]...)
				break
			}
		}
		m.mu.Unlock()
		m.log.Info("slackmock: socket mode disconnected")
	}()

	go m.ping(s)
	if err := s.writeJSON(map[string]any{
		"type":            "hello",
		"num_connections": count,
		"connection_info": map[string]any{"app_id": AppID},
		"debug_info":      map[string]any{"host": "slackmock", "build_number": 1, "approximate_connection_time": 18060},
	}); err != nil {
		return
	}

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var ack struct {
			EnvelopeID string `json:"envelope_id"`
		}
		if json.Unmarshal(data, &ack) != nil || ack.EnvelopeID == "" {
			continue
		}
		m.mu.Lock()
		if ch, ok := m.pending[ack.EnvelopeID]; ok {
			close(ch)
			delete(m.pending, ack.EnvelopeID)
		}
		m.mu.Unlock()
	}
}

// ping sends WebSocket pings: slack-go's Socket Mode client treats a
// connection without them as dead.
func (m *Mock) ping(s *socket) {
	ticker := time.NewTicker(m.opts.PingInterval)
	defer ticker.Stop()
	for {
		if err := s.conn.WriteControl(websocket.PingMessage, []byte("slackmock"), time.Now().Add(5*time.Second)); err != nil {
			s.close()
			return
		}
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
	}
}

// liveSocket returns the most recent Socket Mode connection, or nil.
func (m *Mock) liveSocket() *socket {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sockets) == 0 {
		return nil
	}
	return m.sockets[len(m.sockets)-1]
}

// deliverSocket sends an envelope and waits for its acknowledgement.
func (m *Mock) deliverSocket(s *socket, kind string, payload []byte, retry int) error {
	id := randomID(16)
	acked := make(chan struct{})
	m.mu.Lock()
	m.pending[id] = acked
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
	}()

	envelope := map[string]any{
		"envelope_id":              id,
		"type":                     kind,
		"payload":                  json.RawMessage(payload),
		"accepts_response_payload": kind == "interactive",
	}
	if retry > 0 {
		envelope["retry_attempt"], envelope["retry_reason"] = retry, "timeout"
	}
	if err := s.writeJSON(envelope); err != nil {
		return fmt.Errorf("slackmock: write the envelope: %w", err)
	}
	select {
	case <-acked:
		m.log.Info("slackmock: envelope acknowledged", "type", kind, "retry", retry)
		return nil
	case <-s.done:
		return errors.New("slackmock: the Socket Mode connection closed before the envelope was acknowledged")
	case <-time.After(m.opts.AckTimeout):
		return fmt.Errorf("slackmock: the %s envelope was not acknowledged within %s", kind, m.opts.AckTimeout)
	}
}

// SocketConnections is the number of open Socket Mode connections.
func (m *Mock) SocketConnections() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sockets)
}

// WaitForSocket blocks until a Socket Mode connection is open or ctx ends.
func (m *Mock) WaitForSocket(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if m.SocketConnections() > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("slackmock: no Socket Mode connection: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// DropSockets closes every Socket Mode connection without notice, the way a
// network failure does. The adapter is expected to connect again.
func (m *Mock) DropSockets() {
	m.mu.Lock()
	sockets := m.sockets
	m.sockets = nil
	m.mu.Unlock()
	for _, s := range sockets {
		s.close()
	}
}
