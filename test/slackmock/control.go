package slackmock

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// The control API, for scripts and end-to-end tests. Bodies and answers are
// JSON; an error answers {"error": "..."} with 400 for a bad request, 404
// for a message, button or event that does not exist, and 502 when kōjō did
// not accept the delivery.
//
//	POST /mock/mention   {"channel","user","text","thread_ts"?}  → Sent
//	POST /mock/dm        {"user","text","thread_ts"?}            → Sent
//	POST /mock/click     {"channel","ts","value","user"}         → {"ok":true}
//	POST /mock/redeliver {"event_id"}                            → {"ok":true}
//	POST /mock/verify                                             → {"ok":true}
//	POST /mock/users     {"id","name","real_name","email"}       → {"ok":true}
//	POST /mock/reset                                              → {"ok":true}
//	GET  /mock/messages  ?channel=&thread_ts=                    → {"messages":[Message]}
func (m *Mock) registerControl() {
	m.mux.HandleFunc("POST /mock/mention", m.controlMention)
	m.mux.HandleFunc("POST /mock/dm", m.controlDM)
	m.mux.HandleFunc("POST /mock/click", m.controlClick)
	m.mux.HandleFunc("POST /mock/redeliver", m.controlRedeliver)
	m.mux.HandleFunc("POST /mock/verify", func(w http.ResponseWriter, _ *http.Request) { controlDone(w, m.VerifyURL()) })
	m.mux.HandleFunc("POST /mock/users", m.controlUser)
	m.mux.HandleFunc("POST /mock/reset", func(w http.ResponseWriter, _ *http.Request) {
		m.Reset()
		controlDone(w, nil)
	})
	m.mux.HandleFunc("GET /mock/messages", m.controlMessages)
}

type controlRequest struct {
	Channel  string `json:"channel"`
	User     string `json:"user"`
	Text     string `json:"text"`
	ThreadTS string `json:"thread_ts"`
	TS       string `json:"ts"`
	Value    string `json:"value"`
	EventID  string `json:"event_id"`
}

func (m *Mock) controlMention(w http.ResponseWriter, r *http.Request) {
	req, ok := controlBody[controlRequest](w, r)
	if !ok {
		return
	}
	if req.Channel == "" || req.User == "" {
		controlError(w, http.StatusBadRequest, errors.New("channel and user are required"))
		return
	}
	sent, err := m.send(req.Channel, req.ThreadTS, req.User, req.Text)
	controlSent(w, sent, err)
}

func (m *Mock) controlDM(w http.ResponseWriter, r *http.Request) {
	req, ok := controlBody[controlRequest](w, r)
	if !ok {
		return
	}
	if req.User == "" {
		controlError(w, http.StatusBadRequest, errors.New("user is required"))
		return
	}
	sent, err := m.send(DMChannel(req.User), req.ThreadTS, req.User, req.Text)
	controlSent(w, sent, err)
}

func (m *Mock) controlClick(w http.ResponseWriter, r *http.Request) {
	req, ok := controlBody[controlRequest](w, r)
	if !ok {
		return
	}
	if req.Channel == "" || req.TS == "" || req.Value == "" || req.User == "" {
		controlError(w, http.StatusBadRequest, errors.New("channel, ts, value and user are required"))
		return
	}
	ref := chat.MessageRef{Thread: chat.Thread{Surface: "slack", Channel: req.Channel}, MessageID: req.TS}
	controlDone(w, m.ClickButton(ref, req.Value, req.User))
}

func (m *Mock) controlRedeliver(w http.ResponseWriter, r *http.Request) {
	req, ok := controlBody[controlRequest](w, r)
	if !ok {
		return
	}
	controlDone(w, m.Redeliver(req.EventID))
}

func (m *Mock) controlUser(w http.ResponseWriter, r *http.Request) {
	u, ok := controlBody[User](w, r)
	if !ok {
		return
	}
	if u.ID == "" {
		controlError(w, http.StatusBadRequest, errors.New("id is required"))
		return
	}
	if u.Name == "" {
		u.Name = u.ID
	}
	if u.RealName == "" {
		u.RealName = u.Name
	}
	m.AddUser(u)
	controlDone(w, nil)
}

func (m *Mock) controlMessages(w http.ResponseWriter, r *http.Request) {
	channel, thread := r.URL.Query().Get("channel"), r.URL.Query().Get("thread_ts")
	messages := []Message{}
	for _, msg := range m.Messages() {
		if channel != "" && msg.Channel != channel {
			continue
		}
		// A thread is its root message and the replies to it.
		if thread != "" && msg.ThreadTS != thread && msg.TS != thread {
			continue
		}
		messages = append(messages, msg)
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": messages})
}

// controlBody decodes a JSON request body, answering 400 when it cannot.
func controlBody[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var v T
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&v); err != nil {
		controlError(w, http.StatusBadRequest, errors.New("the body is not valid JSON: "+err.Error()))
		return v, false
	}
	return v, true
}

func controlSent(w http.ResponseWriter, sent Sent, err error) {
	if err != nil {
		controlError(w, controlStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, sent)
}

func controlDone(w http.ResponseWriter, err error) {
	if err != nil {
		controlError(w, controlStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func controlStatus(err error) int {
	if errors.Is(err, errNotFound) {
		return http.StatusNotFound
	}
	return http.StatusBadGateway
}

func controlError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
