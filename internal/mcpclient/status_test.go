package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// message reads the JSON-RPC message a request carries and puts the body
// back for the server's own handler.
func message(r *http.Request) (method, tool string) {
	if r.Method != http.MethodPost {
		return "", ""
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var m struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &m)
	return m.Method, m.Params.Name
}

// drop ends a request with no answer: the connection is closed.
func drop(t *testing.T, w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("the test server's connection cannot be taken")
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

// Re-review item 4: a failure is reported with the status of its own
// answer. Connecting sends several requests; one that is refused and then
// given up on (the server's discovery, which falls back to initialize) is
// not the status of the failure that follows without an answer.
func TestAFailureWithNoAnswerHasNoEarlierAnswersStatus(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		method, _ := message(r)
		mu.Lock()
		seen = append(seen, method)
		mu.Unlock()
		switch method {
		case "server/discover":
			http.Error(w, "no such method here", http.StatusNotFound)
			return true
		case "initialize":
			drop(t, w)
			return true
		}
		return false
	})
	_, err := DialURL(context.Background(), srv.URL, opts(srv, Options{}))
	require.Error(t, err)
	mu.Lock()
	require.Equal(t, []string{"server/discover", "initialize"}, seen, "the client asks for discovery first and falls back")
	mu.Unlock()
	var se *StatusError
	assert.False(t, errors.As(err, &se), "initialize got no answer; 404 was discovery's: %v", err)
}

// The status is the failing request's, not that of a request sent after it:
// when the server refuses the notification that ends the handshake, the
// client closes the session with a DELETE, whose answer is another.
func TestAFailureKeepsItsStatusWhenTheSessionIsClosedAfterIt(t *testing.T) {
	deleted := make(chan struct{}, 1)
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			select {
			case deleted <- struct{}{}:
			default:
			}
			http.Error(w, "no", http.StatusMethodNotAllowed)
			return true
		}
		switch method, _ := message(r); method {
		case "server/discover":
			http.Error(w, "no such method here", http.StatusNotFound)
			return true
		case "notifications/initialized":
			http.Error(w, "no", http.StatusUnauthorized)
			return true
		}
		return false
	})
	_, err := DialURL(context.Background(), srv.URL, opts(srv, Options{}))
	require.Error(t, err)
	select {
	case <-deleted:
	default:
		t.Fatal("the session was not closed with a DELETE: the test covers nothing")
	}
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusUnauthorized, se.Code)
}

// The fix report's F15 concern: calls of one client that run at once do not
// share what they note. One call is refused with 503, which leaves the
// session open, while another is in flight; the other then loses its
// connection, and has no status.
func TestConcurrentCallsDoNotShareAStatus(t *testing.T) {
	droppedIn := make(chan struct{})
	refusedDone := make(chan struct{})
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch _, tool := message(r); tool {
		case "refused":
			<-droppedIn // the other call is in flight
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return true
		case "dropped":
			close(droppedIn)
			<-refusedDone // the refused call has returned
			drop(t, w)
			return true
		}
		return false
	})
	c := dialTest(t, srv, Options{Timeout: 10 * time.Second})

	dropped := make(chan error, 1)
	go func() {
		_, err := c.Call(context.Background(), "dropped", nil)
		dropped <- err
	}()
	_, err := c.Call(context.Background(), "refused", nil)
	close(refusedDone)
	require.Error(t, err)
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusServiceUnavailable, se.Code)

	err = <-dropped
	require.Error(t, err)
	se = nil
	assert.False(t, errors.As(err, &se), "the dropped call got no answer; 503 was the other call's: %v", err)
}

// A call that ran out of time has no status, whatever the server answers to
// the cancellation the client sends after it.
func TestACallOutOfTimeHasNoStatus(t *testing.T) {
	cancelled := make(chan struct{}, 1)
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if method, _ := message(r); method == "notifications/cancelled" {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			select {
			case cancelled <- struct{}{}:
			default:
			}
			return true
		}
		return false
	})
	c := dialTest(t, srv, Options{})
	c.timeout = 100 * time.Millisecond
	_, err := c.Call(context.Background(), "slow", nil)
	require.Error(t, err)
	var se *StatusError
	assert.False(t, errors.As(err, &se), "a call that timed out got no answer: %v", err)
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the client sent no cancellation: the test covers nothing")
	}
	// The next call's failure is its own.
	c.timeout = 5 * time.Second
	_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.NoError(t, err)
}
