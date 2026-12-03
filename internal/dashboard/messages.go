package dashboard

import (
	"net/http"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// listMessages returns what people told a session while it worked, and
// whether it takes more. A message still pending on a session that is over
// was never read: it is shown as unread.
func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	ses, err := s.d.Store.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	list, err := s.d.Store.ListSessionMessages(r.Context(), ses.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if list == nil {
		list = []store.SessionMessage{}
	}
	for i := range list {
		if ses.Status.Terminal() && list[i].Status == store.MessagePending {
			list[i].Status = store.MessageUnread
		}
	}
	closed := core.MessagesClosed(ses)
	writeJSON(w, http.StatusOK, map[string]any{"messages": list, "takes_messages": closed == "", "closed_because": closed})
}

type newMessage struct {
	Text string `json:"text"`
}

// sendMessage gives a session at work a message: guidance its next model
// step reads. It cancels nothing; cancelling is POST /sessions/{id}/cancel.
func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) {
	var in newMessage
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	id := identity(r)
	surface := "dashboard"
	if id.Token {
		surface = "cli"
	}
	if v := r.Header.Get("X-Kojo-Surface"); v == "mcp" || v == "cli" {
		surface = v
	}
	m, err := s.d.Engine.SendMessage(r.Context(), r.PathValue("id"), store.SessionMessage{Surface: surface, Text: in.Text,
		Author: store.Actor{ID: id.Actor(), Name: id.Name, Email: id.Email}})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, m)
}
